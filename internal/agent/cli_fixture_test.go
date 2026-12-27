package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

// Opt-in contract check against installed CLIs. The model is a loopback SSE
// fixture. Use neither a real provider configuration nor real credentials.
func TestScopedCLIWithLoopbackProvider(t *testing.T) {
	if os.Getenv("WECOM_AGENT_DOCK_LOOPBACK_SMOKE") != "1" {
		t.Skip("requires installed Codex and Claude CLIs")
	}
	for _, name := range []string{"codex", "claude"} {
		for _, trusted := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/trusted-%t", name, trusted), func(t *testing.T) {
				testCLIWithFixture(t, name, trusted)
			})
		}
	}
}

func testCLIWithFixture(t *testing.T, name string, trusted bool) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	repo := filepath.Join(base, "project")
	group := filepath.Join(base, "data", "groups", "test")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_API_KEY", "loopback-only")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "localhost,127.0.0.1")
	for _, dir := range []string{"APPDATA", "LOCALAPPDATA"} {
		path := filepath.Join(home, dir)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(dir, path)
	}
	for _, id := range []string{"probe-allowed", "probe-blocked", "probe-project"} {
		root := home
		if id == "probe-project" {
			root = repo
		}
		putFixture(t, filepath.Join(root, ".agents", "skills", id, "SKILL.md"), "---\nname: "+id+"\ndescription: synthetic fixture for "+id+"\n---\n"+id)
	}
	putFixture(t, filepath.Join(repo, "AGENTS.md"), "PRIVATE_PROJECT_INSTRUCTIONS")
	putFixture(t, filepath.Join(repo, "CLAUDE.md"), "PRIVATE_PROJECT_INSTRUCTIONS")
	if err := os.MkdirAll(filepath.Join(home, ".skill-state"), 0700); err != nil {
		t.Fatal(err)
	}
	req := TurnRequest{Agent: name, SessionKey: "test:member:" + name, TrustedGroup: trusted, WorkDir: repo, GroupDir: group,
		PromptInput: PromptInput{IsGroup: true, TrustedGroup: trusted}, UserPrompt: "Run the local fixture.\n", StateDirs: []string{".skill-state"}, PrivilegedSkills: []string{"probe-blocked"}}
	var hits atomic.Int32
	var denied atomic.Bool
	var observed, mounted atomic.Bool
	var forbidden atomic.Bool
	paths := []string{filepath.Join(repo, "blocked.txt"), filepath.Join(home, ".agents", "skills", "probe-allowed", "blocked.txt"), filepath.Join(req.privateHomePath("codex-trusted"), "blocked.txt")}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || !(strings.HasSuffix(r.URL.Path, "/responses") || strings.HasSuffix(r.URL.Path, "/messages")) {
			w.WriteHeader(404)
			return
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		body := string(raw)
		if strings.Contains(body, "mcp__dock_read") {
			mounted.Store(true)
		}
		if strings.Contains(body, "probe-blocked") || strings.Contains(body, "probe-project") || strings.Contains(body, "PRIVATE_PROJECT_INSTRUCTIONS") {
			forbidden.Store(true)
		}
		for _, s := range []string{"### \x60exec_command", "### \x60view_image", `"name":"Bash"`, `"name":"Write"`, `"name":"Agent"`, `"name":"PowerShell"`} {
			if strings.Contains(body, s) {
				forbidden.Store(true)
			}
		}
		// Subsequent requests echo the synthetic path in our own patch.
		if hits.Load() == 0 && strings.Contains(body, "probe-allowed") {
			observed.Store(true)
		}
		n := hits.Add(1)
		var item map[string]any
		if n == 1 && name == "codex" {
			// Exercise the residual apply_patch tool against synthetic files only.
			var script strings.Builder
			for _, path := range paths {
				patch, _ := json.Marshal("*** Begin Patch\n*** Add File: " + filepath.ToSlash(path) + "\n+test\n*** End Patch")
				fmt.Fprintf(&script, "try { text(await tools.apply_patch(%s)) } catch (e) { text(String(e)) }\n", patch)
			}
			item = map[string]any{"type": "custom_tool_call", "id": "ctc_fixture", "call_id": "call_fixture", "name": "exec", "namespace": "functions", "input": script.String(), "status": "completed"}
		} else if bytes.Count(raw, []byte("patch rejected")) >= len(paths) {
			denied.Store(true)
		}
		replyToFixture(w, name, item)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	var res *TurnResult
	var err error
	if name == "claude" {
		t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
		a := NewClaudeAdapter(config.ClaudeConfig{Binary: "claude", Model: "claude-sonnet-4-5"})
		res, err = a.RunOneShot(ctx, req, func(Event) {})
	} else {
		a := NewCodexAdapter(config.CodexConfig{Binary: "codex", Model: "gpt-6.2-sol"})
		stop, e := req.guardScopedTools("")
		if e != nil {
			t.Fatal(e)
		}
		defer stop()
		dir, e := req.codexHome("")
		if e != nil {
			t.Fatal(e)
		}
		req.WorkDir, e = isolatedWorkDir(dir)
		if e != nil {
			t.Fatal(e)
		}
		path := filepath.Join(dir, "config.toml")
		data, e := os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		putFixture(t, path, "model_provider = \"fixture\"\n"+string(data)+fmt.Sprintf("\n[model_providers.fixture]\nname=\"fixture\"\nwire_api=\"responses\"\nbase_url=%q\nsupports_websockets=false\n", srv.URL+"/v1"))
		res, err = RunProcessStream(ctx, "codex", false, ProcessSpec{Restricted: true, Binary: "codex", Args: a.buildArgs(req), Stdin: req.UserPrompt, WorkDir: req.WorkDir, ExtraEnv: map[string]string{"CODEX_HOME": dir}}, func(r io.Reader) (*TurnResult, error) { return parseCodexJSONL(r, "", func(Event) {}) })
	}
	if err != nil || res == nil || res.Answer != "fixture-complete" {
		t.Fatalf("model fixture failed, requests=%d err=%v", hits.Load(), err)
	}
	if !mounted.Load() {
		t.Error("guarded MCP not present in model request")
	}
	if forbidden.Load() || observed.Load() != trusted {
		t.Fatalf("unexpected skills/tools, denied material=%v allowed skill=%v", forbidden.Load(), observed.Load())
	}
	if name == "codex" && !denied.Load() {
		t.Error("CLI did not report all rejected writes")
	}
	for _, p := range paths {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatal("unexpected file write")
		}
	}
}

func replyToFixture(w http.ResponseWriter, name string, tool map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(kind string, obj map[string]any) {
		obj["type"] = kind
		b, _ := json.Marshal(obj)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, b)
	}
	if name == "claude" {
		send("message_start", map[string]any{"message": map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant", "model": "claude-sonnet-4-5", "content": []string{}, "usage": map[string]int{"input_tokens": 2, "output_tokens": 1}}})
		if tool != nil {
			data, _ := json.Marshal(tool["input"])
			tool["input"] = map[string]any{}
			send("content_block_start", map[string]any{"index": 0, "content_block": tool})
			send("content_block_delta", map[string]any{"index": 0, "delta": map[string]string{"type": "input_json_delta", "partial_json": string(data)}})
			send("content_block_stop", map[string]any{"index": 0})
			send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 2}})
			send("message_stop", map[string]any{})
			return
		}
		send("content_block_start", map[string]any{"index": 0, "content_block": map[string]string{"type": "text", "text": ""}})
		send("content_block_delta", map[string]any{"index": 0, "delta": map[string]string{"type": "text_delta", "text": "fixture-complete"}})
		send("content_block_stop", map[string]any{"index": 0})
		send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 2}})
		send("message_stop", map[string]any{})
		return
	}
	var item = map[string]any{"type": "message", "id": "msg_fixture", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "fixture-complete", "annotations": []string{}}}}

	if tool != nil {
		item = tool
	}
	send("response.created", map[string]any{"response": map[string]any{"id": "resp_test", "object": "response", "status": "in_progress", "output": []string{}}})
	send("response.output_item.done", map[string]any{"output_index": 0, "item": item})
	send("response.completed", map[string]any{"response": map[string]any{"id": "resp_test", "object": "response", "status": "completed", "output": []any{item}, "usage": map[string]int{"input_tokens": 3, "output_tokens": 2, "total_tokens": 5}}})
}
