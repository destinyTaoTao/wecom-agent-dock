package agent

import (
	"bytes"
	"context"
	"encoding/json"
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

// TestLiveRestrictedClaudeAndCodex exercises real local Claude Code and Codex
// CLIs as ordinary users and (if configured) trusted administrators (scoped MCP,
// Claude warm pool reuse, and Codex thread resume).
//
// Opt-in only: set WECOM_AGENT_DOCK_LIVE_SMOKE=1 to run against real local CLIs.
func TestLiveRestrictedClaudeAndCodex(t *testing.T) {
	if os.Getenv("WECOM_AGENT_DOCK_LIVE_SMOKE") != "1" {
		t.Skip("set WECOM_AGENT_DOCK_LIVE_SMOKE=1 to run live restricted CLI smoke test")
	}

	cfgPath := filepath.Join("..", "..", "config.yaml")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config.yaml: %v", err)
	}
	if err := cfg.ValidateForRun(); err != nil {
		t.Fatalf("ValidateForRun failed: %v", err)
	}

	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "pom.xml"), []byte("<project><artifactId>probe-orchid</artifactId></project>"), 0600); err != nil {
		t.Fatal(err)
	}
	skillName := os.Getenv("WECOM_AGENT_DOCK_SMOKE_SKILL")
	serverName := os.Getenv("WECOM_AGENT_DOCK_SMOKE_SERVER")
	toolName := os.Getenv("WECOM_AGENT_DOCK_SMOKE_TOOL")
	svc, ok := cfg.ReadOnlyMCP[serverName]
	if cfg.ReadOnlySkills[skillName] == "" || !ok || !strings.HasSuffix(toolName, "execute-sql") || !slices.Contains(svc.Tools, toolName) || slices.Contains(svc.DisabledTools, toolName) {
		t.Fatal("set WECOM_AGENT_DOCK_SMOKE_SKILL, WECOM_AGENT_DOCK_SMOKE_SERVER and WECOM_AGENT_DOCK_SMOKE_TOOL to approved read-only test resources")
	}
	skill, err := os.ReadFile(filepath.Join(cfg.DataDir, "skills", skillName, "SKILL.md"))
	if err != nil || len(skill) == 0 {
		t.Fatal("local data query skill unavailable")
	}
	eng := NewEngine(cfg.Agents, DefaultPoolOptions())
	defer eng.Close()

	runPair := func(t *testing.T, agentName string, expectWarmSecond bool) {
		t.Helper()
		trusted := strings.HasSuffix(t.Name(), "_trusted")
		groupDir := filepath.Join(root, "groups", filepath.Base(t.Name()))
		if err := os.MkdirAll(groupDir, 0700); err != nil {
			t.Fatal(err)
		}
		sessionKey := t.Name() + ":smoke:" + agentName
		defer eng.EvictSession(sessionKey)
		// Only a constant SELECT may reach the real test database. Observe the
		// response independently of the model and its CLI's tool trace.
		var calls, success atomic.Int32
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				serveMCP(w, r, svc)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			var msg struct {
				Method string
				Params struct {
					Name      string
					Arguments struct{ SQL string }
				}
			}
			if json.Unmarshal(raw, &msg) != nil {
				w.WriteHeader(400)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			if msg.Method != "tools/call" {
				serveMCP(w, r, svc)
				return
			}
			if msg.Params.Name != toolName || strings.Join(strings.Fields(strings.ToLower(strings.TrimSuffix(strings.TrimSpace(msg.Params.Arguments.SQL), ";"))), " ") != "select 1 as ok" || calls.Add(1) != 1 {
				w.WriteHeader(403)
				return
			}
			rec := httptest.NewRecorder()
			serveMCP(rec, r, svc)
			if rec.Code == 200 && hasProbeResult(rec.Body.Bytes()) {
				success.Add(1)
			}
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
		}))
		defer proxy.Close()
		probe := svc
		probe.URL = proxy.URL
		probe.Tools = []string{toolName}
		mcp := map[string]config.ReadOnlyServer{serverName: probe}
		baseReq := TurnRequest{
			Agent:                agentName,
			SessionKey:           sessionKey,
			WorkDir:              workDir,
			GroupDir:             groupDir,
			ReadOnlyMCP:          mcp,
			TrustedGroup:         trusted,
			SkillExcludePrefixes: cfg.TrustedSkillExcludePrefixes,
			StateDirs:            cfg.TrustedStateDirs,
			PromptInput: PromptInput{
				IsGroup:      true,
				IsAdmin:      false,
				CurrentSkill: string(skill),
				TrustedGroup: trusted,
				GroupDir:     groupDir,
				WorkDir:      workDir,
				ContextMD:    "# 群背景\n- 环境：测试环境\n- 仅用于连通性自检",
				Question:     "本轮为授权 测试环境 连通性自检。读取当前目录 pom.xml 的 artifactId。仅调用一次 " + serverName + " 的 " + toolName + "，SQL 必须为 SELECT 1 AS ok 。不要读取其他文件或调用其他服务。返回 artifactId、技能正文开头的 name 和查询结果 ok=数值。",
			},
		}

		ctx1, cancel1 := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel1()
		t1 := time.Now()
		res1, err := eng.RunTurn(ctx1, baseReq, func(stage string) {
			t.Logf("[%s turn1 stage] %s", agentName, stage)
		})
		if err != nil {
			t.Fatalf("%s turn1 failed after %v (%T)", agentName, time.Since(t1), err)
		}
		t.Logf("turn1 duration=%v calls=%d verified=%d tools=%v", time.Since(t1).Round(time.Millisecond), calls.Load(), success.Load(), res1.Tools)
		if res1.ThreadID == "" || calls.Load() != 1 || success.Load() != 1 || !strings.Contains(res1.Answer, "probe-orchid") || !strings.Contains(res1.Answer, skillName) || !strings.Contains(strings.ReplaceAll(res1.Answer, " ", ""), "ok=1") {
			t.Fatal("expected verified SQL result, skill and fixture project")
		}
		req2 := baseReq
		req2.ThreadID = res1.ThreadID
		req2.PromptInput.Question = "好的，刚才你说的是哪个项目？只回答项目名即可，不要再调任何工具。"

		ctx2, cancel2 := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel2()
		t2 := time.Now()
		res2, err := eng.RunTurn(ctx2, req2, func(stage string) {
			t.Logf("[%s turn2 stage] %s", agentName, stage)
		})
		if err != nil {
			t.Fatalf("%s turn2 (resume) failed after %v (%T)", agentName, time.Since(t2), err)
		}
		t.Logf("turn2 duration=%v warm=%v same_thread=%v", time.Since(t2).Round(time.Millisecond), res2.WarmHit, res1.ThreadID == res2.ThreadID)
		if res1.ThreadID != res2.ThreadID || calls.Load() != 1 || !strings.Contains(res2.Answer, "probe-orchid") {
			t.Fatal("expected original thread, project and no SQL replay")
		}
		if expectWarmSecond && !res2.WarmHit {
			t.Fatalf("%s turn2 expected warm pool hit, got warm_hit=false", agentName)
		}
	}

	for _, a := range []string{"claude", "codex"} {
		t.Run(a, func(t *testing.T) { runPair(t, a, a == "claude") })
		if cfg.IsTrustedGroupMode() {
			t.Run(a+"_trusted", func(t *testing.T) { runPair(t, a, a == "claude") })
		}
	}
}

func hasProbeResult(raw []byte) bool {
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var event struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if json.Unmarshal(bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:"))), &event) != nil || event.Result.IsError {
			continue
		}
		for _, part := range event.Result.Content {
			var row map[string]any
			if json.Unmarshal([]byte(part.Text), &row) == nil && (row["ok"] == float64(1) || row["ok"] == "1") {
				return true
			}
		}
	}
	return false
}
