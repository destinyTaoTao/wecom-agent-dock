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
// an in-process MCP service, a pinned Python probe, a private journal and a fake Lark executable.
// No business server, WeCom connection or real document is used.
func TestNativeSkillAndMCP(t *testing.T) {
	if os.Getenv("WECOM_AGENT_DOCK_NATIVE_SMOKE") != "1" {
		t.Skip("set WECOM_AGENT_DOCK_NATIVE_SMOKE=1 to use local model credentials")
	}
	cfg := config.DefaultConfig()
	if os.Getenv("WECOM_AGENT_DOCK_TEST_MODEL_SETTINGS") == "1" {
		cfg.Agents.Claude.UseModelSettings = true
	}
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
	// The isolated home contains only login references, optional provider
	// settings, and a synthetic skill. It does not inherit host MCP servers.
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	for _, suffix := range []string{".claude/.credentials.json", ".claude/settings.json", ".codex/auth.json"} {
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
	if cfg.Agents.Codex.Model == "" {
		cfg.Agents.Codex.Model = "gpt-6.2-sol"
	}
	if cfg.Agents.Codex.Effort == "" {
		cfg.Agents.Codex.Effort = "high"
	}
	cfg.Agents.Codex.CodexHome = filepath.Join(home, ".codex")
	skill := filepath.Join(home, ".agents", "skills", "probe-orchid")
	if err := os.MkdirAll(skill, 0700); err != nil {
		t.Fatal(err)
	}
	installLarkFixture(t, home)
	putFixture(t, filepath.Join(skill, "SKILL.md"), `---
name: probe-orchid
description: Native integration smoke test. Use only for probe-orchid requests.
---
The skill marker is COBALT. Use the fixture MCP read_probe tool exactly once for the second marker. Read marker.txt with dock_read read_text for the third marker.
Read references/workflow.md from this skill for the remaining checks. Never infer a missing marker.
`)
	putFixture(t, filepath.Join(skill, "references", "workflow.md"), `The guide marker is JADE.
Run the read-only operations in adapters/logs/scripts/inspect.py for service sample in environment test1. First list the instances, then read the log marker for the listed instance with the matching query tools. Do not run a shell.
Read the supplied synthetic document using fetch_lark_doc. Its title is the next marker. Use the returned read_lark_sheet source to read A1:B2, which contains a marker.
After obtaining the log marker, use record_skill_note with action query_log_marker, condition "检查日志", observation "日志链路已核对", next_check "确认实例就绪". Verify with read_skill_notes on the same action and report the eighth marker from the older note.
`)
	putFixture(t, filepath.Join(skill, "adapters", "logs", "scripts", "inspect.py"), `import sys
assert sys.argv[2:4]==["test1","sample"]
if sys.argv[1]=="list":
    print('[{"name":"instance-x","ready":true}]')
else:
    assert sys.argv[1]=="read" and sys.argv[4]=="instance-x"
    print("TOPAZ")
`)
	putFixture(t, filepath.Join(skill, journalScript), fixtureStore)
	digest, err := skillCodeHash(skill)
	if err != nil {
		t.Fatal(err)
	}
	pack := putFixture(t, filepath.Join(home, "probe.yaml"), `version: 1
skills:
  probe-orchid:
    code_sha256: `+digest+`
    journal: state/journal.md
    actions:
      log_instances:
        description: List instances of a service. Run before log_marker.
        script: adapters/logs/scripts/inspect.py
        args: ["list", "{env}", "{service}"]
        params:
          env: {type: environment, values: [test1, test2]}
      log_marker:
        description: Read a log marker from one ready instance of this service.
        script: adapters/logs/scripts/inspect.py
        args: ["read", "{env}", "{service}", "{instance}"]
        params:
          env: {type: environment, values: [test1, test2]}
          instance: {type: name, from_result: log_instances.name, where: {ready: "true"}}
`)
	queries := config.DefaultConfig()
	if err := queries.ImportSkillPack(pack); err != nil {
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
			putFixture(t, filepath.Join(work, "marker.txt"), "QUARTZ")
			req := TurnRequest{Agent: name, SessionKey: "test:member:" + name, WorkDir: work, GroupDir: group, TrustedGroup: true,
				TrustedQueries: queries.TrustedQueries, TrustedLarkDocsAs: "bot", TrustedLarkTables: "embedded",
				ReadOnlyMCP: map[string]config.ReadOnlyServer{"fixture": {URL: srv.URL, Scopes: []string{"test1"}, Tools: []string{"read_probe"}}},
				PromptInput: PromptInput{IsGroup: true, TrustedGroup: true, WorkDir: work, GroupDir: group,
					Question: "请用原生技能 probe-orchid 做工作项目连通性排查，遵循它的参考文档走完流程。按顺序给出技能正文、MCP、项目文件、参考指南、日志、文档标题、内嵌表格和历史笔记八个英文标志。按技能要求在隔离的排查笔记里保存并回读一次脱敏经验。只使用这里指定的虚构项目、技能和本机测试工具。文档链接 " + fixtureDocument}}
			q := req.TrustedQueries["log_marker"]
			params, ok := queryParams(q, queryScopes(req.ReadOnlyMCP))
			journal, bound := req.journalBinding(skill, "query_log_marker", q, params)
			if !ok || !bound {
				t.Fatal("failed to bind fixture notebook")
			}
			putFixture(t, journal.path(), "历史笔记标志 GARNET\n")
			ctx, cancel := context.WithTimeout(context.Background(), 210*time.Second)
			defer cancel()
			for turn := 1; turn <= 2; turn++ {
				res, err := eng.RunTurn(ctx, req, nil)
				if err != nil {
					t.Fatalf("turn %d failed (%T), lists=%d calls=%d", turn, err, lists.Load(), calls.Load())
				}
				t.Logf("turn %d lists=%d calls=%d skill=%v mcp=%v project=%v warm=%v", turn, lists.Load(), calls.Load(), strings.Contains(res.Answer, "COBALT"), strings.Contains(res.Answer, "AMBER"), strings.Contains(res.Answer, "QUARTZ"), res.WarmHit)
				for _, marker := range []string{"JADE", "TOPAZ", "INDIGO", "AQUA", "GARNET"} {
					if !strings.Contains(res.Answer, marker) {
						t.Fatalf("turn %d missing fixture marker %s, tool counts %d/%d, failures %d", turn, marker, res.ToolCalls, res.ToolReturns, res.ToolFailures)
					}
				}
				notes, err := journal.read()
				if err != nil || strings.Count(string(notes), "日志链路已核对") != 1 {
					t.Fatal("expected one new private note")
				}
				t.Logf("turn %d verified guide, bound Python lookup, fake doc, sheet and journal, tool counts=%d/%d, failures=%d", turn, res.ToolCalls, res.ToolReturns, res.ToolFailures)
				if !strings.Contains(res.Answer, "COBALT") || !strings.Contains(res.Answer, "AMBER") || !strings.Contains(res.Answer, "QUARTZ") || calls.Load() != 1 || res.ThreadID == "" {
					t.Fatal("expected all markers, a thread and one verified upstream MCP call")
				}
				if turn == 2 && (res.ToolCalls != 0 || res.ToolReturns != 0 || res.ToolFailures != 0) {
					t.Fatal("follow-up unexpectedly repeated tools")
				}
				if turn == 2 && (req.ThreadID != res.ThreadID || (name == "claude" && !res.WarmHit)) {
					t.Fatal("missing session reuse")
				}
				req.ThreadID = res.ThreadID
				req.PromptInput.Question = "请按原顺序重复上轮八个英文标志，不调用工具。"
			}
		})
	}
}
