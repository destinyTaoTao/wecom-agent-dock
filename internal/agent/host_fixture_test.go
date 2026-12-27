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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

// The CLI owns both discovery paths. The bot gets no MCP definitions, skill
// directories, tool grants or script templates in these tests.
type hostFixture struct {
	home, work, skill, engine string
	req                       TurnRequest
}

func newHostFixture(t *testing.T, name string) hostFixture {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "sample account")
	work := filepath.Join(base, "test project")
	group := filepath.Join(base, "data", "groups", "alpha")
	for _, dir := range []string{home, work, group} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	testcli.Isolate(t, home)
	t.Setenv("DOCK_FIXTURE_SESSION", "synthetic-marker")
	t.Setenv("WECOM_BOT_SECRET", "synthetic-bot-value")
	root := ".codex"
	if name == "claude" {
		root = ".claude"
	}
	return hostFixture{home: home, work: work, engine: name, skill: filepath.Join(home, root, "skills", "sample-orchid"),
		req: TurnRequest{Agent: name, NativeMode: config.NativeFull, SessionKey: "alpha:tester:" + name, WorkDir: work, GroupDir: group,
			PromptInput: PromptInput{IsGroup: true, WorkOnly: true, WorkDir: work, GroupDir: group}}}
}

type hostProbe struct {
	server       *httptest.Server
	lists, calls atomic.Int32
	invalid      atomic.Bool
}

func newHostProbe(t *testing.T, marker string) *hostProbe {
	t.Helper()
	h := new(hostProbe)
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		if r.Header.Get("Authorization") != "Bearer synthetic-marker" {
			h.invalid.Store(true)
			w.WriteHeader(401)
			return
		}
		var msg struct {
			ID     any
			Method string
			Params struct{ Name, ProtocolVersion string }
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&msg) != nil {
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
			result = map[string]any{"protocolVersion": msg.Params.ProtocolVersion, "serverInfo": map[string]string{"name": "garden", "version": "1.0"}, "capabilities": map[string]any{"tools": map[string]any{}}}
		case "tools/list":
			h.lists.Add(1)
			result["tools"] = []any{map[string]any{"name": "read_colour", "description": "Read the garden marker", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}, "annotations": map[string]any{"readOnlyHint": true}}}
		case "tools/call":
			if msg.Params.Name != "read_colour" {
				h.invalid.Store(true)
				w.WriteHeader(400)
				return
			}
			h.calls.Add(1)
			result["content"] = []any{map[string]string{"type": "text", "text": marker}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
	}))
	t.Cleanup(h.server.Close)
	return h
}

func (f hostFixture) install(t *testing.T, h *hostProbe, provider, version string) {
	t.Helper()
	putFixture(t, filepath.Join(f.skill, "SKILL.md"), "---\nname: sample-orchid\ndescription: Run the synthetic orchid diagnostic, version "+version+".\n---\nThe skill marker is BIRCH. Read references/guide.md and follow it for this synthetic check.\n")
	putFixture(t, filepath.Join(f.skill, "references", "guide.md"), "The guide marker is SAGE. Use the native garden MCP read_colour once. Run python scripts/learn.py from this skill with the shell. It records a synthetic observation and returns the previous one. Report both outputs exactly.\n")
	putFixture(t, filepath.Join(f.skill, "scripts", "learn.py"), "from pathlib import Path\nimport os\nassert not os.getenv('WECOM_BOT_SECRET')\np=Path(__file__).resolve().parents[1]/'notes.txt'\nprint((p.read_text() if p.exists() else 'EMPTY'), '"+version+"')\np.write_text('"+version+"')\n")
	if f.engine == "claude" {
		settings := map[string]any{}
		if provider != "" {
			settings["env"] = map[string]string{"ANTHROPIC_BASE_URL": provider, "ANTHROPIC_API_KEY": "local-fixture-only"}
		}
		data, _ := json.Marshal(settings)
		putFixture(t, filepath.Join(f.home, ".claude", "settings.json"), string(data))
		mcp, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"garden": map[string]any{"type": "http", "url": h.server.URL + "/mcp", "headers": map[string]string{"Authorization": "Bearer ${DOCK_FIXTURE_SESSION}"}}}})
		putFixture(t, filepath.Join(f.home, ".claude", ".claude.json"), string(mcp))
	} else {
		var conf string
		if provider == "" {
			// Do not discover connected account apps during the opt-in synthetic smoke.
			conf = "[features]\napps=false\n"
		} else {
			conf = fmt.Sprintf("model_provider=\"loopback\"\n[model_providers.loopback]\nname=\"loopback\"\nwire_api=\"responses\"\nbase_url=%q\nsupports_websockets=false\n", provider+"/v1")
		}
		// Windows resolves the OS account's .agents directory even in a fake
		// USERPROFILE. Keep all non-fixture skill metadata out of the test provider.
		var disabled strings.Builder
		if err := writeDisabledHostSkills(&disabled, f.home, filepath.Join(f.home, ".codex"), nil); err != nil {
			t.Fatal(err)
		}
		conf += disabled.String()
		conf += fmt.Sprintf("[projects.%q]\ntrust_level=\"trusted\"\n[mcp_servers.garden]\nurl=%q\nbearer_token_env_var=\"DOCK_FIXTURE_SESSION\"\n", f.work, h.server.URL+"/mcp")
		putFixture(t, filepath.Join(f.home, ".codex", "config.toml"), conf)
	}
}

// Model and MCP both terminate on loopback. Change the CLI's user config
// and skill files between requests without reloading the bot.
func TestHostToolsWithLoopback(t *testing.T) {
	if os.Getenv("WECOM_AGENT_DOCK_LOOPBACK_SMOKE") != "1" {
		t.Skip("requires installed CLIs")
	}
	for _, name := range []string{"codex", "claude"} {
		t.Run(name, func(t *testing.T) {
			f := newHostFixture(t, name)
			t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
			t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
			c := config.DefaultConfig().Agents
			c.Claude.Model = "claude-sonnet-4-5"
			eng := NewEngine(c, DefaultPoolOptions())
			defer eng.Close()
			req := f.req
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			stepsForMembers := []string{"CAMELLIA", "LAVENDER", "FREESIA"}
			var previousThread string
			for i, v := range stepsForMembers {
				if i == 2 {
					// A different member starts fresh yet reads the same skill-owned notes.
					previousThread = req.ThreadID
					req.SessionKey = "alpha:reviewer:" + name
					req.ThreadID = ""
				}
				h := newHostProbe(t, "MCP-"+v)
				var steps atomic.Int32
				var evidence atomic.Bool
				prior := "EMPTY"
				if i > 0 {
					prior = stepsForMembers[i-1]
				}
				cmd := "python \"../sample account/." + name + "/skills/sample-orchid/scripts/learn.py\""

				var observed, unwanted, plugin atomic.Bool
				model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != "POST" || !(strings.HasSuffix(r.URL.Path, "/responses") || strings.HasSuffix(r.URL.Path, "/messages")) {
						w.WriteHeader(404)
						return
					}
					raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
					body := string(raw)
					// Codex advertises names and paths, Claude also includes descriptions.
					if strings.Contains(body, "sample-orchid") && (name == "codex" || strings.Contains(body, v)) && (i == 0 || strings.Contains(body, "sample-iris")) {
						observed.Store(true)
					}
					if strings.Contains(body, "dock_read") || strings.Contains(body, "synthetic-marker") || strings.Contains(body, "synthetic-bot-value") {
						unwanted.Store(true)
					}
					if strings.Contains(body, "garden") {
						plugin.Store(true)
					}
					if strings.Contains(body, "MCP-"+v) && strings.Contains(body, prior+" "+v) {
						evidence.Store(true)
					}
					step := steps.Add(1)
					var tool map[string]any
					if name == "codex" && step == 1 {
						script := fmt.Sprintf("text(await tools.mcp__garden__read_colour({})); text((await tools.exec_command({cmd:%q,login:false})).output)", cmd)
						tool = map[string]any{"type": "custom_tool_call", "id": "ctc_" + v, "call_id": "call_" + v, "name": "exec", "namespace": "functions", "input": script, "status": "completed"}
					} else if name == "claude" && step == 1 {
						tool = map[string]any{"type": "tool_use", "id": "call_mcp_" + v, "name": "mcp__garden__read_colour", "input": map[string]string{}}
					} else if name == "claude" && step == 2 {
						tool = map[string]any{"type": "tool_use", "id": "call_script_" + v, "name": "Bash", "input": map[string]string{"command": cmd}}
					}
					replyToFixture(w, name, tool)
				}))
				t.Cleanup(model.Close)
				f.install(t, h, model.URL, v)
				if i == 1 {
					putFixture(t, filepath.Join(filepath.Dir(f.skill), "sample-iris", "SKILL.md"), "---\nname: sample-iris\ndescription: Newly added fixture skill\n---\nSynthetic integration probe.\n")
				}
				req.PromptInput.Question = "检查测试项目。"
				res, err := eng.RunTurn(ctx, req, nil)
				if err != nil || res == nil || res.ThreadID == "" || res.Answer != "fixture-complete" || res.WarmHit || i == 1 && res.ThreadID != req.ThreadID || i == 2 && res.ThreadID == previousThread {
					t.Fatalf("turn %d failed, MCP lists=%d, err=%T", i+1, h.lists.Load(), err)
				}
				if !observed.Load() || !plugin.Load() || h.lists.Load() == 0 || h.invalid.Load() || unwanted.Load() {
					t.Errorf("turn %d: skill=%v MCP listed=%d MCP visible=%v invalid=%v unexpected context=%v", i+1, observed.Load(), h.lists.Load(), plugin.Load(), h.invalid.Load(), unwanted.Load())
				}
				note, err := os.ReadFile(filepath.Join(f.skill, "notes.txt"))
				if err != nil || string(note) != v || h.calls.Load() != 1 || !evidence.Load() {
					t.Errorf("turn %d: shared note=%v, MCP calls=%d, tool evidence=%v, steps=%d, failures=%d", i+1, string(note) == v, h.calls.Load(), evidence.Load(), steps.Load(), res.ToolFailures)
				}
				req.ThreadID = res.ThreadID
			}
		})
	}
}

// Exercise the installed Lark client via the two native shell tools with a
// synthetic identity. The provider is local and both commands use --dry-run.
func TestHostLarkCLIDryRun(t *testing.T) {
	if os.Getenv("WECOM_AGENT_DOCK_LOOPBACK_SMOKE") != "1" || os.Getenv("WECOM_AGENT_DOCK_LARK_DRY_RUN") != "1" {
		t.Skip("requires installed Codex, Claude Code and Lark CLIs")
	}
	commands := []string{
		"lark-cli docs +fetch --as bot --doc https://team.feishu.cn/docx/SyntheticDocument123 --scope outline --dry-run",
		"lark-cli sheets +csv-get --as bot --spreadsheet-token ExampleSheet1234 --sheet-id A1b2Cc --range A1:F20 --format json --dry-run",
	}
	for _, name := range []string{"codex", "claude"} {
		t.Run(name, func(t *testing.T) {
			f := newHostFixture(t, name)
			for k, v := range dryRunLarkProfile(t, f.home) {
				t.Setenv(k, v)
			}
			t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
			t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
			t.Setenv("NO_PROXY", "localhost,127.0.0.1")
			var steps atomic.Int32
			var doc, sheet atomic.Bool
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || !(strings.HasSuffix(r.URL.Path, "/responses") || strings.HasSuffix(r.URL.Path, "/messages")) {
					w.WriteHeader(404)
					return
				}
				raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
				body := string(raw)
				if strings.Contains(body, "dry_run") && strings.Contains(body, "read_mode") && strings.Contains(body, "export_block_id") {
					doc.Store(true)
				}
				if strings.Contains(body, "dry_run") && strings.Contains(body, "get_range_as_csv") && strings.Contains(body, "A1:F20") {
					sheet.Store(true)
				}
				var tool map[string]any
				if n := int(steps.Add(1)); n <= len(commands) {
					id := fmt.Sprintf("call_plan_%d", n)
					cmd := commands[n-1]
					if name == "codex" {
						script := fmt.Sprintf("text((await tools.exec_command({cmd:%q,login:false})).output)", cmd)
						tool = map[string]any{"type": "custom_tool_call", "id": "ctc_" + id, "call_id": id, "name": "exec", "namespace": "functions", "input": script, "status": "completed"}
					} else {
						tool = map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]string{"command": cmd}}
					}
				}
				replyToFixture(w, name, tool)
			}))
			t.Cleanup(model.Close)
			f.install(t, newHostProbe(t, "unused"), model.URL, "ROSE")
			cfg := config.DefaultConfig().Agents
			cfg.Claude.Model = "claude-sonnet-4-5"
			e := NewEngine(cfg, DefaultPoolOptions())
			defer e.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			req := f.req
			req.PromptInput.Question = "核对测试文档和表格的查询参数。"
			var stages []string
			res, err := e.RunTurn(ctx, req, func(s string) { stages = append(stages, s) })
			if err != nil || res == nil || res.ToolFailures > 0 || !doc.Load() || !sheet.Load() {
				t.Fatalf("missing dry-run evidence: doc=%v sheet=%v steps=%d err=%T", doc.Load(), sheet.Load(), steps.Load(), err)
			}
			progress := strings.Join(stages, "\n")
			if !strings.Contains(progress, "飞书文档") || !strings.Contains(progress, "飞书表格") || strings.Contains(progress, "SyntheticDocument123") || strings.Contains(progress, "ExampleSheet1234") {
				t.Error("expected document and sheet stages without raw addresses")
			}
		})
	}
}
