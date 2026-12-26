package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type Manager struct {
	dataDir          string
	adminDisplayName string
	mu               sync.Mutex
	syncLocks        map[string]*sync.Mutex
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

func NewManager(dataDir, adminDisplayName string) *Manager {
	adminDisplayName = strings.TrimSpace(adminDisplayName)
	if adminDisplayName == "" {
		adminDisplayName = "开发负责人"
	}
	return &Manager{
		dataDir:          dataDir,
		adminDisplayName: adminDisplayName,
		syncLocks:        make(map[string]*sync.Mutex),
	}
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

func (m *Manager) lockForChat(chatID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	lk, ok := m.syncLocks[chatID]
	if !ok {
		lk = &sync.Mutex{}
		m.syncLocks[chatID] = lk
	}
	return lk
}

var safeDirChars = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// SafeChatDirName maps a WeCom chatID to a deterministic, traversal-proof directory name.
func SafeChatDirName(chatID string) string {
	trimmed := strings.TrimSpace(chatID)
	if safeDirChars.MatchString(trimmed) && trimmed != "." && trimmed != ".." {
		return trimmed
	}
	sum := sha256.Sum256([]byte(trimmed))
	var prefix strings.Builder
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			prefix.WriteRune(r)
			if prefix.Len() >= 20 {
				break
			}
		}
	}
	if prefix.Len() == 0 {
		return "chat_" + hex.EncodeToString(sum[:8])
	}
	return prefix.String() + "_" + hex.EncodeToString(sum[:6])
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
func (m *Manager) EnsureGroupLayout(chatID string) (string, error) {
	dir := m.GroupDir(chatID)
	for _, sub := range []string{dir, m.DocsDir(chatID), m.TmpDir(chatID)} {
		if err := os.MkdirAll(sub, 0o700); err != nil {
			return "", fmt.Errorf("mkdir %s: %w", sub, err)
		}
	}
	faqPath := m.FAQFile(chatID)
	if _, err := os.Stat(faqPath); errors.Is(err, os.ErrNotExist) {
		initial := "# 群高频结论与 FAQ\n\n> 通过回复机器人答案并发送 `/pin` 沉淀确认过的排查结论。\n"
		if err := os.WriteFile(faqPath, []byte(initial), 0o600); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// DefaultContextTemplate generates a concise, high-signal CONTEXT.md with escalation ticket rules.
func (m *Manager) DefaultContextTemplate(project, branch, envNote string) string {
	var b strings.Builder
	b.WriteString("# 群背景\n")
	if project != "" {
		b.WriteString("- 项目：" + project)
		if branch != "" {
			b.WriteString(" | 绑定分支：" + branch)
		}
		b.WriteString("\n")
	}
	if envNote != "" {
		b.WriteString("- 环境与迭代说明：" + envNote + "\n")
	}
	b.WriteString("- 接口/需求文档目录：`docs/` | 历史高频结论：`FAQ.md`\n\n")
	b.WriteString("# 排查规则\n")
	b.WriteString("1. 优先参考本文件、`FAQ.md`、`docs/`，结合接口定义和只读日志/数据库/配置工具按类或接口精准定位，避免无目的全仓扫描。\n")
	b.WriteString("2. 区分已验证的事实、代码逻辑与未验证项；给出关键文件:行号、表名、配置键或 TraceId 作为证据。\n")
	b.WriteString(fmt.Sprintf("3. 若排查确认属于【后端真实 Bug 需改代码】、【需求逻辑歧义】或【缺少环境权限】，不要猜测，按以下格式输出升级单并提醒 @%s 介入：\n", m.AdminDisplayName()))
	b.WriteString("   - 现象与触发条件：\n")
	b.WriteString("   - 已查证位置（文件:行号 / TraceId）：\n")
	b.WriteString("   - 根因判断：\n")
	b.WriteString("   - 建议修改点或需确认事项：\n")
	return b.String()
}

func (m *Manager) ReadContext(chatID string) string {
	b, err := os.ReadFile(m.ContextFile(chatID))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (m *Manager) WriteContext(chatID, content string) (string, error) {
	if _, err := m.EnsureGroupLayout(chatID); err != nil {
		return "", err
	}
	content = strings.TrimSpace(content)
	if content != "" {
		content += "\n"
	}
	if err := atomicWriteFile(m.ContextFile(chatID), []byte(content)); err != nil {
		return "", err
	}
	return m.ContextHash(chatID), nil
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
	b, err := os.ReadFile(m.FAQFile(chatID))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (m *Manager) AppendFAQ(chatID, question, conclusion, pinnedBy string) (string, error) {
	if _, err := m.EnsureGroupLayout(chatID); err != nil {
		return "", err
	}
	cur := m.ReadFAQ(chatID)
	var entry strings.Builder
	entry.WriteString(fmt.Sprintf("\n## [%s]", time.Now().Format("2006-01-02 15:04")))
	if pinnedBy != "" {
		entry.WriteString(" (pinned by " + pinnedBy + ")")
	}
	entry.WriteString("\n")
	if q := strings.TrimSpace(question); q != "" {
		entry.WriteString("- 问题：" + truncateRunes(singleLine(q), 200) + "\n")
	}
	entry.WriteString(strings.TrimSpace(conclusion) + "\n")

	next := strings.TrimRight(cur, "\n") + "\n" + entry.String()
	if err := atomicWriteFile(m.FAQFile(chatID), []byte(next)); err != nil {
		return "", err
	}
	return m.ContextHash(chatID), nil
}

func (m *Manager) ClearFAQ(chatID string) (string, error) {
	if _, err := m.EnsureGroupLayout(chatID); err != nil {
		return "", err
	}
	initial := "# 群高频结论与 FAQ\n\n> 通过回复机器人答案并发送 `/pin` 沉淀确认过的排查结论。\n"
	if err := atomicWriteFile(m.FAQFile(chatID), []byte(initial)); err != nil {
		return "", err
	}
	return m.ContextHash(chatID), nil
}

func (m *Manager) ContextHash(chatID string) string {
	h := sha256.New()
	if b, err := os.ReadFile(m.ContextFile(chatID)); err == nil {
		h.Write(b)
	}
	h.Write([]byte{0})
	if b, err := os.ReadFile(m.FAQFile(chatID)); err == nil {
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// IsGitRepo checks whether dir is inside a valid git repository.
func IsGitRepo(ctx context.Context, dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	_, err := runGit(ctx, dir, "rev-parse", "--git-dir")
	return err == nil
}

// BranchExistsInRepo checks whether branch exists locally or under origin/.
func BranchExistsInRepo(ctx context.Context, repoDir, branch string) bool {
	if !IsGitRepo(ctx, repoDir) || strings.TrimSpace(branch) == "" || strings.HasPrefix(branch, "-") {
		return false
	}
	for _, ref := range []string{"refs/heads/" + branch, "refs/remotes/origin/" + branch} {
		if _, err := runGit(ctx, repoDir, "show-ref", "--verify", "--quiet", ref); err == nil {
			return true
		}
	}
	// Try remote ls-remote quickly if not yet fetched locally
	out, err := runGit(ctx, repoDir, "ls-remote", "--heads", "origin", branch)
	return err == nil && strings.TrimSpace(out) != ""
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

func validateWorktree(ctx context.Context, repo, dir string) error {
	_, err := validateWorktreeCommit(ctx, repo, dir)
	return err
}

// validateWorktreeCommit verifies detached-HEAD identity and clean working tree
// in minimal git subprocesses (2 rev-parse + 1 status instead of 5 calls) and
// returns the verified short commit hash.
func validateWorktreeCommit(ctx context.Context, repo, dir string) (string, error) {
	meta, err := os.Lstat(filepath.Join(dir, ".git"))
	if err != nil || !meta.Mode().IsRegular() {
		return "", errors.New("非独立 worktree，拒绝同步")
	}
	repoCommonRaw, err := runGit(ctx, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	a, err := os.Stat(strings.TrimSpace(repoCommonRaw))
	if err != nil {
		return "", err
	}
	dirInfoRaw, err := runGit(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir", "--abbrev-ref", "HEAD", "--short", "HEAD")
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimSpace(dirInfoRaw), "\n")
	if len(lines) < 3 {
		return "", errors.New("工作树信息不完整，拒绝覆盖")
	}
	b, err := os.Stat(strings.TrimSpace(lines[0]))
	if err != nil {
		return "", err
	}
	if !os.SameFile(a, b) {
		return "", errors.New("工作树与源仓库不匹配，请重新 /init")
	}
	if strings.TrimSpace(lines[1]) != "HEAD" {
		return "", errors.New("工作树未处于 detached HEAD，拒绝覆盖")
	}
	status, err := runGit(ctx, dir, "status", "--porcelain", "--untracked-files=normal")
	if err != nil || status != "" {
		return "", errors.New("工作树存在本地改动或状态未知，拒绝覆盖")
	}
	return strings.TrimSpace(lines[2]), nil
}

func (m *Manager) SyncWorktree(ctx context.Context, chatID, repo, dir, branch string, last int64, ttl time.Duration, force bool) (SyncResult, error) {
	lk := m.lockForChat(chatID)
	lk.Lock()
	defer lk.Unlock()
	var empty SyncResult
	if dir != m.WorktreeDir(chatID) && dir != m.branchDir(chatID, repo, branch) {
		return empty, errors.New("工作树路径与项目绑定不符")
	}
	if !IsGitRepo(ctx, repo) || branch == "" || strings.HasPrefix(branch, "-") {
		return empty, errors.New("源仓库或分支无效")
	}
	if _, err := runGit(ctx, repo, "check-ref-format", "refs/heads/"+branch); err != nil {
		return empty, errors.New("Git 分支名无效")
	}
	_, err := os.Lstat(dir)
	exists := err == nil
	if exists {
		if err = validateWorktree(ctx, repo, dir); err != nil {
			return empty, err
		}
		if !force && ttl > 0 && last > 0 && time.Since(time.Unix(last, 0)) < ttl {
			res := currentCommitInfo(ctx, dir, branch)
			if res.Commit == "" {
				return empty, errors.New("无法读取已绑定提交")
			}
			return res, nil
		}
	} else if !os.IsNotExist(err) {
		return empty, err
	}
	ref := "refs/heads/" + branch
	remotes, err := runGit(ctx, repo, "remote")
	if err != nil {
		return empty, err
	}
	for _, name := range strings.Fields(remotes) {
		if name == "origin" {
			target := "refs/remotes/origin/" + branch
			if _, err = runGit(ctx, repo, "fetch", "--no-tags", "origin", "+"+ref+":"+target); err != nil {
				if ctx.Err() != nil {
					return empty, fmt.Errorf("远端分支拉取失败: %w", ctx.Err())
				}
				return empty, errors.New("远端分支拉取失败，未将缓存标为最新")
			}
			ref = target
			break
		}
	}
	hash, err := runGit(ctx, repo, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return empty, errors.New("未找到目标提交")
	}
	hash = strings.TrimSpace(hash)
	if exists {
		_, err = runGit(ctx, dir, "checkout", "--detach", hash)
	} else {
		if err = os.MkdirAll(filepath.Dir(dir), 0700); err == nil {
			_, err = runGit(ctx, repo, "worktree", "add", "--detach", dir, hash)
		}
	}
	if err != nil {
		return empty, err
	}
	actual, err := runGit(ctx, dir, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(actual) != hash {
		return empty, errors.New("工作树提交校验失败")
	}
	res := currentCommitInfo(ctx, dir, ref)
	if res.Commit == "" {
		return empty, errors.New("工作树提交不可读")
	}
	res.Synced = true
	return res, nil
}

func currentCommitInfo(ctx context.Context, gitDir, ref string) SyncResult {
	out, err := runGit(ctx, gitDir, "log", "-1", "--format=%h%x09%s")
	if err != nil {
		return SyncResult{Ref: ref}
	}
	parts := strings.SplitN(strings.TrimSpace(out), "\t", 2)
	res := SyncResult{Ref: ref}
	if len(parts) > 0 {
		res.Commit = parts[0]
	}
	if len(parts) > 1 {
		res.Subject = parts[1]
	}
	return res
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.WaitDelay = 300 * time.Millisecond
	if runtime.GOOS == "windows" {
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			// Terminate the whole git child tree (e.g. git-remote-https.exe)
			// so cancelled fetches never leave orphaned helpers holding repo handles.
			tk := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
			if err := tk.Run(); err != nil {
				return cmd.Process.Kill()
			}
			return nil
		}
	}
	// Never hang waiting for interactive credential prompts.
	cmd.Env = append(config.FilterBotEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.String(), nil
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
	if sub == "" {
		sub = fmt.Sprintf("msg_%d", time.Now().UnixMilli())
	}
	dir := filepath.Join(m.TmpDir(chatID), sub)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	staged := &StagedMedia{Dir: dir}
	for i, img := range images {
		name := fmt.Sprintf("img_%d_%s", i+1, sanitizeBase(img.FileName, "image.png"))
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, img.Data, 0o600); err != nil {
			return nil, err
		}
		staged.ImagePaths = append(staged.ImagePaths, p)
	}
	for i, f := range files {
		name := fmt.Sprintf("file_%d_%s", i+1, sanitizeBase(f.FileName, "attachment.bin"))
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, f.Data, 0o600); err != nil {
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
	docsDir := m.DocsDir(chatID)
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
		name, err := archiveDoc(docsDir, name, att.Data)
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
func archiveDoc(dir, name string, data []byte) (string, error) {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	stamp := time.Now().Format("0102_150405")
	const maxAttempts = 10000
	for i := 0; i < maxAttempts; i++ {
		candidate := name
		if i > 0 {
			candidate = fmt.Sprintf("%s_%s_%d%s", stem, stamp, i, ext)
		}
		target := filepath.Join(dir, candidate)
		f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, writeErr := f.Write(data)
		closeErr := f.Close()
		if writeErr != nil {
			_ = os.Remove(target)
			return "", writeErr
		}
		if closeErr != nil {
			_ = os.Remove(target)
			return "", closeErr
		}
		return candidate, nil
	}
	return "", fmt.Errorf("归档文件名冲突过多: %s", name)
}

// ListDocs returns archived files in groups/<chat>/docs/ sorted by newest first.
func (m *Manager) ListDocs(chatID string) ([]DocInfo, error) {
	entries, err := os.ReadDir(m.DocsDir(chatID))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []DocInfo
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, DocInfo{Name: e.Name(), Size: info.Size(), ModTime: info.ModTime()})
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].ModTime.After(out[i].ModTime) {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out, nil
}

// DeleteDoc removes a single archived document from groups/<chat>/docs/.
func (m *Manager) DeleteDoc(chatID, name string) error {
	trimmed := strings.TrimSpace(name)
	base := sanitizeBase(trimmed, "")
	if base == "" || base != trimmed || strings.ContainsAny(trimmed, `/\`) {
		return errors.New("无效的文件名")
	}
	target := filepath.Join(m.DocsDir(chatID), base)
	info, err := os.Lstat(target)
	if err != nil {
		return err
	}
	if info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("目标不是普通文档文件")
	}
	return os.Remove(target)
}

// CleanupOldTmp deletes per-message temp directories older than maxAge across all groups.
func (m *Manager) CleanupOldTmp(maxAge time.Duration) (int, error) {
	groupsRoot := filepath.Join(m.dataDir, "groups")
	entries, err := os.ReadDir(groupsRoot)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	for _, ge := range entries {
		if !ge.IsDir() {
			continue
		}
		tmpDir := filepath.Join(groupsRoot, ge.Name(), "tmp")
		items, err := os.ReadDir(tmpDir)
		if err != nil {
			continue
		}
		for _, item := range items {
			info, err := item.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Before(cutoff) {
				if err := os.RemoveAll(filepath.Join(tmpDir, item.Name())); err == nil {
					removed++
				}
			}
		}
	}
	return removed, nil
}

// CleanupPrivateHomes deletes isolated per-session private home directories
// (<data_dir>/private/<kind>/<hash>) that have not been touched for maxAge.
func (m *Manager) CleanupPrivateHomes(maxAge time.Duration) (int, error) {
	return m.CleanupPrivateHomesWithFilter(maxAge, nil)
}

// CleanupPrivateHomesWithFilter deletes expired private home directories while
// allowing callers to skip protected/active paths via shouldSkip.
func (m *Manager) CleanupPrivateHomesWithFilter(maxAge time.Duration, shouldSkip func(homePath string) bool) (int, error) {
	if maxAge <= 0 {
		return 0, nil
	}
	privateRoot := filepath.Join(m.dataDir, "private")
	kinds, err := os.ReadDir(privateRoot)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	for _, kind := range kinds {
		if !kind.IsDir() || kind.Type()&os.ModeSymlink != 0 {
			continue
		}
		kindDir := filepath.Join(privateRoot, kind.Name())
		homes, err := os.ReadDir(kindDir)
		if err != nil {
			continue
		}
		for _, home := range homes {
			if !home.IsDir() || home.Type()&os.ModeSymlink != 0 {
				continue
			}
			homePath := filepath.Join(kindDir, home.Name())
			if shouldSkip != nil && shouldSkip(homePath) {
				continue
			}
			latest := latestModTime(homePath)
			if !latest.IsZero() && latest.Before(cutoff) {
				if err := os.RemoveAll(homePath); err == nil {
					removed++
				}
			}
		}
	}
	return removed, nil
}

func latestModTime(dir string) time.Time {
	return latestModTimeBounded(dir, 5, 4096)
}

func latestModTimeBounded(dir string, maxDepth, maxEntries int) time.Time {
	var latest time.Time
	if info, err := os.Lstat(dir); err == nil {
		latest = info.ModTime()
	}
	visited := 0
	truncated := false
	var walk func(cur string, depth int)
	walk = func(cur string, depth int) {
		entries, err := os.ReadDir(cur)
		if err != nil {
			return
		}
		for _, e := range entries {
			visited++
			if maxEntries > 0 && visited > maxEntries {
				truncated = true
				return
			}
			if e.Type()&os.ModeSymlink != 0 {
				continue
			}
			if info, err := e.Info(); err == nil && info.ModTime().After(latest) {
				latest = info.ModTime()
			}
			if e.IsDir() && depth < maxDepth {
				walk(filepath.Join(cur, e.Name()), depth+1)
				if truncated {
					return
				}
			}
		}
	}
	walk(dir, 1)
	if truncated {
		return time.Now()
	}
	return latest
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
	s := strings.TrimLeft(b.String(), " ")
	s = strings.TrimRight(s, ". ")
	if !hasSafeChar || s == "" || s == "." || s == ".." || strings.Trim(s, "._ ") == "" {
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

func atomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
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
	commit, err := validateWorktreeCommit(ctx, repo, dir)
	if err != nil {
		return SyncResult{}, err
	}
	if commit == "" {
		return SyncResult{}, errors.New("Git 提交不可读")
	}
	return SyncResult{Commit: commit, Ref: branch}, nil
}
