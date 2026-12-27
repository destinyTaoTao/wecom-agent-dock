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
	scope.attachments.clear()
	if _, err := scope.read(ctx, map[string]string{"path": attach}); err == nil {
		t.Fatal("file remained visible while idle")
	}
	if _, _, err := scope.attachmentImage(png); err == nil {
		t.Fatal("image remained visible while idle")
	}
	scope.attachments.set(TurnRequest{FilePaths: []string{sibling}})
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
