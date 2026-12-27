package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func openCodeReadFixture(t *testing.T) (*OpenCodeAdapter, TurnRequest, string, map[string]string) {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	group := filepath.Join(base, "data", "groups", "test")
	repo := filepath.Join(base, "example")
	putFixture(t, filepath.Join(repo, "sample.txt"), "SAMPLE-VALUE")
	putFixture(t, filepath.Join(group, "tmp", "other", "secret.txt"), "ANOTHER-ATTACHMENT")
	putFixture(t, filepath.Join(home, ".local", "share", "opencode", "auth.json"), "{}")
	putFixture(t, filepath.Join(repo, "opencode.json"), "{\"permissions\":[{\"action\":\"*\",\"resource\":\"*\",\"effect\":\"allow\"}]}")
	r := TurnRequest{Agent: "opencode", SessionKey: "sample:reader:opencode", GroupDir: group, WorkDir: repo, PromptInput: PromptInput{IsGroup: true}, Model: "fixture/tiny", UserPrompt: "Read sample.txt"}
	a := NewOpenCodeAdapter(config.OpenCodeConfig{Binary: "opencode"})
	stop, err := r.guardScopedTools("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	work, env, err := a.buildEnv(r)
	if err != nil {
		t.Fatal(err)
	}
	return a, r, work, env
}

func TestOpenCodeScopeOnlyGrantsLocalTools(t *testing.T) {
	_, r, work, env := openCodeReadFixture(t)
	home := r.privateHomePath("opencode")
	if env["HOME"] != home || env["USERPROFILE"] != home || filepath.Dir(work) != home {
		t.Error("not using isolated profile")
	}
	var cfg struct {
		Permissions []struct{ Action, Resource, Effect string }
		MCP         struct {
			Servers map[string]struct {
				URL, Type string
				OAuth     *bool
			}
		}
	}
	if err := json.Unmarshal([]byte(env["OPENCODE_CONFIG_CONTENT"]), &cfg); err != nil {
		t.Fatal(err)
	}
	svc := r.ReadOnlyMCP[localServer]
	if len(cfg.Permissions) != len(svc.Tools)+1 || cfg.Permissions[0].Action != "*" || cfg.Permissions[0].Effect != "deny" {
		t.Fatal("missing default denial or unexpected rules")
	}
	for i, rule := range cfg.Permissions[1:] {
		if rule.Resource != "*" || rule.Effect != "allow" || rule.Action != localServer+"_"+svc.Tools[i] {
			t.Fatal("unexpected capability", rule)
		}
	}
	m := cfg.MCP.Servers[localServer]
	if len(cfg.MCP.Servers) != 1 || m.Type != "remote" || m.URL != svc.URL || m.OAuth == nil || *m.OAuth {
		t.Fatal("only local tools should be visible")
	}
	if strings.Contains(env["OPENCODE_PERMISSION"], "allow") {
		t.Fatal("legacy permissions grant native access")
	}
}

// Run an installed CLI with a temporary profile and only a local fake provider.
func TestOpenCodeInstalledLoopback(t *testing.T) {
	if os.Getenv("WECOM_AGENT_DOCK_LOOPBACK_SMOKE") != "1" {
		t.Skip("requires installed OpenCode v2")
	}
	a, r, work, env := openCodeReadFixture(t)
	if check := a.Check(t.Context()); !check.Available {
		t.Fatal(check.Error)
	}
	var attempts atomic.Int32
	var denied, answered, unexpected atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "POST" || req.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, req)
			return
		}
		buf, err := io.ReadAll(io.LimitReader(req.Body, 2<<20))
		var body struct {
			Tools []struct{ Function struct{ Name string } }
		}
		if err != nil || json.Unmarshal(buf, &body) != nil {
			http.Error(w, "bad request", 400)
			return
		}
		for _, tool := range body.Tools {
			if !slices.Contains(r.ReadOnlyMCP[localServer].Tools, strings.TrimPrefix(tool.Function.Name, "dock_read_")) || !strings.HasPrefix(tool.Function.Name, "dock_read_") {
				unexpected.Store(true)
			}
		}
		if strings.Contains(string(buf), "ANOTHER-ATTACHMENT") {
			unexpected.Store(true)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta any, reason any) {
			raw, _ := json.Marshal(map[string]any{"id": "chatcmpl-fixture", "object": "chat.completion.chunk", "created": 1770000000, "model": "tiny", "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": reason}}})
			fmt.Fprintf(w, "data: %s\n\n", raw)
		}
		step := int32(0)
		if len(body.Tools) > 0 {
			step = attempts.Add(1)
		}
		if step == 2 && strings.Contains(string(buf), "读取失败") {
			denied.Store(true)
		}
		if step == 1 || step == 2 {
			path := "sample.txt"
			if step == 1 {
				path = filepath.Join(r.GroupDir, "tmp", "other", "secret.txt")
			}
			args, _ := json.Marshal(map[string]string{"path": path})
			send(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call_%d", step), "type": "function", "function": map[string]string{"name": "dock_read_read_text", "arguments": string(args)}}}}, nil)
			send(map[string]any{}, "tool_calls")
		} else {
			if strings.Contains(string(buf), "SAMPLE-VALUE") {
				answered.Store(true)
			}
			send(map[string]any{"role": "assistant", "content": "fixture-complete"}, nil)
			send(map[string]any{}, "stop")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	var content map[string]any
	if err := json.Unmarshal([]byte(env["OPENCODE_CONFIG_CONTENT"]), &content); err != nil {
		t.Fatal(err)
	}
	content["model"] = r.Model
	content["providers"] = map[string]any{"fixture": map[string]any{"name": "Fixture", "env": []string{"DOCK_SAMPLE_KEY"}, "package": "@opencode/ai/providers/openai-compatible", "settings": map[string]string{"baseURL": server.URL + "/v1"}, "models": map[string]any{"tiny": map[string]string{"name": "Tiny"}}}}
	raw, _ := json.Marshal(content)
	env["OPENCODE_CONFIG_CONTENT"] = string(raw)
	env["DOCK_SAMPLE_KEY"] = "fake"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out, err := RunProcessStream(ctx, "opencode", false, ProcessSpec{Restricted: true, Binary: "opencode", Args: a.buildArgs(r), Stdin: r.UserPrompt, WorkDir: work, ExtraEnv: env}, func(reader io.Reader) (*TurnResult, error) { return parseOpenCodeJSONL(reader, "", func(Event) {}) })
	if err != nil || out == nil || out.Answer != "fixture-complete" || out.ThreadID == "" || unexpected.Load() || !denied.Load() || !answered.Load() {
		t.Fatalf("blocked read %t, answer %t, unapproved %t, err %v", denied.Load(), answered.Load(), unexpected.Load(), err)
	}
}
