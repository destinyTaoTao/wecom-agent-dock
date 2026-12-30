package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

const (
	maxReadBytes    = 4 << 20
	maxListingBytes = 48 << 10
)

// A warm process may span many messages, but its file capability lasts
// exactly one SendTurn. Expose a read-only snapshot to concurrent MCP calls.
type turnFiles struct {
	journal        journalProofs
	tables         *tableScope
	larkIdentity   string
	receipts       queryReceipts
	trusted, admin bool
	scopes         map[string]bool
	files, images  []string
	docs           map[string]bool
}
type turnResources struct{ active atomic.Pointer[turnFiles] }

func (a *turnResources) set(req TurnRequest) {
	current := &turnFiles{files: slices.Clone(req.FilePaths), images: slices.Clone(req.ImagePaths)}
	current.trusted, current.admin = req.trustedOperator(), req.PromptInput.IsAdmin
	if current.trusted {
		current.scopes = queryScopes(req.ReadOnlyMCP)
	}
	if current.trusted && req.TrustedLarkDocsAs != "" {
		current.docs = turnDocuments(req.PromptInput)
		current.larkIdentity = req.TrustedLarkDocsAs
		current.tables = newTableScope(req.PromptInput, req.TrustedLarkTables, req.TrustedLarkDocsAs)
	}
	a.active.Store(current)
}
func (a *turnResources) clear() { a.active.Store(nil) }
func (a *turnResources) permits(path string, imageOnly bool) bool {
	if a == nil || !filepath.IsAbs(path) {
		return false
	}
	current := a.active.Load()
	if current == nil {
		return false
	}
	norm := normalizePathForCompare(path)
	for _, p := range current.images {
		if normalizePathForCompare(p) == norm {
			return true
		}
	}
	if !imageOnly {
		for _, p := range current.files {
			if normalizePathForCompare(p) == norm {
				return true
			}
		}
	}
	return false
}

type readScope struct {
	work         string
	docs         string
	trees        []string
	projects     []string
	worktrees    string
	files        []string
	resources    *turnResources
	aliases      map[string]string
	skills       map[string]string
	skillRoots   map[string]bool
	hostJournals map[string]bool
	private      []string
}

func (r TurnRequest) readScope(source string) readScope {
	scope := readScope{work: r.WorkDir, aliases: map[string]string{}, resources: &turnResources{},
		skills: map[string]string{}, skillRoots: map[string]bool{}}
	scope.resources.set(r)
	user, _ := os.UserHomeDir()
	data := filepath.Dir(filepath.Dir(r.GroupDir))
	if filepath.IsAbs(data) {
		scope.private = append(scope.private, data)
		for _, name := range []string{"private", "secrets", "groups", "skills"} {
			scope.private = append(scope.private, filepath.Join(data, name))
		}
	}
	if filepath.IsAbs(r.GroupDir) {
		for _, n := range []string{"CONTEXT.md", "FAQ.md"} {
			scope.files = append(scope.files, filepath.Join(r.GroupDir, n))
		}
		scope.worktrees = filepath.Join(r.GroupDir, "worktrees")
		scope.docs = filepath.Join(r.GroupDir, "docs")
		scope.trees = append(scope.trees, scope.docs)
	}
	for _, dir := range append([]string{r.WorkDir}, r.ExtraDirs...) {
		if !filepath.IsAbs(dir) || filepath.Dir(dir) == dir || normalizePathForCompare(dir) == normalizePathForCompare(user) || normalizePathForCompare(dir) == normalizePathForCompare(data) || normalizePathForCompare(dir) == normalizePathForCompare(r.GroupDir) {
			continue
		}
		if len(r.ExtraDirs) == 1 && normalizePathForCompare(scope.work) == normalizePathForCompare(r.GroupDir) {
			scope.work = filepath.Clean(dir)
		}
		scope.projects = append(scope.projects, filepath.Clean(dir))
		scope.trees = append(scope.trees, filepath.Clean(dir))
	}
	addSkill := func(name, dir string) {
		if !filepath.IsAbs(dir) || name == "" {
			return
		}
		scope.skills[name] = dir
		scope.skillRoots[normalizePathForCompare(dir)] = true
		scope.trees = append(scope.trees, dir)
	}
	for _, dir := range r.SkillDirs {
		addSkill(filepath.Base(dir), dir)
	}
	if r.trustedOperator() && user != "" {
		all, entries := scanLiveSkillsCached(user, source)
		for name, dir := range r.skillPolicy().visibleSkills(all, entries) {
			addSkill(name, dir)
			for _, kind := range []string{"codex-trusted", "claude-trusted"} {
				scope.aliases[filepath.Join(r.privateHomePath(kind), "skills", name)] = dir
			}
		}
	}
	// A configured journal belongs to the host user. The per-member copy is
	// accessible only via read_skill_notes, never via file aliases or search.
	scope.hostJournals = make(map[string]bool)
	for _, q := range r.TrustedQueries {
		if dir := scope.skills[q.Skill]; dir != "" && q.Journal != "" {
			scope.hostJournals[journalPathKey(filepath.Join(dir, filepath.FromSlash(q.Journal)))] = true
		}
	}
	slices.SortFunc(scope.trees, func(a, b string) int { return len(b) - len(a) })
	return scope
}

func journalPathKey(path string) string {
	return strings.ToLower(filepath.ToSlash(filepath.Clean(path)))
}

func blockedFile(name string) bool {
	name = strings.ToLower(name)
	if strings.HasPrefix(name, ".") || strings.Contains(name, "~") || strings.TrimRight(name, " .") != name || strings.HasPrefix(name, "bot.db-") || strings.ContainsAny(name, ":\r\n") {
		return true
	}
	switch name {
	case "node_modules", "private", "target", "vendor", "__pycache__", "secrets", "credentials", "credentials.json", "auth.json", "config.yaml", "config.yml", "bot.db", "bot.log", "id_rsa", "id_ed25519", "agents.md":
		return true
	}
	switch filepath.Ext(name) {
	case ".pem", ".key", ".pfx", ".p12", ".jks", ".keystore", ".kdbx", ".sqlite", ".db", ".exe", ".dll", ".so", ".jar", ".class":
		return true
	}
	return false
}

func (s readScope) location(raw string) (string, string, error) {
	if raw == "" {
		raw = "."
	}
	if !filepath.IsAbs(raw) {
		if !filepath.IsLocal(raw) {
			return "", "", fs.ErrPermission
		}
		raw = filepath.Join(s.work, raw)
	}
	target := filepath.Clean(raw)
	for alias, dir := range s.aliases {
		if isPathSameOrAncestor(alias, target) {
			rel, err := filepath.Rel(alias, target)
			if err != nil {
				return "", "", fs.ErrPermission
			}
			target = filepath.Join(dir, rel)
			break
		}
	}
	if s.hostJournals[journalPathKey(target)] {
		return "", "", fs.ErrPermission
	}
	if s.resources.permits(target, false) {
		return filepath.Dir(target), filepath.Base(target), nil
	}
	for _, file := range s.files {
		if normalizePathForCompare(file) == normalizePathForCompare(target) && filepath.Clean(file) == target {
			return filepath.Dir(file), filepath.Base(file), nil
		}
	}
	for _, dir := range s.trees {
		if !filepath.IsAbs(dir) || !isPathSameOrAncestor(dir, target) {
			continue
		}
		for _, sensitive := range s.private {
			if !isPathSameOrAncestor(sensitive, dir) && isPathSameOrAncestor(sensitive, target) {
				return "", "", fs.ErrPermission
			}
		}
		rel, err := filepath.Rel(dir, target)
		if err != nil || !filepath.IsLocal(rel) {
			return "", "", fs.ErrPermission
		}
		if rel != "." {
			for _, name := range strings.Split(filepath.ToSlash(rel), "/") {
				if blockedFile(name) {
					return "", "", fs.ErrPermission
				}
			}
		}
		return dir, rel, nil
	}
	return "", "", fs.ErrPermission
}

func (s readScope) open(raw string) (*os.Root, string, error) {
	dir, rel, err := s.location(raw)
	if err != nil {
		return nil, "", err
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, "", fs.ErrPermission
	}
	// Recheck the whole path at use time. An indexed project may have
	// been replaced by a symlink in a parent directory since discovery.
	if resolved, ok := canonicalPath(dir); !ok || normalizePathForCompare(resolved) != normalizePathForCompare(dir) {
		return nil, "", fs.ErrPermission
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, "", err
	}
	part := ""
	for _, name := range strings.Split(filepath.ToSlash(rel), "/") {
		part = filepath.Join(part, name)
		st, err := root.Lstat(part)
		if err != nil || st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			root.Close()
			return nil, "", fs.ErrPermission
		}
	}
	return root, rel, nil
}

func textFile(root *os.Root, rel string) ([]byte, error) {
	st, err := root.Lstat(rel)
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxReadBytes {
		return nil, fs.ErrInvalid
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxReadBytes+1))
	if err != nil || len(raw) > maxReadBytes || bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return nil, fs.ErrInvalid
	}
	// Never expose the middle of a private key through pagination or search.
	if bytes.Contains(raw, []byte("PRIVATE KEY")) && bytes.Contains(raw, []byte("-----BEGIN")) {
		return nil, fs.ErrPermission
	}
	return raw, nil
}

func (s readScope) attachmentImage(raw string) ([]byte, string, error) {
	clean := filepath.Clean(raw)
	archived := s.docs != "" && filepath.IsAbs(clean) && normalizePathForCompare(filepath.Dir(clean)) == normalizePathForCompare(s.docs)
	if !archived && !s.resources.permits(clean, true) {
		return nil, "", fs.ErrPermission
	}
	root, rel, err := s.open(clean)
	if err != nil {
		return nil, "", err
	}
	defer root.Close()
	const maxImage = 5 << 20
	if st, err := root.Lstat(rel); err != nil || !st.Mode().IsRegular() || st.Size() > maxImage {
		return nil, "", fs.ErrInvalid
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxImage+1))
	if err != nil || len(data) > maxImage {
		return nil, "", fs.ErrInvalid
	}
	mime := http.DetectContentType(data)
	switch mime {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return data, mime, nil
	}
	return nil, "", fs.ErrInvalid
}

// A skill can contain its own credentials, executable adapters and private
// configuration next to the guide. The CLI needs the guide, not those files.
func skillDoc(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".md", ".mdx", ".rst":
		return true
	}
	return false
}

func (s readScope) openArgument(args map[string]string) (*os.Root, string, error) {
	p := args["path"]
	if name, supplied := args["skill"]; supplied {
		dir, ok := s.skills[name]
		if !ok {
			return nil, "", fs.ErrPermission
		}
		// Resolve Markdown links to another already-authorized skill by name.
		// Never traverse the source directory's actual parent on disk.
		p, _, _ = strings.Cut(filepath.ToSlash(p), "#")
		if sibling, found := strings.CutPrefix(p, "../"); found {
			next, rel, valid := strings.Cut(sibling, "/")
			dir, ok = s.skills[next]
			if !ok || !valid || !skillDoc(rel) {
				return nil, "", fs.ErrPermission
			}
			p = rel
		}
		p = filepath.FromSlash(p)
		if p != "" && !filepath.IsLocal(p) {
			return nil, "", fs.ErrPermission
		}
		p = filepath.Join(dir, p)
	}
	return s.open(p)
}

// Honor simple heading anchors in skill guides. A renamed heading falls back
// to the file's beginning so a stale link never hides the entire document.
func skillHeadingLine(raw []byte, path string) int {
	_, anchor, found := strings.Cut(path, "#")
	if !found || anchor == "" {
		return 1
	}
	anchor, err := url.PathUnescape(anchor)
	if err != nil {
		return 1
	}
	anchor = strings.ToLower(anchor)
	n := 0
	for line := range bytes.Lines(raw) {
		n++
		if !bytes.HasPrefix(line, []byte("#")) {
			continue
		}
		s := strings.TrimLeft(string(line), "#")
		if len(s) == 0 || s[0] != ' ' && s[0] != '\t' {
			continue
		}
		slug := strings.Map(func(r rune) rune {
			switch {
			case unicode.IsSpace(r):
				return '-'
			case unicode.IsLetter(r) || unicode.IsNumber(r) || r == '-' || r == '_':
				return unicode.ToLower(r)
			}
			return -1
		}, strings.TrimSpace(s))
		if slug == anchor {
			return n
		}
	}
	return 1
}

func (s readScope) read(ctx context.Context, args map[string]string) (string, error) {
	root, rel, err := s.openArgument(args)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if s.skillRoots[normalizePathForCompare(root.Name())] && !skillDoc(rel) {
		return "", fs.ErrPermission
	}
	var raw []byte
	resolvedPath := filepath.Join(root.Name(), rel)
	if strings.EqualFold(filepath.Ext(rel), ".docx") && (normalizePathForCompare(root.Name()) == normalizePathForCompare(s.docs) || s.resources.permits(resolvedPath, false)) {
		raw, err = readWordText(ctx, root, rel)
	} else {
		raw, err = textFile(root, rel)
	}
	if err != nil {
		return "", err
	}
	raw = []byte(wecom.RedactSecrets(string(raw)))
	start := 1
	if args["skill"] != "" && args["start_line"] == "" {
		start = skillHeadingLine(raw, args["path"])
	}
	if v := args["start_line"]; v != "" {
		start, err = strconv.Atoi(v)
		if err != nil || start < 1 {
			return "", fs.ErrInvalid
		}
	}
	var out strings.Builder
	lineNo := 0
	for line := range bytes.Lines(raw) {
		lineNo++
		if lineNo < start {
			continue
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if out.Len() >= maxListingBytes || lineNo-start >= 400 {
			fmt.Fprintf(&out, "[截断，下次从第 %d 行读取]", lineNo)
			break
		}
		fmt.Fprintf(&out, "%d: %s\n", lineNo, clipLine(line, 8192))
	}
	return out.String(), nil
}

func clipLine(line []byte, n int) string {
	line = bytes.TrimRight(line, "\r\n")
	if len(line) <= n {
		return string(line)
	}
	for n > 0 && !utf8.RuneStart(line[n]) {
		n--
	}
	return string(line[:n]) + "…"
}

func (s readScope) scan(ctx context.Context, args map[string]string) (string, error) {
	root, rel, err := s.openArgument(args)
	if err != nil {
		return "", err
	}
	defer root.Close()
	var re *regexp.Regexp
	if q := args["pattern"]; q != "" {
		if len(q) > 500 {
			return "", fs.ErrInvalid
		}
		re, err = regexp.Compile(q)
		if err != nil {
			return "", err
		}
	}
	glob := args["glob"]
	if _, err := filepath.Match(glob, ""); err != nil {
		return "", err
	}
	var out strings.Builder
	skillOnly := s.skillRoots[normalizePathForCompare(root.Name())]
	visited, hits, total := 0, 0, 0
	truncated := false
	err = fs.WalkDir(root.FS(), filepath.ToSlash(rel), func(path string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			truncated = true
			return nil
		}
		visited++
		if visited > 20000 || hits >= 150 || total > 48<<20 || out.Len() >= maxListingBytes {
			truncated = true
			return fs.SkipAll
		}
		if path != "." && (blockedFile(entry.Name()) || entry.Type()&(os.ModeSymlink|os.ModeIrregular) != 0) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		abs := filepath.Join(root.Name(), filepath.FromSlash(path))
		if len(s.hostJournals) != 0 && s.hostJournals[journalPathKey(abs)] {
			return nil
		}
		for _, blocked := range s.private {
			if normalizePathForCompare(abs) == normalizePathForCompare(blocked) {
				return fs.SkipDir
			}
		}
		if entry.IsDir() {
			if path != "." && s.skillRoots[normalizePathForCompare(abs)] {
				return fs.SkipDir
			}
			return nil
		}
		if skillOnly && !skillDoc(path) {
			return nil
		}
		if glob != "" {
			if match, _ := filepath.Match(glob, entry.Name()); !match {
				return nil
			}
		}
		if re == nil {
			fmt.Fprintln(&out, path)
			hits++
			return nil
		}
		data, err := textFile(root, filepath.FromSlash(path))
		if err != nil {
			return nil
		}
		total += len(data)
		lineNo := 0
		for line := range bytes.Lines(data) {
			lineNo++
			if re.Match(line) {
				// Raw matching is a fast prefilter only. Never reveal that a
				// particular secret exists via a redacted line or hit count.
				clean := []byte(wecom.RedactSecrets(string(line)))
				if !re.Match(clean) {
					continue
				}
				fmt.Fprintf(&out, "%s:%d: %s\n", path, lineNo, clipLine(clean, 500))
				hits++
				if hits >= 100 || out.Len() >= maxListingBytes {
					truncated = true
					return fs.SkipAll
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if truncated {
		out.WriteString("[结果不完整，请缩小目录或文件范围]")
	}
	if out.Len() == 0 {
		return "未在可读的文本文件中找到匹配项。", nil
	}
	return out.String(), nil
}

func (s readScope) tools() localTools {
	return localTools{
		"read_text":   {description: "Read up to 400 numbered lines of UTF-8 text, a group/attached DOCX body, or SKILL.md. Use an absolute authorized path or one relative to the given project. For a skill guide, set skill to its installed name and path to SKILL.md, references/topic.md#heading or ../another-visible-skill/SKILL.md. Optional start_line is a string.", required: []string{"path"}, optional: []string{"start_line", "skill"}, run: s.read},
		"git_history": {description: "Read the latest 20 local commit subjects and dates at HEAD. Optional path must be an authorized project root. Optional file is a single existing visible file relative to that root.", optional: []string{"path", "file"}, run: s.gitHistory},
		"list_files":  {description: "List visible project files under path. Optional glob matches the filename, e.g. *.go. Paths are relative to the root. Set skill to an installed skill name to list its documentation.", optional: []string{"path", "glob", "skill"}, run: s.scan},
		"search_text": {description: "Search UTF-8 source or documents with a Go regular expression. Optional path (directory or file) and filename glob. Results include line numbers. Set skill to an installed name to search its documentation.", required: []string{"pattern"}, optional: []string{"path", "glob", "skill"}, run: s.scan},
	}
}

func (r *TurnRequest) guardScopedTools(source string) (func(), error) {
	return r.guardSessionTools(source, nil)
}
func (r *TurnRequest) guardSessionTools(source string, active *turnResources) (func(), error) {
	if r.draftRoot != "" {
		r.ReadOnlyMCP = nil
		return func() {}, nil
	}
	if r.nativeGroup() {
		// Also protect direct adapter invocations from injecting a second MCP config.
		r.ReadOnlyMCP = nil
	}
	if !r.scoped() {
		return func() {}, nil
	}
	scope := r.readScope(source)
	if active != nil {
		scope.resources = active
	}
	tools := scope.tools()
	if active != nil || len(r.ImagePaths) > 0 || len(r.DocNames) > 0 {
		tools["read_image"] = localTool{description: "Open one current image attachment or an archived image in this group's docs/ by its exact absolute path.", required: []string{"path"}, image: scope.attachmentImage}
	}
	if r.trustedOperator() {
		r.addTrustedQueries(tools, source, scope.resources)
	}
	return r.guardTurnTools(tools, scope.resources)
}
