package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/observability"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

func TestSectionConflictAutoExpandsFullMenu(t *testing.T) {
	t.Run("access_section_mode_conflict_expands_full_menu", func(t *testing.T) {
		home := t.TempDir()
		testcli.Isolate(t, home)
		path := filepath.Join(home, "config.yaml")
		raw := []byte("bots:\n  - name: main\n    bot_id: fake-id\n    bot_secret: fake-secret\ndefault_agent: opencode\ngroup_mode: restricted\n")
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}

		// Enter from manage -> 7 (section="access"):
		// 1 -> group_mode -> native-full (conflicts with opencode -> auto-expands to full menu!)
		// Then global item 1 -> default_agent -> claude -> Enter -> native-full confirm.
		w, out := newTestWizard(t, wizardLines("1", "native-full", "1", "claude", "", "native-full"))
		w.section = "access"
		w.detect = func(_ context.Context, _ *config.Config) []agent.CheckStatus {
			return []agent.CheckStatus{
				{Name: "claude", Available: true},
				{Name: "opencode", Available: true},
			}
		}
		if err := w.settings(path, "configure", nil); err != nil {
			t.Fatalf("expected conflict recovery via auto-expanded full menu, got err=%v\nout:\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "已展开完整设置菜单，请按提示序号同时调整关联项。") {
			t.Fatalf("missing full menu auto-expand notice:\n%s", out.String())
		}
		if w.section != "" {
			t.Fatalf("expected section reset to empty, got %q", w.section)
		}
		cfg, err := config.Load(path)
		if err != nil || cfg.GroupMode != "native-full" || cfg.DefaultAgent != "claude" {
			t.Fatalf("unexpected saved config: err=%v mode=%s agent=%s", err, cfg.GroupMode, cfg.DefaultAgent)
		}
	})

	t.Run("agent_section_profile_conflict_on_enter_expands_full_menu", func(t *testing.T) {
		home := t.TempDir()
		testcli.Isolate(t, home)
		path := filepath.Join(home, "config.yaml")
		raw := []byte("default_agent: claude\nbots:\n  - name: main\n    bot_id: sample-id\n    bot_secret: sample-secret\n")
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}

		// Enter from manage -> 6 (section="agent"):
		// Local 2 -> model & effort -> claude -> vendor/custom -> high
		// Enter ("") -> checkProfile fails ("可在 configure 选 9 调整。") -> auto-expands full menu!
		// Global 9 -> claude -> keep model -> default effort -> Enter -> y.
		w, out := newTestWizard(t, wizardLines("2", "claude", "vendor/custom", "high", "", "9", "claude", "", "default", "", "y"))
		w.section = "agent"
		w.detect = withoutEffort
		if err := w.settings(path, "configure", nil); err != nil {
			t.Fatalf("expected profile conflict recovery via global 9, got err=%v\nout:\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "已展开完整设置菜单，请按提示序号同时调整关联项。") {
			t.Fatalf("missing auto-expand notice:\n%s", out.String())
		}
		cfg, err := config.Load(path)
		if err != nil || cfg.Agents.Claude.Model != "vendor/custom" || cfg.Agents.Claude.Effort != "" {
			t.Fatalf("unexpected saved profile: err=%v model=%q effort=%q", err, cfg.Agents.Claude.Model, cfg.Agents.Claude.Effort)
		}
	})
}

func TestManageStoppedAndLockedStates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	raw := "data_dir: " + filepath.ToSlash(dir) + "\nadmins: [owner]\nobservability: {health_addr: 127.0.0.1:1}\nbots: [{name: main}]\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadPolicy(path)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Port unreachable + lock not held -> clear stopped status (never "未确认运行状态").
	snap := probeStatus(context.Background(), path, cfg)
	if snap.running || !strings.Contains(snap.summary, "已停止（选 1 启动）") {
		t.Fatalf("expected stopped summary when port closed and unlocked, got running=%v summary=%q", snap.running, snap.summary)
	}

	// 2. Port off + lock not held -> also clear stopped status.
	cfg.Observability.HealthAddr = ""
	snapOff := probeStatus(context.Background(), path, cfg)
	if snapOff.running || !strings.Contains(snapOff.summary, "已停止（选 1 启动）") {
		t.Fatalf("expected stopped summary when health_addr=off and unlocked, got running=%v summary=%q", snapOff.running, snapOff.summary)
	}

	// 3. Acquire instance lock while health_addr=off -> running=true, duplicate start prevented!
	lock, err := observability.AcquireInstanceLock(filepath.Join(dir, "wecom-agent-dock.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	snapLockedOff := probeStatus(context.Background(), path, cfg)
	if !snapLockedOff.running || !strings.Contains(snapLockedOff.summary, "运行中") {
		t.Fatalf("expected running=true when instance lock is held with health_addr=off, got %+v", snapLockedOff)
	}

	// Update config on disk to health_addr: off and verify w.power("1") blocks duplicate launch.
	rawOff := "data_dir: " + filepath.ToSlash(dir) + "\nadmins: [owner]\nobservability: {health_addr: off}\nbots: [{name: main}]\n"
	if err := os.WriteFile(path, []byte(rawOff), 0600); err != nil {
		t.Fatal(err)
	}
	called := false
	w, out := newTestWizard(t, "")
	if err := w.power(path, "1", loginEnabled, func(action, state string) error {
		called = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if called || !strings.Contains(out.String(), "当前实例已经运行") {
		t.Fatalf("expected duplicate start blocked by instance lock, called=%v out=%q", called, out.String())
	}
}

func TestInstanceLoggingGlobalRedaction(t *testing.T) {
	defer slog.SetDefault(slog.Default())
	dir := t.TempDir()
	cfg := &config.Config{DataDir: dir}
	closeInstance, err := setupInstanceLogging(cfg)
	if err != nil {
		t.Fatal(err)
	}
	secretToken := "sk-live-supersecret1234567890abcdef"
	bearerVal := "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.secretpayload"
	slog.Error("unexpected upstream panic",
		"api_key", secretToken,
		"auth", bearerVal,
		"bot_secret", "bot_secret=my-top-secret-value",
	)
	closeInstance()

	logRaw, err := os.ReadFile(filepath.Join(dir, "bot.log"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(logRaw)
	for _, secret := range []string{secretToken, "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9", "my-top-secret-value"} {
		if strings.Contains(content, secret) {
			t.Fatalf("raw secret %q leaked to bot.log:\n%s", secret, content)
		}
	}
	if !strings.Contains(content, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in bot.log:\n%s", content)
	}
	// Verify lock was cleanly released on closeInstance().
	if observability.InspectInstanceLock(filepath.Join(dir, "wecom-agent-dock.lock")) {
		t.Fatal("instance lock still held after closeInstance")
	}
}

func writeFakeAgentCLI(t *testing.T, dir string) string {
	t.Helper()
	src := filepath.Join(dir, "fakecodex.go")
	code := `package main
import ("fmt"; "os")
func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println("codex-cli 0.118.0")
		return
	}
	fmt.Println("--json --sandbox --ask-for-approval --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check --ignore-rules --strict-config --ephemeral --no-subagents --disable --cd --add-dir --image --model --config")
}
`
	if err := os.WriteFile(src, []byte(code), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "fake-codex")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput()
	if err != nil {
		t.Fatalf("build fake codex cli: %v\n%s", err, out)
	}
	return bin
}

func TestDoctorGitCheckAndSanitizedJSON(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), []byte(`{"token":"local"}`), 0600); err != nil {
		t.Fatal(err)
	}

	fakeCLI := writeFakeAgentCLI(t, home)
	dataDir := filepath.Join(home, "private-data-dir")
	cfgFile := filepath.Join(home, "config.yaml")
	t.Setenv("DOCS_MCP_TOKEN", "mcp-secret-token-value-999")

	yaml := fmt.Sprintf(`data_dir: %q
project_root: %q
admins: ["admin-secret-userid"]
allowed_dm_users: ["dm-secret-userid"]
default_agent: codex
group_mode: restricted
dm_policy: allowlist
bots:
  - name: "private-bot-name"
    bot_id: "botid-secret-12345"
    bot_secret: "botsecret-top-67890"
    allow_from: ["admin-secret-userid", "member-secret-userid"]
agents:
  codex:
    binary: %q
    env:
      CUSTOM_PROVIDER_KEY: "provider-env-secret-abc"
  claude:
    binary: "__missing_claude__"
  opencode:
    binary: "__missing_opencode__"
read_only_mcp:
  docs:
    url: "https://example.invalid/mcp"
    tools: ["search"]
    bearer_token_env_var: DOCS_MCP_TOKEN
`, filepath.ToSlash(dataDir), filepath.ToSlash(filepath.Join(home, "missing-proj-root")), filepath.ToSlash(fakeCLI))
	if err := os.WriteFile(cfgFile, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}

	// 1. Missing git binary emits [WARN] without failing offline check.
	origGit := gitBinaryName
	t.Cleanup(func() { gitBinaryName = origGit })
	gitBinaryName = "__missing_git_binary_for_stage3_test__"

	stdout, _, code := captureOutput(t, func() int {
		return cmdCheck([]string{"-config", cfgFile})
	})
	if code != 0 {
		t.Fatalf("expected offline check exit 0 when only git is missing, got %d:\n%s", code, stdout)
	}
	if !strings.Contains(stdout, "未检测到可用的 git") || !strings.Contains(stdout, "check -smoke") || !strings.Contains(stdout, "check -json") {
		t.Fatalf("missing git warning or smoke/json footer hint:\n%s", stdout)
	}

	// 2. -json output is valid JSON and contains ZERO credentials, IDs, paths, or env values.
	jsonStdout, _, jsonCode := captureOutput(t, func() int {
		return cmdCheck([]string{"-json", "-config", cfgFile})
	})
	if jsonCode != 0 {
		t.Fatalf("expected check -json exit 0, got %d:\n%s", jsonCode, jsonStdout)
	}
	var rep checkReport
	if err := json.Unmarshal([]byte(jsonStdout), &rep); err != nil {
		t.Fatalf("invalid JSON output: %v\nraw:\n%s", err, jsonStdout)
	}
	if !rep.OK || rep.Version != version || !rep.SQLite.Available || rep.Git.Available || rep.Config == nil || rep.Config.BotCount != 1 {
		t.Fatalf("unexpected JSON report fields: %+v", rep)
	}
	for _, forbidden := range []string{
		"botid-secret-12345",
		"botsecret-top-67890",
		"admin-secret-userid",
		"dm-secret-userid",
		"member-secret-userid",
		"private-bot-name",
		"provider-env-secret-abc",
		"mcp-secret-token-value-999",
		"private-data-dir",
		"missing-proj-root",
	} {
		if strings.Contains(jsonStdout, forbidden) {
			t.Fatalf("check -json leaked sensitive token %q:\n%s", forbidden, jsonStdout)
		}
	}
}

func TestDoctorSmokeAntiDisplacementAndPrescriptions(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), []byte(`{"token":"local"}`), 0600); err != nil {
		t.Fatal(err)
	}
	fakeCLI := writeFakeAgentCLI(t, home)

	origProbe := wecomProbeFn
	origDraft := agentSmokeDraft
	t.Cleanup(func() {
		wecomProbeFn = origProbe
		agentSmokeDraft = origDraft
	})

	t.Run("running_instance_via_loopback_status_never_probes_wecom_ws", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "data")
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"instance":%q,"bots":{"main":true}}`, instanceID(cfgFile, dataDir))
		}))
		defer srv.Close()

		yaml := fmt.Sprintf(`data_dir: %q
default_agent: codex
group_mode: restricted
observability:
  health_addr: %q
bots:
  - name: "main"
    bot_id: "live-bot-id"
    bot_secret: "live-bot-secret"
agents:
  codex:
    binary: %q
  claude:
    binary: "__missing__"
  opencode:
    binary: "__missing__"
`, filepath.ToSlash(dataDir), strings.TrimPrefix(srv.URL, "http://"), filepath.ToSlash(fakeCLI))
		if err := os.WriteFile(cfgFile, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}

		var probeCalls atomic.Int32
		wecomProbeFn = func(context.Context, string, string, string) error {
			probeCalls.Add(1)
			return nil
		}
		agentSmokeDraft = func(ctx context.Context, _ *agent.Engine, sel agent.Selection, _, _ string, _ []string) (*agent.TurnResult, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("missing 15s deadline on smoke DraftTurn")
			}
			return &agent.TurnResult{Answer: "OK", Model: sel.Model}, nil
		}

		stdout, _, code := captureOutput(t, func() int {
			return cmdCheck([]string{"-smoke", "-config", cfgFile})
		})
		if code != 0 {
			t.Fatalf("expected smoke check exit 0, got %d:\n%s", code, stdout)
		}
		if probeCalls.Load() != 0 {
			t.Fatalf("ANTI-DISPLACEMENT VIOLATION: ProbeSubscription called %d times on running instance!", probeCalls.Load())
		}
		if !strings.Contains(stdout, "防互踢") || !strings.Contains(stdout, "隔离无工具最小推理通过") {
			t.Fatalf("unexpected smoke output:\n%s", stdout)
		}
	})

	t.Run("running_instance_via_lock_with_health_off_never_probes_wecom_ws", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "data")
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		yaml := fmt.Sprintf(`data_dir: %q
default_agent: codex
group_mode: restricted
observability:
  health_addr: "off"
bots:
  - name: "main"
    bot_id: "live-bot-id"
    bot_secret: "live-bot-secret"
agents:
  codex:
    binary: %q
  claude:
    binary: "__missing__"
  opencode:
    binary: "__missing__"
`, filepath.ToSlash(dataDir), filepath.ToSlash(fakeCLI))
		if err := os.WriteFile(cfgFile, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}

		lock, err := observability.AcquireInstanceLock(filepath.Join(dataDir, "wecom-agent-dock.lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Release()

		var probeCalls atomic.Int32
		wecomProbeFn = func(context.Context, string, string, string) error {
			probeCalls.Add(1)
			return nil
		}
		agentSmokeDraft = func(context.Context, *agent.Engine, agent.Selection, string, string, []string) (*agent.TurnResult, error) {
			return &agent.TurnResult{Answer: "OK"}, nil
		}

		jsonOut, _, code := captureOutput(t, func() int {
			return cmdCheck([]string{"-smoke", "-json", "-config", cfgFile})
		})
		if code != 0 {
			t.Fatalf("expected exit 0, got %d:\n%s", code, jsonOut)
		}
		if probeCalls.Load() != 0 {
			t.Fatalf("ANTI-DISPLACEMENT VIOLATION: ProbeSubscription called %d times while instance lock held!", probeCalls.Load())
		}
		var rep checkReport
		if err := json.Unmarshal([]byte(jsonOut), &rep); err != nil {
			t.Fatal(err)
		}
		if rep.Smoke == nil || !rep.Smoke.InstanceRunning || !rep.Smoke.WeComSkipped {
			t.Fatalf("expected Smoke.InstanceRunning && Smoke.WeComSkipped, got %+v", rep.Smoke)
		}
	})

	t.Run("stopped_instance_runs_probe_and_emits_actionable_prescriptions_on_failure", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "data")
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		yaml := fmt.Sprintf(`data_dir: %q
default_agent: codex
group_mode: restricted
observability:
  health_addr: "127.0.0.1:1"
bots:
  - name: "main"
    bot_id: "stopped-bot-id"
    bot_secret: "stopped-bot-secret"
agents:
  codex:
    binary: %q
    model: "vendor/invalid-route"
  claude:
    binary: "__missing__"
  opencode:
    binary: "__missing__"
`, filepath.ToSlash(dataDir), filepath.ToSlash(fakeCLI))
		if err := os.WriteFile(cfgFile, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}

		var probeCalls atomic.Int32
		wecomProbeFn = func(ctx context.Context, _, id, secret string) error {
			probeCalls.Add(1)
			dl, ok := ctx.Deadline()
			if !ok || time.Until(dl) > 6*time.Second {
				t.Fatalf("expected ~5s timeout on ProbeSubscription")
			}
			if id != "stopped-bot-id" || secret != "stopped-bot-secret" {
				t.Fatalf("unexpected credentials passed to probe")
			}
			return errors.New("dial timeout")
		}
		agentSmokeDraft = func(context.Context, *agent.Engine, agent.Selection, string, string, []string) (*agent.TurnResult, error) {
			return nil, errors.New("model not found: vendor/invalid-route")
		}

		stdout, _, code := captureOutput(t, func() int {
			return cmdCheck([]string{"-smoke", "-config", cfgFile})
		})
		if code != 1 {
			t.Fatalf("expected exit 1 on failed smoke probes, got %d:\n%s", code, stdout)
		}
		if probeCalls.Load() != 1 {
			t.Fatalf("expected 1 ProbeSubscription call when stopped, got %d", probeCalls.Load())
		}
		if !strings.Contains(stdout, "4 → 2") || !strings.Contains(stdout, "6 → 2") {
			t.Fatalf("expected actionable manage 4 -> 2 and 6 -> 2 prescriptions, got:\n%s", stdout)
		}
		if strings.Contains(stdout, "stopped-bot-secret") || strings.Contains(stdout, "vendor/invalid-route") {
			t.Fatalf("smoke output leaked raw secret or model diagnostic:\n%s", stdout)
		}
	})
}
