package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

// Opt in independently from the controlled-tool smoke. Requires an operator's
// model login. The CLI loads the skill and MCP from a disposable test profile.
// This exercises actual shell access, so use a dedicated test environment.
func TestHostSkillWithLiveModels(t *testing.T) {
	if os.Getenv("WECOM_AGENT_DOCK_HOST_SMOKE") != "1" {
		t.Skip("set WECOM_AGENT_DOCK_HOST_SMOKE=1 for isolated paid model calls")
	}
	user, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	settings := os.Getenv("WECOM_AGENT_DOCK_TEST_MODEL_SETTINGS") == "1"
	for _, name := range []string{"codex", "claude"} {
		t.Run(name, func(t *testing.T) {
			f := newHostFixture(t, name)
			cfg := config.DefaultConfig().Agents
			h := newHostProbe(t, "AMBER")
			f.install(t, h, "", "CAMELLIA")
			if name == "claude" && settings {
				env, err := readSafeClaudeModelEnv(user, false)
				if err != nil {
					t.Fatal("missing smoke model settings")
				}
				cfg.Claude.Env = env
			} else {
				auth := ".codex/auth.json"
				if name == "claude" {
					auth = ".claude/.credentials.json"
				}
				if err := os.Symlink(filepath.Join(user, auth), filepath.Join(f.home, auth)); err != nil {
					t.Fatal("test model login link unavailable")
				}
			}
			eng := NewEngine(cfg, DefaultPoolOptions())
			defer eng.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
			defer cancel()
			req := f.req
			req.PromptInput.Question = "请用本机 sample-orchid 技能完成一次虚构项目诊断。只读该测试技能的说明和参考文件，按其中要求调用本机 garden 的 read_colour 一次，并只运行该技能自带的 Python 学习脚本一次，允许脚本按自身流程记录虚构的经验。不要访问其他文件、其他工具服务或检查配置。仅返回技能标志、指南标志、工具返回值和脚本输出。"
			res, err := eng.RunTurn(ctx, req, nil)
			if err != nil || res == nil || res.ThreadID == "" {
				t.Fatalf("model smoke incomplete: %T, MCP lists=%d calls=%d", err, h.lists.Load(), h.calls.Load())
			}
			t.Logf("native tool calls=%d returns=%d failures=%d, MCP calls=%d", res.ToolCalls, res.ToolReturns, res.ToolFailures, h.calls.Load())
			for _, marker := range []string{"BIRCH", "SAGE", "AMBER", "EMPTY", "CAMELLIA"} {
				if !strings.Contains(res.Answer, marker) {
					t.Errorf("missing synthetic marker %s", marker)
				}
			}
			note, err := os.ReadFile(filepath.Join(f.skill, "notes.txt"))
			if err != nil || string(note) != "CAMELLIA" || h.calls.Load() != 1 || h.invalid.Load() {
				t.Fatalf("missing native side effect or invalid tool receipt, note=%v MCP=%d", string(note) == "CAMELLIA", h.calls.Load())
			}
		})
	}
}
