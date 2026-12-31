package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/manageddir"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

const (
	defaultInspectCacheTTL = 15 * time.Second
	maxContextDocNames     = 20
	maxInspectCacheEntries = 256
	maxShortCommitEntries  = 512
	maxSanitizeBaseBytes   = 120
)

type worktreeInspectKey struct {
	repo             string
	dir              string
	branch           string
	headSHA          string
	indexExists      bool
	indexMtime       int64
	indexSize        int64
	worktreeDirMtime int64
}

type worktreeInspectCacheEntry struct {
	key        worktreeInspectKey
	commit     string
	verifiedAt time.Time
}

type worktreeMeta struct {
	gitDir           string
	wtCommonDir      string
	repoCommonDir    string
	headSHA          string
	indexExists      bool
	indexMtime       int64
	indexSize        int64
	worktreeDirMtime int64
}

type Manager struct {
	dataDir          string
	adminDisplayName string
	mu               sync.Mutex
	syncLocks        map[string]worktreeLock
	bindings         map[string]WorktreeBinding

	cacheMu         sync.Mutex
	inspectCacheTTL time.Duration
	inspectCache    map[string]worktreeInspectCacheEntry
	shortCommits    map[string]string
	nowFunc         func() time.Time
	gitRun          func(ctx context.Context, dir string, args ...string) (string, error)
}

type SyncResult struct {
	Synced  bool
	Commit  string
	Subject string
	Ref     string
}

type StagedMedia struct {
	Dir        string
	ImagePaths []string
	FilePaths  []string
}

// ContextBundle holds a single-pass snapshot of a group's CONTEXT.md, FAQ.md,
// archived docs/ filenames, and unified ContextHash.
type ContextBundle struct {
	ContextMD string
	FAQMD     string
	DocNames  []string
	Hash      string
}

// ProjectSummary identifies a repository alias and optional branch bound to a group.
type ProjectSummary struct {
	Alias  string
	Branch string
}

// ContextTemplateSpec defines structured inputs for rendering a group's CONTEXT.md.
type ContextTemplateSpec struct {
	Projects     []ProjectSummary
	Iteration    string
	Requirements string
	Documents    []string
	EnvNote      string
	Background   string
	Role         string
}

func NewManager(dataDir, adminDisplayName string) *Manager {
	adminDisplayName = strings.TrimSpace(adminDisplayName)
	if adminDisplayName == "" {
		adminDisplayName = "开发负责人"
	}
	return &Manager{
		dataDir:          dataDir,
		adminDisplayName: adminDisplayName,
		syncLocks:        make(map[string]worktreeLock),
		inspectCacheTTL:  defaultInspectCacheTTL,
		inspectCache:     make(map[string]worktreeInspectCacheEntry),
		shortCommits:     make(map[string]string),
		nowFunc:          time.Now,
	}
}

func (m *Manager) now() time.Time {
	if m.nowFunc != nil {
		return m.nowFunc()
	}
	return time.Now()
}

func (m *Manager) execGit(ctx context.Context, dir string, args ...string) (string, error) {
	if m.gitRun != nil {
		return m.gitRun(ctx, dir, args...)
	}
	return runGit(ctx, dir, args...)
}

func (m *Manager) isGitRepo(ctx context.Context, dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	_, err := m.execGit(ctx, dir, "rev-parse", "--git-dir")
	return err == nil
}

// SetAdminDisplayName updates the escalation display name used in new CONTEXT.md templates.
func (m *Manager) SetAdminDisplayName(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "开发负责人"
	}
	m.mu.Lock()
	m.adminDisplayName = name
	m.mu.Unlock()
}

// AdminDisplayName returns the current escalation display name.
func (m *Manager) AdminDisplayName() string {
	m.mu.Lock()
	name := m.adminDisplayName
	m.mu.Unlock()
	return name
}

// One fetch can be waiting on a slow remote for another room. Let /stop
// interrupt waiters without creating goroutines that outlive their turn.
type worktreeLock chan struct{}

func (l worktreeLock) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l worktreeLock) unlock() { <-l }

func (m *Manager) lockForKey(key string) worktreeLock {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.syncLocks == nil {
		m.syncLocks = make(map[string]worktreeLock)
	}
	lk, ok := m.syncLocks[key]
	if !ok {
		lk = make(worktreeLock, 1)
		m.syncLocks[key] = lk
	}
	return lk
}

// SafeChatDirName keeps a recognizable prefix and binds it to the exact
// original ID, including case, on both Windows and case-insensitive macOS.
func SafeChatDirName(chatID string) string {
	sum := sha256.Sum256([]byte(chatID))
	var prefix strings.Builder
	prefix.WriteString("id-")
	for _, r := range chatID {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			prefix.WriteRune(r)
			if prefix.Len() >= 19 {
				break
			}
		}
	}
	return prefix.String() + "-" + hex.EncodeToString(sum[:12])
}

func (m *Manager) GroupDir(chatID string) string {
	return filepath.Join(m.dataDir, "groups", SafeChatDirName(chatID))
}

func (m *Manager) ContextFile(chatID string) string {
	return filepath.Join(m.GroupDir(chatID), "CONTEXT.md")
}
func (m *Manager) FAQFile(chatID string) string { return filepath.Join(m.GroupDir(chatID), "FAQ.md") }
func (m *Manager) DocsDir(chatID string) string { return filepath.Join(m.GroupDir(chatID), "docs") }
func (m *Manager) WorktreeDir(chatID string) string {
	return filepath.Join(m.GroupDir(chatID), "worktree")
}
func (m *Manager) TmpDir(chatID string) string { return filepath.Join(m.GroupDir(chatID), "tmp") }

// EnsureGroupLayout creates the group's standard directory structure and default FAQ.md.
const initialFAQ = "# 群高频结论与 FAQ\n\n> 通过回复机器人答案并发送 `/pin` 沉淀确认过的排查结论。\n"

func (m *Manager) EnsureGroupLayout(chatID string) (string, error) {
	dir := m.GroupDir(chatID)
	root, err := manageddir.Open(m.dataDir, dir, true)
	if err != nil {
		return "", err
	}
	defer root.Close()
	for _, sub := range []string{m.DocsDir(chatID), m.TmpDir(chatID)} {
		if err := manageddir.Ensure(m.dataDir, sub); err != nil {
			return "", err
		}
	}
	for _, name := range []string{"FAQ.md", "CONTEXT.md"} {
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			if name == "CONTEXT.md" {
				continue
			}
			if err := writeNewFile(root, name, []byte(initialFAQ)); err != nil && !errors.Is(err, os.ErrExist) {
				return "", err
			}
			info, err = root.Lstat(name)
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("%s 不是普通文件", name)
		}
	}
	return dir, nil
}

// DefaultContextTemplate generates a concise, high-signal CONTEXT.md with escalation ticket rules.
func (m *Manager) DefaultContextTemplate(project, branch, envNote string) string {
	var spec ContextTemplateSpec
	if p := strings.TrimSpace(project); p != "" {
		spec.Projects = []ProjectSummary{{Alias: p, Branch: strings.TrimSpace(branch)}}
	}
	spec.EnvNote = strings.TrimSpace(envNote)
	return m.RenderContextTemplate(spec)
}

const templateDocsLine = "- 群内资料：需求/接口文档见 `docs/`，历史高频结论见 `FAQ.md`"

// PromptContext omits the role captured by /init. A turn already carries its
// current role, which can change via /role or a member's own settings. Match
// only the generated header and leave the stored file and custom notes intact.
func (c ContextBundle) PromptContext() string {
	before, rest, ok := strings.Cut(c.ContextMD, "\n- 默认视角：")
	if !ok {
		return c.ContextMD
	}
	title, fields, _ := strings.Cut(before, "\n")
	if strings.TrimSuffix(title, "\r") != "# 群背景" {
		return c.ContextMD
	}
	for line := range strings.SplitSeq(fields, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line != "" && !strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "- 绑定项目：") &&
			!strings.HasPrefix(line, "- 当前迭代：") && !strings.HasPrefix(line, "- 环境说明：") &&
			!strings.HasPrefix(line, "- 迭代需求：") && !strings.HasPrefix(line, "- 飞书文档：") {
			return c.ContextMD
		}
	}
	role, after, _ := strings.Cut(rest, "\n")
	docs, _, _ := strings.Cut(after, "\n")
	if strings.TrimSuffix(docs, "\r") == templateDocsLine {
		switch strings.TrimSuffix(role, "\r") {
		case formatRoleLabel("dev"), formatRoleLabel("pm"), formatRoleLabel("qa"):
			return before + "\n" + after
		}
	}
	return c.ContextMD
}

// RenderContextTemplate renders a clear, concise, structured CONTEXT.md template.
func (m *Manager) RenderContextTemplate(spec ContextTemplateSpec) string {
	var b strings.Builder
	b.WriteString("# 群背景\n")
	if projLine := formatProjectSummaries(spec.Projects); projLine != "" {
		b.WriteString("- 绑定项目：" + projLine + "\n")
	}
	if iter := formatInlineText(spec.Iteration); iter != "" {
		b.WriteString("- 当前迭代：" + iter + "\n")
	}
	if env := formatInlineText(spec.EnvNote); env != "" {
		b.WriteString("- 环境说明：" + env + "\n")
	}
	if req := formatInlineText(spec.Requirements); req != "" {
		b.WriteString("- 迭代需求：" + req + "\n")
	}
	if len(spec.Documents) != 0 {
		b.WriteString("- 飞书文档：\n  - " + strings.Join(spec.Documents, "\n  - ") + "\n")
	}
	if role := formatRoleLabel(spec.Role); role != "" {
		b.WriteString("- 默认视角：" + role + "\n")
	}
	b.WriteString(templateDocsLine + "\n")

	if bg := normalizeMultilineText(spec.Background); bg != "" {
		b.WriteString("\n# 业务与联调说明\n")
		b.WriteString(bg + "\n")
	}

	b.WriteString("\n" + rulesIntro + m.AdminDisplayName() + rulesEnd)
	return b.String()
}

const rulesIntro = "# 排查规则\n" +
	"1. 优先参考本文件、`FAQ.md` 与 `docs/`，结合接口定义和只读日志/数据库/配置工具按类或接口精准定位，避免无目的全仓扫描。\n" +
	"2. 结论优先，明确区分【已验证事实】、【代码推理】与【待确认项】，给出关键 `文件:行号`、表名、配置键或 `TraceId` 作为证据。\n" +
	"3. 若排查确认属于【代码缺陷需修复】、【需求逻辑歧义】或【缺少环境权限】，不要猜测，按以下格式输出升级单并提醒 @"

const rulesEnd = " 介入：\n" +
	"   - 现象与触发条件：\n" +
	"   - 已查证证据（文件:行号 / TraceId / SQL）：\n" +
	"   - 根因判断：\n" +
	"   - 建议修改点或待确认事项：\n"

// Only the generated header is structured. Never treat a project, link or
// environment mentioned in a user's own body as a replacement header.
func contextHeader(text string) (string, string, bool) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	header, body, ok := strings.Cut(text, "\n"+templateDocsLine+"\n")
	return header, body, ok && (header == "# 群背景" || strings.HasPrefix(header, "# 群背景\n- "))
}

// Legacy short forms stored free text after the environment on the same
// line. Preserve that text when replacing only the environment label.
func splitEnvNote(value string) (string, string) {
	value = strings.TrimSpace(value)
	if i := strings.IndexAny(value, " \n\t"); i >= 0 {
		return value[:i], strings.TrimSpace(value[i:])
	}
	return value, ""
}

// CurrentContext overlays live bindings for display and prompts. The original
// environment note remains available as the fallback after /env clear.
func CurrentContext(text string, projects []ProjectSummary, env, role string) string {
	header, body, ok := contextHeader(text)
	if !ok {
		return text
	}
	lines := []string{"# 群背景"}
	if p := formatProjectSummaries(projects); p != "" {
		lines = append(lines, "- 绑定项目："+p)
	}
	if env != "" {
		lines = append(lines, "- 环境说明："+strings.ToUpper(env))
	}
	fields := strings.Split(header, "\n- ")
	for _, field := range fields[1:] {
		if strings.HasPrefix(field, "绑定项目：") || strings.HasPrefix(field, "默认视角：") {
			continue
		}
		if value, ok := strings.CutPrefix(field, "环境说明："); ok && env != "" {
			if _, extra := splitEnvNote(value); extra != "" {
				lines = append(lines, "- 补充说明："+extra)
			}
			continue
		}
		lines = append(lines, "- "+field)
	}
	if label := formatRoleLabel(role); label != "" {
		lines = append(lines, "- 默认视角："+label)
	}
	return strings.Join(lines, "\n") + "\n" + templateDocsLine + "\n" + body
}

// ContextDetails separates editable notes from the template instructions.
// Literal content appended after the instructions remains part of the notes.
func (m *Manager) ContextDetails(text string) ContextTemplateSpec {
	header, body, ok := contextHeader(text)
	if !ok {
		return ContextTemplateSpec{Background: text}
	}
	// A renamed escalation contact must not turn generated rules into notes.
	notes, rules, ok := strings.Cut(body, "\n"+rulesIntro)
	contact, tail, found := strings.Cut(rules, strings.TrimSuffix(rulesEnd, "\n"))
	if !ok || !found || strings.Contains(contact, "\n") {
		return ContextTemplateSpec{Background: text}
	}
	notes = strings.TrimPrefix(notes, "\n# 业务与联调说明\n")
	spec := ContextTemplateSpec{Background: strings.TrimSpace(strings.TrimSpace(notes) + "\n" + strings.TrimSpace(tail))}
	for _, field := range strings.Split(header, "\n- ")[1:] {
		key, value, _ := strings.Cut(field, "：")
		value = strings.TrimSpace(strings.ReplaceAll(value, "\n  ", "\n"))
		switch key {
		case "当前迭代":
			spec.Iteration = value
		case "环境说明":
			key, extra := splitEnvNote(value)
			spec.EnvNote = key
			if extra != "" {
				spec.Background = strings.TrimSpace(extra + "\n" + spec.Background)
			}
		case "迭代需求":
			spec.Requirements = value
		case "飞书文档":
			for line := range strings.SplitSeq(value, "\n") {
				if doc := strings.TrimSpace(strings.TrimPrefix(line, "- ")); doc != "" {
					spec.Documents = append(spec.Documents, doc)
				}
			}
		}
	}
	return spec
}

func (m *Manager) ContextNotes(text string) string {
	s := m.ContextDetails(text)
	var lines []string
	if s.Iteration != "" {
		lines = append(lines, "当前迭代："+s.Iteration)
	}
	if s.Requirements != "" {
		lines = append(lines, "迭代需求："+s.Requirements)
	}
	if len(s.Documents) > 0 {
		lines = append(lines, "飞书文档：\n"+strings.Join(s.Documents, "\n"))
	}
	if s.Background != "" {
		if len(lines) > 0 {
			lines = append(lines, "业务背景："+s.Background)
		} else {
			lines = append(lines, s.Background)
		}
	}
	return strings.Join(lines, "\n")
}

func formatProjectSummaries(projects []ProjectSummary) string {
	parts := make([]string, 0, len(projects))
	for _, p := range projects {
		alias := strings.TrimSpace(p.Alias)
		branch := strings.TrimSpace(p.Branch)
		switch {
		case alias != "" && branch != "":
			parts = append(parts, fmt.Sprintf("`%s` @ `%s`", alias, branch))
		case alias != "":
			parts = append(parts, fmt.Sprintf("`%s`", alias))
		case branch != "":
			parts = append(parts, fmt.Sprintf("`%s`", branch))
		}
	}
	return strings.Join(parts, "、")
}

func formatRoleLabel(role string) string {
	trimmed := strings.TrimSpace(role)
	switch strings.ToLower(trimmed) {
	case "", "auto":
		return ""
	case "dev":
		return "研发（dev）"
	case "qa":
		return "测试（qa）"
	case "pm":
		return "产品（pm）"
	default:
		return singleLine(trimmed)
	}
}

func normalizeMultilineText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimSpace(s)
}

func formatInlineText(s string) string {
	s = normalizeMultilineText(s)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "\n") {
		return s
	}
	lines := strings.Split(s, "\n")
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "" {
			lines[i] = "  " + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}

func (m *Manager) ReadContext(chatID string) string {
	b, err := m.readNote(m.ContextFile(chatID))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (m *Manager) WriteContext(chatID, content string) (string, error) {
	var hash string
	err := m.CommitContext(chatID, content, func(h string) error { hash = h; return nil })
	return hash, err
}

// CommitContext compensates a failed database commit while the caller
// holds its per-chat write lock. Never overwrite an intervening manual edit.
func (m *Manager) CommitContext(chatID, content string, commit func(hash string) error) error {
	return m.CommitContextIfCurrent(chatID, content, nil, commit)
}

// CommitContextIfCurrent rejects an intervening manual edit.
func (m *Manager) CommitContextIfCurrent(chatID, content string, expected *string, commit func(hash string) error) error {
	return m.commitNote(chatID, m.ContextFile(chatID), func(before string) (string, error) {
		if expected != nil && strings.TrimSpace(before) != *expected {
			return "", errors.New("群背景已变化，请重新发送")
		}
		content = strings.TrimSpace(content)
		if content != "" {
			content += "\n"
		}
		return content, nil
	}, commit)
}

func (m *Manager) commitNote(chatID, file string, edit func(string) (string, error), commit func(string) error) error {
	if _, err := m.EnsureGroupLayout(chatID); err != nil {
		return err
	}
	dir, err := manageddir.Open(m.dataDir, m.GroupDir(chatID), false)
	if err != nil {
		return err
	}
	defer dir.Close()
	name := filepath.Base(file)
	before, err := readNote(dir, name)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	next, err := edit(string(before))
	if err != nil {
		return err
	}
	if err = replaceNote(dir, name, []byte(next)); err != nil {
		return err
	}
	if err = commit(m.ContextHash(chatID)); err == nil {
		return nil
	}
	current, readErr := readNote(dir, name)
	if readErr != nil || string(current) != next {
		return errors.Join(err, fmt.Errorf("文件已变化，无法自动恢复，请核对 %s", filepath.Base(file)))
	}
	var rollback error
	if missing {
		rollback = dir.Remove(name)
	} else {
		rollback = replaceNote(dir, name, before)
	}
	return errors.Join(err, rollback)
}

func (m *Manager) AppendContext(chatID, addition string) (string, error) {
	cur := m.ReadContext(chatID)
	addition = strings.TrimSpace(addition)
	if addition == "" {
		return m.ContextHash(chatID), nil
	}
	next := addition
	if cur != "" {
		next = cur + "\n\n" + addition
	}
	return m.WriteContext(chatID, next)
}

func (m *Manager) ReadFAQ(chatID string) string {
	b, err := m.readNote(m.FAQFile(chatID))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

type FAQEntry struct {
	Question, Conclusion, PinnedBy, ReviewCode, Snapshot, Env string
}

var ErrAlreadyPinned = errors.New("此结论已在本群 FAQ 中")

// CommitFAQ applies one approved entry, or restores the initial FAQ when
// entry is nil. It returns the 1-based FAQ entry number written (0 on clear).
// The caller serializes group note changes with the room lock.
func (m *Manager) CommitFAQ(chatID string, entry *FAQEntry, commit func(string) error) (int, error) {
	written := 0
	err := m.commitNote(chatID, m.FAQFile(chatID), func(before string) (string, error) {
		if entry == nil {
			written = 0
			return initialFAQ, nil
		}
		if strings.TrimSpace(entry.Conclusion) == "" {
			return "", errors.New("结论不可为空")
		}
		var note strings.Builder
		fmt.Fprintf(&note, "\n## [%s]", time.Now().Format("2006-01-02 15:04"))
		if entry.PinnedBy != "" {
			note.WriteString(" (pinned by " + singleLine(entry.PinnedBy) + ")")
		}
		note.WriteString("\n")
		if code := strings.TrimSpace(entry.ReviewCode); code != "" {
			if slices.Contains(PinnedReviewCodes(before), code) {
				return "", ErrAlreadyPinned
			}
			note.WriteString("- 复盘编号：" + code + "\n")
		}
		snap, env := singleLine(entry.Snapshot), singleLine(entry.Env)
		switch {
		case snap != "" && env != "":
			note.WriteString("- 快照：" + truncateRunes(snap, 160) + " · 环境：" + truncateRunes(env, 40) + "\n")
		case snap != "":
			note.WriteString("- 快照：" + truncateRunes(snap, 160) + "\n")
		case env != "":
			note.WriteString("- 环境：" + truncateRunes(env, 40) + "\n")
		}
		if q := strings.TrimSpace(entry.Question); q != "" {
			note.WriteString("- 问题：" + truncateRunes(singleLine(q), 200) + "\n")
		}
		note.WriteString(escapeFAQHeadings(strings.TrimSpace(entry.Conclusion)) + "\n")
		next := strings.TrimRight(before, "\r\n") + "\n" + note.String()
		written = CountFAQ(next)
		return next, nil
	}, commit)
	if err != nil {
		return 0, err
	}
	return written, nil
}

func (m *Manager) AppendFAQ(chatID, question, conclusion, pinnedBy string) (string, error) {
	var hash string
	_, err := m.CommitFAQ(chatID, &FAQEntry{Question: question, Conclusion: conclusion, PinnedBy: pinnedBy}, func(h string) error { hash = h; return nil })
	return hash, err
}
func (m *Manager) ClearFAQ(chatID string) (string, error) {
	var hash string
	_, err := m.CommitFAQ(chatID, nil, func(h string) error { hash = h; return nil })
	return hash, err
}

// ReadContextBundle reads CONTEXT.md, FAQ.md, and docs/ metadata in a single pass
// and computes the unified ContextHash. DocNames contains up to 20 regular, non-hidden
// archived filenames sorted by newest modification time first (tie-broken by name).
func (m *Manager) ReadContextBundle(chatID string) ContextBundle {
	h := sha256.New()
	var bundle ContextBundle
	if b, err := m.readNote(m.ContextFile(chatID)); err == nil {
		h.Write(b)
		bundle.ContextMD = strings.TrimSpace(string(b))
	}
	h.Write([]byte{0})
	if b, err := m.readNote(m.FAQFile(chatID)); err == nil {
		h.Write(b)
		bundle.FAQMD = strings.TrimSpace(string(b))
	}
	h.Write([]byte{0})
	if docs, err := m.scanDocs(chatID); err == nil && len(docs) > 0 {
		// Feed all regular docs in deterministic filename order so adding, modifying,
		// or deleting any archived file reliably changes the hash.
		byName := make([]DocInfo, len(docs))
		copy(byName, docs)
		sort.Slice(byName, func(i, j int) bool {
			return byName[i].Name < byName[j].Name
		})
		for _, d := range byName {
			fmt.Fprintf(h, "%s\x00%d\x00%d\n", d.Name, d.Size, d.ModTime.UnixNano())
		}

		sort.Slice(docs, func(i, j int) bool {
			if !docs[i].ModTime.Equal(docs[j].ModTime) {
				return docs[i].ModTime.After(docs[j].ModTime)
			}
			return docs[i].Name < docs[j].Name
		})
		limit := len(docs)
		if limit > maxContextDocNames {
			limit = maxContextDocNames
		}
		bundle.DocNames = make([]string, limit)
		for i := 0; i < limit; i++ {
			bundle.DocNames[i] = docs[i].Name
		}
	}
	bundle.Hash = hex.EncodeToString(h.Sum(nil))[:16]
	return bundle
}

func (m *Manager) ContextHash(chatID string) string {
	return m.ReadContextBundle(chatID).Hash
}

// IsGitRepo checks whether dir is inside a valid git repository.
func IsGitRepo(ctx context.Context, dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	_, err := runGit(ctx, dir, "rev-parse", "--git-dir")
	return err == nil
}

// BranchExistsInRepo checks the exact source SyncWorktree would use, before a
// multi-branch bind starts touching checkouts. Stale tracking refs don't count.
func BranchExistsInRepo(ctx context.Context, repoDir, branch string) bool {
	if strings.TrimSpace(branch) == "" || strings.HasPrefix(branch, "-") || strings.TrimSpace(repoDir) == "" {
		return false
	}
	ref := "refs/heads/" + branch
	if _, err := runGit(ctx, repoDir, "check-ref-format", ref); err != nil {
		return false
	}
	remotes, err := runGit(ctx, repoDir, "remote")
	if err != nil {
		return false
	}
	if slices.Contains(strings.Fields(remotes), "origin") {
		out, err := runGit(ctx, repoDir, "ls-remote", "--exit-code", "--heads", "origin", ref)
		if err != nil {
			return false
		}
		for line := range strings.SplitSeq(out, "\n") {
			if hash, name, ok := strings.Cut(line, "\t"); ok && name == ref && isHexSHA(hash) {
				return true
			}
		}
		return false
	}
	_, err = runGit(ctx, repoDir, "show-ref", "--verify", "--quiet", ref)
	return err == nil
}

// Bind one directory to a single repository and branch. Never repurpose an
// unrelated checkout or delete a worktree on a transient Git failure.
func (m *Manager) branchDir(chatID, repo, branch string) string {
	abs, _ := filepath.Abs(repo)
	id := sha256.Sum256([]byte(filepath.Clean(abs) + "\x00" + branch))
	return filepath.Join(m.GroupDir(chatID), "worktrees", hex.EncodeToString(id[:12]))
}

func (m *Manager) EnsureWorktree(ctx context.Context, chatID, repo, branch string) (string, SyncResult, error) {
	dir := m.branchDir(chatID, repo, branch)
	res, err := m.SyncWorktree(ctx, chatID, repo, dir, branch, 0, 0, true)
	return dir, res, err
}

func normalizeCachePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

// InvalidateWorktreeCache clears any cached read-only validation entry for dir.
func (m *Manager) InvalidateWorktreeCache(dir string) {
	normDir := normalizeCachePath(dir)
	if normDir == "" {
		return
	}
	m.cacheMu.Lock()
	delete(m.inspectCache, normDir)
	m.cacheMu.Unlock()
}

func makeInspectKey(repo, dir, branch string, meta worktreeMeta) worktreeInspectKey {
	return worktreeInspectKey{
		repo:             normalizeCachePath(repo),
		dir:              normalizeCachePath(dir),
		branch:           branch,
		headSHA:          meta.headSHA,
		indexExists:      meta.indexExists,
		indexMtime:       meta.indexMtime,
		indexSize:        meta.indexSize,
		worktreeDirMtime: meta.worktreeDirMtime,
	}
}

func (m *Manager) lookupWorktreeCache(normDir string, key worktreeInspectKey) (string, bool) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if m.inspectCacheTTL <= 0 || m.inspectCache == nil {
		return "", false
	}
	entry, ok := m.inspectCache[normDir]
	if !ok || entry.key != key {
		return "", false
	}
	if m.now().Sub(entry.verifiedAt) >= m.inspectCacheTTL {
		delete(m.inspectCache, normDir)
		return "", false
	}
	return entry.commit, true
}

func (m *Manager) storeWorktreeCache(repo, dir, branch string, meta worktreeMeta, commit string) {
	if commit == "" {
		return
	}
	key := makeInspectKey(repo, dir, branch, meta)
	if key.dir == "" {
		return
	}
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if m.inspectCacheTTL <= 0 {
		return
	}
	if m.inspectCache == nil {
		m.inspectCache = make(map[string]worktreeInspectCacheEntry)
	}
	if len(m.inspectCache) >= maxInspectCacheEntries {
		if _, exists := m.inspectCache[key.dir]; !exists {
			clear(m.inspectCache)
		}
	}
	m.inspectCache[key.dir] = worktreeInspectCacheEntry{
		key:        key,
		commit:     commit,
		verifiedAt: m.now(),
	}
}

func shortCommitKey(repoCommonDir, headSHA string) string {
	return normalizeCachePath(repoCommonDir) + "\x00" + strings.ToLower(headSHA)
}

func (m *Manager) lookupShortCommit(repoCommonDir, headSHA string) (string, bool) {
	k := shortCommitKey(repoCommonDir, headSHA)
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if m.shortCommits == nil {
		return "", false
	}
	v, ok := m.shortCommits[k]
	return v, ok
}

func (m *Manager) storeShortCommit(repoCommonDir, headSHA, shortCommit string) {
	if repoCommonDir == "" || headSHA == "" || shortCommit == "" {
		return
	}
	k := shortCommitKey(repoCommonDir, headSHA)
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if m.shortCommits == nil {
		m.shortCommits = make(map[string]string)
	}
	if len(m.shortCommits) >= maxShortCommitEntries {
		if _, exists := m.shortCommits[k]; !exists {
			clear(m.shortCommits)
		}
	}
	m.shortCommits[k] = shortCommit
}

func isHexSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func parseGitDirFile(baseDir string, raw []byte) (string, bool) {
	line := strings.TrimRight(string(raw), "\r\n")
	if line == "" || strings.ContainsAny(line, "\r\n\x00") || !strings.HasPrefix(line, "gitdir:") {
		return "", false
	}
	rest := strings.TrimLeft(strings.TrimPrefix(line, "gitdir:"), " \t")
	if rest == "" {
		return "", false
	}
	rest = filepath.FromSlash(rest)
	if !filepath.IsAbs(rest) {
		rest = filepath.Join(baseDir, rest)
	}
	rest = filepath.Clean(rest)
	st, err := os.Stat(rest)
	if err != nil || !st.IsDir() {
		return "", false
	}
	return rest, true
}

func readCommonDirFromGitDir(gitDir string) (string, os.FileInfo, bool) {
	raw, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return "", nil, false
	}
	line := strings.TrimRight(string(raw), "\r\n")
	if line == "" || strings.ContainsAny(line, "\r\n\x00") {
		return "", nil, false
	}
	p := filepath.FromSlash(line)
	if !filepath.IsAbs(p) {
		p = filepath.Join(gitDir, p)
	}
	p = filepath.Clean(p)
	st, err := os.Stat(p)
	if err != nil || !st.IsDir() {
		return "", nil, false
	}
	return p, st, true
}

func (m *Manager) resolveRepoCommonDir(ctx context.Context, repo string) (string, os.FileInfo, error) {
	// Fast pure-Go path for normal repositories, linked worktrees, and bare repositories.
	repoGit := filepath.Join(repo, ".git")
	if fi, err := os.Lstat(repoGit); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			fi, err = os.Stat(repoGit)
		}
		if err == nil && fi.IsDir() {
			if _, herr := os.Stat(filepath.Join(repoGit, "HEAD")); herr == nil {
				if cd, cdSt, ok := readCommonDirFromGitDir(repoGit); ok {
					return cd, cdSt, nil
				}
				return filepath.Clean(repoGit), fi, nil
			}
		} else if err == nil && fi.Mode().IsRegular() && fi.Size() <= 64*1024 {
			if raw, rerr := os.ReadFile(repoGit); rerr == nil {
				if gd, ok := parseGitDirFile(repo, raw); ok {
					if cd, cdSt, ok := readCommonDirFromGitDir(gd); ok {
						return cd, cdSt, nil
					}
					if gdSt, serr := os.Stat(gd); serr == nil && gdSt.IsDir() {
						return gd, gdSt, nil
					}
				}
			}
		}
	}
	if _, herr := os.Stat(filepath.Join(repo, "HEAD")); herr == nil {
		if objSt, oerr := os.Stat(filepath.Join(repo, "objects")); oerr == nil && objSt.IsDir() {
			if repoSt, serr := os.Stat(repo); serr == nil && repoSt.IsDir() {
				return filepath.Clean(repo), repoSt, nil
			}
		}
	}
	// Fallback when repo points to a subdirectory inside a repository or custom layout.
	raw, err := m.execGit(ctx, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", nil, err
	}
	cd := filepath.Clean(strings.TrimSpace(raw))
	st, err := os.Stat(cd)
	if err != nil {
		return "", nil, err
	}
	return cd, st, nil
}

// readWorktreeMeta verifies worktree .git file, gitdir, commondir matching the
// source repository, and detached HEAD SHA purely via filesystem metadata (0 git subprocesses).
func (m *Manager) readWorktreeMeta(ctx context.Context, repo, dir string) (worktreeMeta, error) {
	gitFile := filepath.Join(dir, ".git")
	fi, err := os.Lstat(gitFile)
	if err != nil || !fi.Mode().IsRegular() {
		return worktreeMeta{}, errors.New("非独立 worktree，拒绝同步")
	}
	if fi.Size() > 64*1024 {
		return worktreeMeta{}, errors.New("工作树信息不完整，拒绝覆盖")
	}
	raw, err := os.ReadFile(gitFile)
	if err != nil {
		return worktreeMeta{}, errors.New("工作树信息不完整，拒绝覆盖")
	}
	gitDir, ok := parseGitDirFile(dir, raw)
	if !ok {
		return worktreeMeta{}, errors.New("工作树信息不完整，拒绝覆盖")
	}
	wtCommonDir, wtCommonStat, ok := readCommonDirFromGitDir(gitDir)
	if !ok {
		return worktreeMeta{}, errors.New("工作树信息不完整，拒绝覆盖")
	}
	repoCommonDir, repoCommonStat, err := m.resolveRepoCommonDir(ctx, repo)
	if err != nil {
		return worktreeMeta{}, err
	}
	if !os.SameFile(repoCommonStat, wtCommonStat) {
		return worktreeMeta{}, errors.New("工作树与源仓库不匹配，请重新 /init")
	}
	if err := checkWorktreeRegistration(gitFile, gitDir, repoCommonDir); err != nil {
		return worktreeMeta{}, err
	}
	headRaw, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return worktreeMeta{}, errors.New("工作树信息不完整，拒绝覆盖")
	}
	head := strings.TrimSpace(string(headRaw))
	if strings.HasPrefix(head, "ref:") {
		return worktreeMeta{}, errors.New("工作树未处于 detached HEAD，拒绝覆盖")
	}
	if !isHexSHA(head) {
		return worktreeMeta{}, errors.New("工作树信息不完整，拒绝覆盖")
	}
	dirStat, err := os.Stat(dir)
	if err != nil || !dirStat.IsDir() {
		return worktreeMeta{}, errors.New("工作树信息不完整，拒绝覆盖")
	}
	meta := worktreeMeta{
		gitDir:           gitDir,
		wtCommonDir:      wtCommonDir,
		repoCommonDir:    repoCommonDir,
		headSHA:          strings.ToLower(head),
		worktreeDirMtime: dirStat.ModTime().UnixNano(),
	}
	if idxStat, idxErr := os.Stat(filepath.Join(gitDir, "index")); idxErr == nil {
		meta.indexExists = true
		meta.indexMtime = idxStat.ModTime().UnixNano()
		meta.indexSize = idxStat.Size()
	} else if !errors.Is(idxErr, os.ErrNotExist) {
		return worktreeMeta{}, idxErr
	}
	return meta, nil
}

func parsePorcelainV2Status(out string) (oid, headName string, dirty bool) {
	normalized := strings.ReplaceAll(out, "\r\n", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "# ") {
			if strings.HasPrefix(line, "# branch.oid ") {
				oid = strings.TrimSpace(strings.TrimPrefix(line, "# branch.oid "))
			} else if strings.HasPrefix(line, "# branch.head ") {
				headName = strings.TrimSpace(strings.TrimPrefix(line, "# branch.head "))
			}
			continue
		}
		// Unknown records are not evidence that a destructive cleanup is safe.
		if len(line) < 3 || line[1] != ' ' || !strings.ContainsRune("12u?!", rune(line[0])) {
			return "", "", false
		}
		dirty = true
	}
	return oid, headName, dirty
}

var errDirtyWorktree = errors.New("工作树存在本地改动，拒绝覆盖")

func (m *Manager) validateWorktreeStatus(ctx context.Context, dir string, meta worktreeMeta) error {
	statusOut, err := m.execGit(ctx, dir, "--no-optional-locks", "--work-tree=.", "status", "--porcelain=v2", "--branch", "--untracked-files=normal", "--ignored=matching")
	if err != nil {
		return errors.New("工作树存在本地改动或状态未知，拒绝覆盖")
	}
	oid, headName, dirty := parsePorcelainV2Status(statusOut)
	if headName != "(detached)" {
		return errors.New("工作树未处于 detached HEAD，拒绝覆盖")
	}
	if !isHexSHA(oid) || !strings.EqualFold(oid, meta.headSHA) {
		return errors.New("工作树信息不完整，拒绝覆盖")
	}
	if dirty {
		return errDirtyWorktree
	}
	return nil
}

// validateWorktreeFull combines pure-Go metadata checks with a single porcelain-v2
// status call to guarantee detached-HEAD identity and a strictly clean worktree.
func (m *Manager) validateWorktreeFull(ctx context.Context, repo, dir string) (worktreeMeta, error) {
	meta, err := m.readWorktreeMeta(ctx, repo, dir)
	if err != nil {
		return worktreeMeta{}, err
	}
	if err := m.validateWorktreeStatus(ctx, dir, meta); err != nil {
		return worktreeMeta{}, err
	}
	return meta, nil
}

func (m *Manager) resolveShortCommit(ctx context.Context, dir string, meta worktreeMeta) (string, error) {
	if short, ok := m.lookupShortCommit(meta.repoCommonDir, meta.headSHA); ok {
		return short, nil
	}
	out, err := m.execGit(ctx, dir, "rev-parse", "--short", "HEAD")
	if err != nil {
		return "", err
	}
	short := strings.TrimSpace(out)
	if short == "" {
		return "", errors.New("Git 提交不可读")
	}
	m.storeShortCommit(meta.repoCommonDir, meta.headSHA, short)
	return short, nil
}

func validateWorktree(ctx context.Context, repo, dir string) error {
	_, err := (&Manager{}).validateWorktreeFull(ctx, repo, dir)
	return err
}

// validateWorktreeCommit verifies detached-HEAD identity and clean working tree
// and returns the verified short commit hash.
func validateWorktreeCommit(ctx context.Context, repo, dir string) (string, error) {
	tmpMgr := &Manager{}
	meta, err := tmpMgr.validateWorktreeFull(ctx, repo, dir)
	if err != nil {
		return "", err
	}
	return tmpMgr.resolveShortCommit(ctx, dir, meta)
}

func (m *Manager) SyncWorktree(ctx context.Context, chatID, repo, dir, branch string, last int64, ttl time.Duration, force bool) (SyncResult, error) {
	// Lock hierarchy: always acquire worktree-dir lock before source-repo lock,
	// so two groups sharing one repo serialize on Git repo locks while one group
	// syncing multiple distinct repos runs in parallel.
	dirLock := m.lockForKey("dir:" + normalizeCachePath(dir))
	if err := dirLock.lock(ctx); err != nil {
		return SyncResult{}, err
	}
	defer dirLock.unlock()
	var empty SyncResult
	if dir != m.WorktreeDir(chatID) && dir != m.branchDir(chatID, repo, branch) {
		return empty, errors.New("工作树路径与项目绑定不符")
	}
	// Always clear any cached inspection state before validating or mutating the worktree.
	m.InvalidateWorktreeCache(dir)
	if !m.isGitRepo(ctx, repo) || branch == "" || strings.HasPrefix(branch, "-") {
		return empty, errors.New("源仓库或分支无效")
	}
	if _, err := m.execGit(ctx, repo, "check-ref-format", "refs/heads/"+branch); err != nil {
		return empty, errors.New("Git 分支名无效")
	}
	if err := manageddir.Ensure(m.dataDir, filepath.Dir(dir)); err != nil {
		return empty, err
	}
	st, err := os.Lstat(dir)
	exists := err == nil
	if exists && st.Mode().Type() != os.ModeDir {
		return empty, errors.New("工作树不是普通目录")
	}
	var existingMeta worktreeMeta
	var unverifiedLegacy bool
	if exists {
		existingMeta, err = m.validateWorktreeFull(ctx, repo, dir)
		if err != nil {
			return empty, err
		}
		err = m.verifySnapshot(ctx, repo, dir, branch, existingMeta)
		unverifiedLegacy = errors.Is(err, errUnknownSnapshot)
		if err != nil && !unverifiedLegacy {
			return empty, err
		}
		if !force && ttl > 0 && last > 0 && m.now().Sub(time.Unix(last, 0)) < ttl {
			if unverifiedLegacy {
				return empty, err
			}
			fullHash, res := m.currentCommitInfoFull(ctx, dir, branch)
			if res.Commit == "" {
				return empty, errors.New("无法读取已绑定提交")
			}
			if !strings.EqualFold(fullHash, existingMeta.headSHA) {
				return empty, errors.New("工作树提交已变化，请重新同步")
			}
			m.storeShortCommit(existingMeta.repoCommonDir, existingMeta.headSHA, res.Commit)
			m.storeWorktreeCache(repo, dir, branch, existingMeta, res.Commit)
			return res, nil
		}
	} else if !os.IsNotExist(err) {
		return empty, err
	}

	repoLockKey := existingMeta.repoCommonDir
	if repoLockKey == "" {
		if cd, _, rerr := m.resolveRepoCommonDir(ctx, repo); rerr == nil && cd != "" {
			repoLockKey = cd
		} else {
			repoLockKey = repo
		}
	}
	repoLock := m.lockForKey("repo:" + normalizeCachePath(repoLockKey))
	if err := repoLock.lock(ctx); err != nil {
		return empty, err
	}
	defer repoLock.unlock()

	ref := "refs/heads/" + branch
	remotes, err := m.execGit(ctx, repo, "remote")
	if err != nil {
		return empty, err
	}
	for _, name := range strings.Fields(remotes) {
		if name == "origin" {
			target := "refs/remotes/origin/" + branch
			if _, err = m.execGit(ctx, repo, "fetch", "--no-tags", "--no-prune", "--no-write-fetch-head", "--no-recurse-submodules", "--refmap=", "origin", "+"+ref+":"+target); err != nil {
				if ctx.Err() != nil {
					return empty, fmt.Errorf("远端分支拉取失败: %w", ctx.Err())
				}
				return empty, errors.New("远端分支拉取失败，未将缓存标为最新")
			}
			ref = target
			break
		}
	}
	hash, err := m.execGit(ctx, repo, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return empty, errors.New("未找到目标提交")
	}
	hash = strings.ToLower(strings.TrimSpace(hash))
	if !isHexSHA(hash) {
		return empty, errors.New("目标提交无效")
	}

	if exists && existingMeta.headSHA == hash {
		// Worktree is already verified clean and detached at the exact target commit;
		// skip redundant `git checkout --detach`.
		fullHash, res := m.currentCommitInfoFull(ctx, dir, ref)
		if res.Commit == "" || !strings.EqualFold(fullHash, hash) {
			return empty, errors.New("工作树提交不可读")
		}
		// A slow fetch can outlive the initial clean status check.
		freshMeta, err := m.validateWorktreeFull(ctx, repo, dir)
		if err != nil {
			return empty, err
		}
		if freshMeta.headSHA != hash || freshMeta.gitDir != existingMeta.gitDir {
			return empty, errors.New("工作树提交已变化，请重新同步")
		}
		if unverifiedLegacy {
			if err := m.saveSnapshot(repo, dir, branch, freshMeta, ""); err != nil {
				return empty, err
			}
		}
		res.Synced = true
		m.storeShortCommit(freshMeta.repoCommonDir, hash, res.Commit)
		m.storeWorktreeCache(repo, dir, branch, freshMeta, res.Commit)
		return res, nil
	}

	m.InvalidateWorktreeCache(dir)
	if exists {
		// Without a pre-upgrade baseline never orphan an unknown commit.
		if unverifiedLegacy {
			if _, err := m.execGit(ctx, repo, "merge-base", "--is-ancestor", existingMeta.headSHA, hash); err != nil {
				return empty, errors.New("工作树与目标分支存在分歧，请管理员先核对本地提交")
			}
		}
		// A slow fetch may have outlived a lock or a change to the checkout.
		current, verifyErr := m.validateWorktreeFull(ctx, repo, dir)
		if verifyErr != nil {
			return empty, verifyErr
		}
		if current.headSHA != existingMeta.headSHA || current.gitDir != existingMeta.gitDir {
			return empty, errors.New("工作树提交已变化，请重新同步")
		}
		// A cancellation or process exit can happen on either side of the
		// HEAD update. Record both allowed states before touching Git.
		if err := m.saveSnapshot(repo, dir, branch, current, hash); err != nil {
			return empty, err
		}
		_, err = m.execGit(ctx, dir, "--work-tree=.", "checkout", "--detach", hash)
	} else {
		// Reserve the exact directory. A failed add must not delete a directory
		// that appeared while we were fetching the branch.
		if err := os.Mkdir(dir, 0700); err != nil {
			return empty, err
		}
		reserved, statErr := os.Lstat(dir)
		if statErr != nil {
			return empty, statErr
		}
		_, err = m.execGit(ctx, repo, "worktree", "add", "--detach", dir, hash)
		if err != nil {
			m.cleanupFailedNewWorktree(repo, dir, reserved)
		}
	}
	if err != nil {
		m.InvalidateWorktreeCache(dir)
		return empty, err
	}
	fullHash, res := m.currentCommitInfoFull(ctx, dir, ref)
	if !strings.EqualFold(fullHash, hash) {
		m.InvalidateWorktreeCache(dir)
		return empty, errors.New("工作树提交校验失败")
	}
	if res.Commit == "" {
		m.InvalidateWorktreeCache(dir)
		return empty, errors.New("工作树提交不可读")
	}
	res.Synced = true
	freshMeta, err := m.validateWorktreeFull(ctx, repo, dir)
	if err != nil {
		return empty, err
	}
	if freshMeta.headSHA != hash || (exists && freshMeta.gitDir != existingMeta.gitDir) {
		return empty, errors.New("工作树提交已变化，请重新同步")
	}
	if err := m.saveSnapshot(repo, dir, branch, freshMeta, ""); err != nil {
		return empty, err
	}
	m.storeShortCommit(freshMeta.repoCommonDir, hash, res.Commit)
	m.storeWorktreeCache(repo, dir, branch, freshMeta, res.Commit)
	return res, nil
}

func (m *Manager) currentCommitInfoFull(ctx context.Context, gitDir, ref string) (string, SyncResult) {
	out, err := m.execGit(ctx, gitDir, "log", "-1", "--format=%H%x09%h%x09%s")
	if err != nil {
		return "", SyncResult{Ref: ref}
	}
	line := strings.TrimRight(out, "\r\n")
	parts := strings.SplitN(line, "\t", 3)
	res := SyncResult{Ref: ref}
	full := ""
	if len(parts) > 0 {
		full = strings.ToLower(strings.TrimSpace(parts[0]))
	}
	if len(parts) > 1 {
		res.Commit = strings.TrimSpace(parts[1])
	}
	if len(parts) > 2 {
		res.Subject = strings.TrimSpace(parts[2])
	}
	return full, res
}

func currentCommitInfo(ctx context.Context, gitDir, ref string) SyncResult {
	_, res := (&Manager{}).currentCommitInfoFull(ctx, gitDir, ref)
	return res
}

// StageAttachments writes downloaded WeCom images/files into groups/<chat>/tmp/<msgid>/.
func (m *Manager) StageAttachments(chatID, msgID string, images, files []wecom.MediaAttachment) (*StagedMedia, error) {
	if len(images) == 0 && len(files) == 0 {
		return nil, nil
	}
	if _, err := m.EnsureGroupLayout(chatID); err != nil {
		return nil, err
	}
	sub := SafeChatDirName(msgID)
	dir := filepath.Join(m.TmpDir(chatID), sub)
	parent, err := manageddir.Open(m.dataDir, m.TmpDir(chatID), false)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	if err := parent.Mkdir(sub, 0700); err != nil {
		return nil, err
	}
	target, err := parent.OpenRoot(sub)
	if err != nil {
		return nil, err
	}
	defer target.Close()
	staged := &StagedMedia{Dir: dir}
	for i, img := range images {
		name := fmt.Sprintf("img_%d_%s", i+1, sanitizeBase(img.FileName, "image.png"))
		p := filepath.Join(dir, name)
		if err := writeNewFile(target, name, img.Data); err != nil {
			return nil, err
		}
		staged.ImagePaths = append(staged.ImagePaths, p)
	}
	for i, f := range files {
		name := fmt.Sprintf("file_%d_%s", i+1, sanitizeBase(f.FileName, "attachment.bin"))
		p := filepath.Join(dir, name)
		if err := writeNewFile(target, name, f.Data); err != nil {
			return nil, err
		}
		staged.FilePaths = append(staged.FilePaths, p)
	}
	return staged, nil
}

type DocInfo struct {
	Name    string
	Size    int64
	ModTime time.Time
}

// SaveDocs archives uploaded or quoted WeCom files/images into groups/<chat>/docs/
// so every member in the group can reference them across future troubleshooting turns.
func (m *Manager) SaveDocs(chatID, customName string, images, files []wecom.MediaAttachment) ([]string, error) {
	all := make([]wecom.MediaAttachment, 0, len(files)+len(images))
	all = append(all, files...)
	all = append(all, images...)
	if len(all) == 0 {
		return nil, errors.New("未检测到附件，请发送文件/图片或引用含文件的消息")
	}
	if _, err := m.EnsureGroupLayout(chatID); err != nil {
		return nil, err
	}
	docsDir, err := manageddir.Open(m.dataDir, m.DocsDir(chatID), false)
	if err != nil {
		return nil, err
	}
	defer docsDir.Close()
	customBase := ""
	if strings.TrimSpace(customName) != "" {
		customBase = sanitizeBase(customName, "")
	}
	var saved []string
	for i, att := range all {
		const maxDocBytes = 20 * 1024 * 1024
		if len(att.Data) > maxDocBytes {
			return saved, fmt.Errorf("附件 %s 超过 20MB 上限", att.FileName)
		}
		fallback := fmt.Sprintf("doc_%d.bin", i+1)
		if att.Kind == "image" {
			fallback = fmt.Sprintf("image_%d.png", i+1)
		}
		name := sanitizeBase(att.FileName, fallback)
		if customBase != "" && len(all) == 1 {
			if filepath.Ext(customBase) == "" && filepath.Ext(name) != "" {
				name = customBase + filepath.Ext(name)
			} else {
				name = customBase
			}
		}
		name, err := archiveIn(docsDir, name, att.Data)
		if err != nil {
			return saved, err
		}
		saved = append(saved, name)
	}
	return saved, nil
}

// archiveDoc atomically reserves a non-existing target file via O_CREATE|O_EXCL
// without relying on hard links (compatible with exFAT/FAT32/network shares),
// and cleans up the placeholder file if writing or closing fails.
func archiveIn(dir *os.Root, name string, data []byte) (string, error) {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	stamp := time.Now().Format("0102_150405")
	const maxAttempts = 10000
	for i := 0; i < maxAttempts; i++ {
		candidate := name
		if i > 0 {
			candidate = fmt.Sprintf("%s_%s_%d%s", stem, stamp, i, ext)
		}
		err := writeNewFile(dir, candidate, data)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		return candidate, nil
	}
	return "", fmt.Errorf("归档文件名冲突过多: %s", name)
}

func (m *Manager) scanDocs(chatID string) ([]DocInfo, error) {
	dir, err := manageddir.Open(m.dataDir, m.DocsDir(chatID), false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return nil, err
	}
	out := make([]DocInfo, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || e.Type()&os.ModeSymlink != 0 || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		out = append(out, DocInfo{Name: e.Name(), Size: info.Size(), ModTime: info.ModTime()})
	}
	return out, nil
}

// ListDocs returns archived files in groups/<chat>/docs/ sorted by newest first.
func (m *Manager) ListDocs(chatID string) ([]DocInfo, error) {
	out, err := m.scanDocs(chatID)
	if err != nil || len(out) == 0 {
		return out, err
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ModTime.Equal(out[j].ModTime) {
			return out[i].ModTime.After(out[j].ModTime)
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// DeleteDoc removes a single archived document from groups/<chat>/docs/.
func (m *Manager) DeleteDoc(chatID, name string) error {
	trimmed := strings.TrimSpace(name)
	base := sanitizeBase(trimmed, "")
	if base == "" || base != trimmed || strings.ContainsAny(trimmed, `/\`) {
		return errors.New("无效的文件名")
	}
	dir, err := manageddir.Open(m.dataDir, m.DocsDir(chatID), false)
	if err != nil {
		return err
	}
	defer dir.Close()
	info, err := dir.Lstat(base)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("目标不是普通文档文件")
	}
	return dir.Remove(base)
}

// CleanupOldTmp deletes per-message temp directories older than maxAge across all groups.
func (m *Manager) CleanupOldTmp(maxAge time.Duration) (int, error) {
	return m.cleanupRooms("groups", "tmp", maxAge, nil)
}

// CleanupPrivateHomes deletes isolated per-session private home directories
// (<data_dir>/private/<kind>/<hash>) that have not been touched for maxAge.
func (m *Manager) CleanupPrivateHomes(maxAge time.Duration) (int, error) {
	return m.CleanupPrivateHomesWithFilter(maxAge, nil)
}

// CleanupPrivateHomesWithFilter deletes expired private home directories while
// allowing callers to skip protected/active paths via shouldSkip.
func (m *Manager) CleanupPrivateHomesWithFilter(maxAge time.Duration, shouldSkip func(homePath string) bool) (int, error) {
	return m.cleanupRooms("private", "", maxAge, shouldSkip)
}

func isWindowsReservedName(stem string) bool {
	switch strings.ToUpper(strings.TrimSpace(stem)) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

func sanitizeBase(name, fallback string) string {
	cleaned := strings.TrimSpace(strings.ReplaceAll(name, `\`, "/"))
	if cleaned == "" {
		return fallback
	}
	base := path.Base(cleaned)
	if base == "" || base == "." || base == ".." || base == "/" {
		return fallback
	}
	var b strings.Builder
	b.Grow(len(base))
	hasSafeChar := false
	for _, r := range base {
		if r < 0x20 || r == 0x7f {
			continue
		}
		switch r {
		case '<', '>', ':', '"', '/', '\\', '|', '?', '*':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
			if r != '.' && r != ' ' {
				hasSafeChar = true
			}
		}
	}
	s := strings.TrimLeft(b.String(), ". ")
	s = strings.TrimRight(s, ". ")
	if !hasSafeChar || s == "" || s == "." || s == ".." || strings.Trim(s, "._ ") == "" {
		return fallback
	}
	s = capBaseBytes(s, maxSanitizeBaseBytes)
	s = strings.TrimLeft(s, ". ")
	s = strings.TrimRight(s, ". ")
	if s == "" || s == "." || s == ".." || strings.Trim(s, "._ ") == "" {
		return fallback
	}
	stem := s
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	if isWindowsReservedName(strings.TrimRight(stem, " ")) {
		s = "_" + s
	}
	return s
}

func capBaseBytes(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	ext := path.Ext(s)
	if len(ext) > 24 || len(ext) >= limit {
		ext = ""
	}
	stem := strings.TrimSuffix(s, ext)
	maxStem := limit - len(ext)
	if maxStem <= 0 {
		return cutUTF8Bytes(s, limit)
	}
	cut := strings.TrimRight(cutUTF8Bytes(stem, maxStem), ". ")
	if cut == "" {
		return cutUTF8Bytes(s, limit)
	}
	return cut + ext
}

func cutUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	return s[:n]
}

func singleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

func (m *Manager) InspectWorktree(ctx context.Context, repo, dir, branch string) (SyncResult, error) {
	if err := ctx.Err(); err != nil {
		return SyncResult{}, err
	}
	lock := m.lockForKey("dir:" + normalizeCachePath(dir))
	if err := lock.lock(ctx); err != nil {
		return SyncResult{}, err
	}
	defer lock.unlock()
	meta, err := m.readWorktreeMeta(ctx, repo, dir)
	if err != nil {
		m.InvalidateWorktreeCache(dir)
		return SyncResult{}, err
	}
	if err := m.verifySnapshot(ctx, repo, dir, branch, meta); err != nil {
		m.InvalidateWorktreeCache(dir)
		return SyncResult{}, err
	}
	key := makeInspectKey(repo, dir, branch, meta)
	if commit, ok := m.lookupWorktreeCache(key.dir, key); ok {
		return SyncResult{Commit: commit, Ref: branch}, nil
	}
	if err := m.validateWorktreeStatus(ctx, dir, meta); err != nil {
		m.InvalidateWorktreeCache(dir)
		return SyncResult{}, err
	}
	commit, err := m.resolveShortCommit(ctx, dir, meta)
	if err != nil {
		return SyncResult{}, err
	}
	if commit == "" {
		return SyncResult{}, errors.New("Git 提交不可读")
	}
	freshMeta, err := m.readWorktreeMeta(ctx, repo, dir)
	if err != nil {
		return SyncResult{}, err
	}
	if freshMeta != meta {
		return SyncResult{}, errors.New("核对期间工作树已变化，请重试")
	}
	m.storeWorktreeCache(repo, dir, branch, freshMeta, commit)
	return SyncResult{Commit: commit, Ref: branch}, nil
}

// InspectWorktreeAllowDirty is for diagnostics only. Agent turns must use
// InspectWorktree after exclusive cleanup or read-only verification.
func (m *Manager) InspectWorktreeAllowDirty(ctx context.Context, repo, dir, branch string) (SyncResult, error) {
	if err := ctx.Err(); err != nil {
		return SyncResult{}, err
	}
	meta, err := m.readWorktreeMeta(ctx, repo, dir)
	if err != nil {
		m.InvalidateWorktreeCache(dir)
		return SyncResult{}, err
	}
	commit, err := m.resolveShortCommit(ctx, dir, meta)
	if err != nil {
		return SyncResult{}, err
	}
	if commit == "" {
		return SyncResult{}, errors.New("Git 提交不可读")
	}
	return SyncResult{Commit: commit, Ref: branch}, nil
}
