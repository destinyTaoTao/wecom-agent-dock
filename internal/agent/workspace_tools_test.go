package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func putFixture(t *testing.T, path, contents string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWorkspaceGuardBoundaries(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	repo := filepath.Join(base, "project")
	g := filepath.Join(base, "data", "groups", "one")
	r := TurnRequest{WorkDir: repo, GroupDir: g, SessionKey: "one:a:codex", TrustedGroup: true, PrivilegedSkills: []string{"admin"}, PromptInput: PromptInput{IsGroup: true}}
	putFixture(t, filepath.Join(repo, "src", "read.go"), "one\n查询记录\npassword=fixture-private-only")
	putFixture(t, filepath.Join(repo, "other.go"), "-----BEGIN PRIVATE "+"KEY-----\nSECRET_FRAGMENT\n-----END PRIVATE "+"KEY-----")
	putFixture(t, filepath.Join(repo, ".git", "config"), "HIDDEN")
	putFixture(t, filepath.Join(repo, "config.yaml"), "HIDDEN")
	putFixture(t, filepath.Join(repo, ".env"), "HIDDEN")
	secret := putFixture(t, filepath.Join(base, "data", "private", "login"), "HIDDEN")
	foreign := putFixture(t, filepath.Join(base, "data", "groups", "two", "FAQ.md"), "HIDDEN")
	sibling := putFixture(t, filepath.Join(g, "tmp", "msg-other", "notes"), "HIDDEN")
	attach := putFixture(t, filepath.Join(g, "tmp", "msg-current", "notes"), "only-me")
	png := putFixture(t, filepath.Join(g, "tmp", "msg-current", "test.png"), "\x89PNG\r\n\x1a\nfixture")
	doc := putFixture(t, filepath.Join(g, "docs", "manual.md"), "manual")
	putFixture(t, filepath.Join(home, ".agents", "skills", "lookup", "SKILL.md"), "live-skill")
	admin := putFixture(t, filepath.Join(home, ".agents", "skills", "admin", "SKILL.md"), "HIDDEN")
	if err := os.Symlink(secret, filepath.Join(repo, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(secret), filepath.Join(repo, "linkdir")); err != nil {
		t.Fatal(err)
	}
	r.FilePaths = []string{attach}
	r.ImagePaths = []string{png}
	scope := r.readScope("")
	ctx := t.Context()
	for target, want := range map[string]string{"src/read.go": "2: 查询记录", doc: "manual", attach: "only-me", filepath.Join(r.privateHomePath("codex-trusted"), "skills", "lookup", "SKILL.md"): "live-skill", filepath.Join(r.privateHomePath("claude-trusted"), "skills", "lookup", "SKILL.md"): "live-skill"} {
		got, err := scope.read(ctx, map[string]string{"path": target})
		if err != nil || !strings.Contains(got, want) || strings.Contains(got, "fixture-private-only") {
			t.Errorf("read %s: %q %v", filepath.Base(target), got, err)
		}
	}
	for _, target := range []string{"../project2/file", "other.go", "link.txt", "linkdir/login", ".git/config", ".env", "config.yaml", admin, foreign, sibling, secret, home, filepath.Join(g, "tmp"), "src/read.go:alt"} {
		if _, err := scope.read(ctx, map[string]string{"path": target, "start_line": "2"}); err == nil {
			t.Errorf("unscoped read: %q", target)
		}
	}
	for _, args := range []map[string]string{{"glob": "*.go"}, {"pattern": "查询|HIDDEN|SECRET_FRAGMENT|password|fixture-private-only"}} {
		got, err := scope.scan(ctx, args)
		if err != nil || !strings.Contains(got, "read.go") || strings.Contains(got, "HIDDEN") || strings.Contains(got, "SECRET_FRAGMENT") || strings.Contains(got, "fixture-private-only") {
			t.Fatalf("scan: %q, %v", got, err)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := scope.scan(canceled, nil); err == nil {
		t.Fatal("ignored cancellation")
	}
	cl := NewClaudeAdapter(config.ClaudeConfig{})
	key := cl.SessionFingerprint(r)
	stop, err := r.guardScopedTools("")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	target := r.ReadOnlyMCP[localServer].URL
	rpc := func(method, name string, args map[string]any, origin string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 0, "method": method, "params": map[string]any{"name": name, "arguments": args}})
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, target, bytes.NewReader(body))
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, out := rpc("tools/list", "", nil, ""); code != 200 || !strings.Contains(out, "read_image") || !strings.Contains(out, "search_text") || !strings.Contains(out, "readOnlyHint") {
		t.Fatalf("tool list %d %q", code, out)
	}
	if code, out := rpc("tools/call", "read_image", map[string]any{"path": png}, ""); code != 200 || !strings.Contains(out, "image/png") {
		t.Fatalf("image %d %q", code, out)
	}
	if _, out := rpc("tools/call", "read_image", map[string]any{"path": secret}, ""); !strings.Contains(out, "isError") {
		t.Fatal("read unrelated image")
	}
	if code, out := rpc("tools/call", "read_text", map[string]any{"path": "src/read.go", "start_line": "2"}, ""); code != 200 || !strings.Contains(out, "查询记录") || strings.Contains(out, "fixture-private-only") {
		t.Fatalf("read %d %q", code, out)
	}
	if code, _ := rpc("tools/call", "read_text", map[string]any{"path": "src/read.go", "cmd": "anything"}, ""); code != 403 {
		t.Fatal("accepted command")
	}
	if code, _ := rpc("tools/call", "write", nil, ""); code != 403 {
		t.Fatal("accepted write")
	}
	if code, _ := rpc("tools/list", "", nil, "https://example.invalid"); code != 404 {
		t.Fatal("accepted cross-origin browser request")
	}
	r.ReadOnlyMCP = nil
	r.FilePaths = nil
	if key != cl.SessionFingerprint(r) {
		t.Fatal("attachments should not restart the process")
	}
	scope.resources.clear()
	if _, err := scope.read(ctx, map[string]string{"path": attach}); err == nil {
		t.Fatal("file remained visible while idle")
	}
	if _, _, err := scope.attachmentImage(png); err == nil {
		t.Fatal("image remained visible while idle")
	}
	scope.resources.set(TurnRequest{FilePaths: []string{sibling}})
	if _, err := scope.read(ctx, map[string]string{"path": attach}); err == nil {
		t.Fatal("file visible to next turn")
	}
	if _, err := scope.read(ctx, map[string]string{"path": sibling}); err != nil {
		t.Fatal("current file not available")
	}
}

func TestGuardStopCancelsLocalCalls(t *testing.T) {
	started, done := make(chan struct{}), make(chan struct{})
	r := TurnRequest{}
	stop, err := r.guardTools(localTools{"wait": {run: func(ctx context.Context, _ map[string]string) (string, error) {
		close(started)
		<-ctx.Done()
		close(done)
		return "", ctx.Err()
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	go func() {
		resp, e := http.Post(r.ReadOnlyMCP[localServer].URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":0,"method":"tools/call","params":{"name":"wait","arguments":{}}}`))
		if e == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("tool never started")
	}
	stop()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("orphaned local call")
	}
}

func TestScopedCLIRejectsImplicitPermissions(t *testing.T) {
	base := t.TempDir()
	t.Setenv("USERPROFILE", base)
	t.Setenv("HOME", base)
	skill := putFixture(t, filepath.Join(base, ".agents", "skills", "bad", "SKILL.md"), "hidden")
	r := TurnRequest{GroupDir: filepath.Join(base, "data", "groups", "one"), SessionKey: "a:b:codex", WorkDir: filepath.Join(base, "project"), PromptInput: PromptInput{IsGroup: true}}
	setup := NewCodexAdapter(config.CodexConfig{})
	home, err := r.codexHome("")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil || !strings.Contains(string(data), filepath.ToSlash(skill)) || strings.Contains(string(data), "enabled = true") || strings.Contains(string(data), `= "write"`) {
		t.Fatal("restricted host skill or network policy missing")
	}
	for _, id := range []string{"", "resume-id"} {
		r.ThreadID = id
		args := strings.Join(setup.buildArgs(r), " ")
		for _, f := range []string{"hooks", "shell_tool", "unified_exec", "view_image", "multi_agent", "plugins"} {
			if !strings.Contains(args, "--disable "+f+" ") {
				t.Fatalf("unrestricted feature %q in %q", f, args)
			}
		}
	}
	for _, trusted := range []bool{false, true} {
		r.TrustedGroup = trusted
		stop, err := r.guardScopedTools("")
		if err != nil {
			t.Fatal(err)
		}
		args := NewClaudeAdapter(config.ClaudeConfig{}).buildBaseArgs(r, "", false)
		stop()
		r.ReadOnlyMCP = nil
		for i, arg := range args {
			if arg == "--allowedTools" || arg == "--tools" {
				for _, tool := range strings.Split(args[i+1], ",") {
					if tool == "ToolSearch" || trusted && tool == "Skill" || strings.HasPrefix(tool, "mcp__dock_read__") {
						continue
					}
					t.Fatalf("unexpected tool %q", tool)
				}
			}
		}
	}
}

func TestSkillDocumentationDoesNotGrantLocalConfiguration(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".agents", "skills", "diagnostics")
	putFixture(t, filepath.Join(dir, "SKILL.md"), "Start with references/guide.md")
	putFixture(t, filepath.Join(dir, "references", "guide.md"), "use diagnostics")
	putFixture(t, filepath.Join(dir, "adapters", "logs", "README.md"), "log guide")
	putFixture(t, filepath.Join(dir, "state", "learning", "journal.md"), "learned mapping")
	for _, name := range []string{"config.json", "cookies.json", "state/connections.json", "scripts/tool.py", "adapters/logs/local_settings.yaml", "session.txt", "references/.private/notes.md"} {
		putFixture(t, filepath.Join(dir, filepath.FromSlash(name)), "PRIVATE_CONTENT")
	}
	req := TurnRequest{WorkDir: t.TempDir(), SessionKey: "one:m:codex", GroupDir: filepath.Join(t.TempDir(), "groups", "one"), TrustedGroup: true, PromptInput: PromptInput{IsGroup: true}}
	putFixture(t, filepath.Join(req.WorkDir, "scripts", "tool.py"), "project code")
	scope := req.readScope("")
	for _, path := range []string{"config.json", "scripts/tool.py", "cookies.json", "state/connections.json", "adapters/logs/local_settings.yaml", "session.txt"} {
		if _, err := scope.read(t.Context(), map[string]string{"path": filepath.Join(dir, filepath.FromSlash(path))}); err == nil {
			t.Errorf("skill state read as documentation %s", path)
		}
	}
	for _, name := range []string{"SKILL.md", "references/guide.md", "adapters/logs/README.md", "state/learning/journal.md"} {
		if _, err := scope.read(t.Context(), map[string]string{"skill": "diagnostics", "path": name}); err != nil {
			t.Errorf("native skill cannot read its documentation %s: %v", name, err)
		}
	}
	for _, args := range []map[string]string{{"path": dir}, {"path": dir, "pattern": "PRIVATE_CONTENT|diagnostics"}, {"skill": "diagnostics", "pattern": "use|PRIVATE_CONTENT"}} {
		out, err := scope.scan(t.Context(), args)
		if err != nil || !strings.Contains(out, "guide.md") || strings.Contains(out, "PRIVATE_CONTENT") || strings.Contains(out, "config.json") || strings.Contains(out, "tool.py") {
			t.Errorf("wrong documentation visibility %q, %v", out, err)
		}
	}
	if _, err := scope.read(t.Context(), map[string]string{"path": "scripts/tool.py"}); err != nil {
		t.Fatal("project source became inaccessible")
	}
	for _, args := range []map[string]string{{"skill": "absent", "path": "scripts/tool.py"}, {"skill": "diagnostics", "path": "../other/SKILL.md"}, {"skill": "diagnostics", "path": filepath.Join(req.WorkDir, "scripts", "tool.py")}} {
		if _, err := scope.read(t.Context(), args); err == nil {
			t.Error("skill argument allowed fallback or escape")
		}
	}
	req.PrivilegedSkills = []string{"diagnostics"}
	if _, err := req.readScope("").read(t.Context(), map[string]string{"skill": "diagnostics", "path": "SKILL.md"}); err == nil {
		t.Fatal("hidden skill exposed through alias")
	}
}

func TestNativeSkillLinksAndPersonalJournalBoundaries(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, ".agents", "skills")
	dir := filepath.Join(root, "demo")
	putFixture(t, filepath.Join(dir, "SKILL.md"), "See references/steps.md#检查-abc")
	putFixture(t, filepath.Join(dir, "references", "steps.md"), "Preamble\n## 检查 `ABC`\nVerify results\n")
	shared := filepath.Join(root, "shared")
	putFixture(t, filepath.Join(shared, "SKILL.md"), "Shared conventions")
	putFixture(t, filepath.Join(shared, "settings.json"), "PRIVATE_CONTENT")
	putFixture(t, filepath.Join(root, "hidden", "SKILL.md"), "PRIVATE_CONTENT")
	journal := putFixture(t, filepath.Join(shared, "references", "personal.md"), "PRIVATE_CONTENT")
	req := TurnRequest{
		WorkDir: t.TempDir(), GroupDir: filepath.Join(t.TempDir(), "groups", "demo"), SessionKey: "g:user:cli",
		TrustedGroup: true, PromptInput: PromptInput{IsGroup: true}, PrivilegedSkills: []string{"hidden"},
		TrustedQueries: map[string]config.TrustedQuery{"read": {Skill: "shared", Journal: "references/personal.md"}},
	}
	scope := req.readScope("")
	for path, want := range map[string]string{
		"references/steps.md#检查-abc":                 "2: ## 检查",
		"references/steps.md#%E6%A3%80%E6%9F%A5-abc": "2: ## 检查",
		"../shared/SKILL.md":                         "1: Shared conventions",
	} {
		got, err := scope.read(t.Context(), map[string]string{"skill": "demo", "path": path})
		if err != nil || !strings.HasPrefix(got, want) {
			t.Errorf("reference %q: %q %v", path, got, err)
		}
	}
	got, err := scope.read(t.Context(), map[string]string{"skill": "demo", "path": "references/steps.md#检查-abc", "start_line": "3"})
	if err != nil || !strings.HasPrefix(got, "3: Verify") {
		t.Errorf("lost pagination: %q %v", got, err)
	}
	for _, args := range []map[string]string{
		{"path": journal}, {"skill": "shared", "path": "references/personal.md"},
		{"skill": "demo", "path": "../shared/references/personal.md#header"},
		{"skill": "demo", "path": "../shared/settings.json#foo.md"},
		{"skill": "demo", "path": "../hidden/SKILL.md"},
		{"skill": "demo", "path": "../shared/../hidden/SKILL.md"},
		{"skill": "absent", "path": "../shared/SKILL.md"},
		{"skill": "demo", "path": "../../other/SKILL.md"},
	} {
		if _, e := scope.read(t.Context(), args); e == nil {
			t.Errorf("unexpected access %v", args)
		}
	}
	for _, args := range []map[string]string{
		{"skill": "shared"}, {"skill": "shared", "pattern": "PRIVATE_CONTENT"}, {"path": journal, "pattern": "PRIVATE_CONTENT"},
	} {
		if body, _ := scope.scan(t.Context(), args); strings.Contains(body, "personal.md") || strings.Contains(body, "PRIVATE_CONTENT") {
			t.Error("host journal visible via scan")
		}
	}
}

func TestWorkspaceToolsForwardSlashAttachments(t *testing.T) {
	base := t.TempDir()
	group := filepath.Join(base, "data", "groups", "slash")
	png := putFixture(t, filepath.Join(group, "tmp", "msg-1", "pic.png"), "\x89PNG\r\n\x1a\nfixture")
	docx := putFixture(t, filepath.Join(group, "tmp", "msg-1", "spec.docx"), testWord(t, `<w:document xmlns:w="urn:sample"><w:body><w:p><w:r><w:t>需求正文内容</w:t></w:r></w:p></w:body></w:document>`))
	req := TurnRequest{
		WorkDir:     filepath.Join(base, "project"),
		GroupDir:    group,
		SessionKey:  "slash:u:claude",
		ImagePaths:  []string{png},
		FilePaths:   []string{docx},
		PromptInput: PromptInput{IsGroup: true},
	}
	scope := req.readScope("")
	if _, mime, err := scope.attachmentImage(filepath.ToSlash(png)); err != nil || mime != "image/png" {
		t.Fatalf("attachmentImage with forward slashes failed: mime=%q err=%v", mime, err)
	}
	got, err := scope.read(t.Context(), map[string]string{"path": filepath.ToSlash(docx)})
	if err != nil || !strings.Contains(got, "需求正文内容") {
		t.Fatalf("read .docx attachment with forward slashes failed: got=%q err=%v", got, err)
	}
}
