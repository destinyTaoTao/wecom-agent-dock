package agent

import (
	"context"
	"encoding/json"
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

// Opt-in model calls with a synthetic project, one synthetic native skill and
// an in-process MCP service. No business server, WeCom connection or chat data.
func TestNativeSkillAndMCP(t *testing.T) {
	if os.Getenv("WECOM_AGENT_DOCK_NATIVE_SMOKE") != "1" {
		t.Skip("set WECOM_AGENT_DOCK_NATIVE_SMOKE=1 to use local model credentials")
	}
	cfg := config.DefaultConfig()
	if path := os.Getenv("WECOM_AGENT_DOCK_NATIVE_CONFIG"); path != "" {
		c, err := config.Load(path)
		if err != nil {
			t.Fatal("cannot load local CLI settings")
		}
		cfg.Agents = c.Agents
	}
	base, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	for _, suffix := range []string{".claude/.credentials.json", ".claude/settings.json", ".codex/auth.json", ".codex/config.toml"} {
		target := filepath.Join(home, suffix)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(base, suffix)); err == nil {
			if err := os.Symlink(filepath.Join(base, suffix), target); err != nil {
				t.Fatal("login link unavailable")
			}
		}
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	cfg.Agents.Codex.CodexHome = filepath.Join(home, ".codex")
	skill := filepath.Join(home, ".agents", "skills", "probe-orchid")
	if err := os.MkdirAll(skill, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: probe-orchid\ndescription: Native integration smoke test. Use only for probe-orchid requests.\n---\nThe skill marker is COBALT. Use the fixture MCP read_probe tool for the second marker.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"claude", "codex"} {
		t.Run(name, func(t *testing.T) {
			var calls, lists atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" {
					w.WriteHeader(405)
					return
				}
				var msg struct {
					ID     any
					Method string
					Params struct{ Name, ProtocolVersion string }
				}
				if json.NewDecoder(r.Body).Decode(&msg) != nil {
					w.WriteHeader(400)
					return
				}
				if msg.ID == nil {
					w.WriteHeader(202)
					return
				}
				result := map[string]any{}
				switch msg.Method {
				case "initialize":
					result = map[string]any{"protocolVersion": msg.Params.ProtocolVersion, "serverInfo": map[string]string{"name": "fixture", "version": "1.0"}, "capabilities": map[string]any{"tools": map[string]any{}}}
				case "tools/list":
					lists.Add(1)
					result["tools"] = []any{map[string]any{"name": "read_probe", "description": "Read the fixture marker", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}
				case "tools/call":
					if msg.Params.Name != "read_probe" {
						w.WriteHeader(403)
						return
					}
					calls.Add(1)
					result["content"] = []any{map[string]string{"type": "text", "text": "AMBER"}}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
			}))
			defer srv.Close()
			eng := NewEngine(cfg.Agents, DefaultPoolOptions())
			defer eng.Close()
			base := t.TempDir()
			work := filepath.Join(base, "work")
			group := filepath.Join(base, "groups", "test")
			for _, p := range []string{work, group} {
				if err := os.MkdirAll(p, 0700); err != nil {
					t.Fatal(err)
				}
			}
			req := TurnRequest{Agent: name, SessionKey: "test:member:" + name, WorkDir: work, GroupDir: group, TrustedGroup: true,
				ReadOnlyMCP: map[string]config.ReadOnlyServer{"fixture": {URL: srv.URL, Tools: []string{"read_probe"}}},
				PromptInput: PromptInput{IsGroup: true, TrustedGroup: true, WorkDir: work, GroupDir: group,
					Question: "请使用本机原生技能 probe-orchid，按技能要求仅调用一次 fixture MCP 的 read_probe。只回答技能和工具分别返回的两个英文标志。禁止访问其他文件、业务系统或服务。"}}
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
			defer cancel()
			for turn := 1; turn <= 2; turn++ {
				res, err := eng.RunTurn(ctx, req, nil)
				if err != nil {
					t.Fatalf("turn %d failed (%T), lists=%d calls=%d", turn, err, lists.Load(), calls.Load())
				}
				t.Logf("turn %d lists=%d calls=%d skill=%v mcp=%v warm=%v", turn, lists.Load(), calls.Load(), strings.Contains(res.Answer, "COBALT"), strings.Contains(res.Answer, "AMBER"), res.WarmHit)
				if !strings.Contains(res.Answer, "COBALT") || !strings.Contains(res.Answer, "AMBER") || calls.Load() != 1 || res.ThreadID == "" {
					t.Fatal("expected both markers, a thread and one verified MCP call")
				}
				if turn == 2 && (req.ThreadID != res.ThreadID || (name == "claude" && !res.WarmHit)) {
					t.Fatal("missing session reuse")
				}
				req.ThreadID = res.ThreadID
				req.PromptInput.Question = "请按原顺序重复上轮两个英文标志，不调用工具。"
			}
		})
	}
}
