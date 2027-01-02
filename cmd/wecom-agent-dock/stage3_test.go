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
		w.detect = func(_ context.Context, c *config.Config) []agent.CheckStatus {
			return []agent.CheckStatus{
				{Name: "claude", Available: true},
				{Name: "opencode", Available: c.NativeGroupMode() == ""},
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

		// Re-update mock /status to report matching loaded_files for the verified-online case.
		loadedCfg, err := config.Load(cfgFile)
		if err != nil {
			t.Fatal(err)
		}
		srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"instance":         instanceID(cfgFile, dataDir),
				"bots":             map[string]bool{"main": true},
				"loaded_files":     loadedCfg.LoadedFiles,
				"restart_required": false,
			})
		})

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
		if probeCalls.Load() != 0 {
			t.Fatalf("ANTI-DISPLACEMENT VIOLATION: ProbeSubscription called %d times while instance lock held!", probeCalls.Load())
		}
		if code == 0 {
			t.Fatalf("P2-06 violation: lock-only without /status must not report exit 0 all-passed:\n%s", jsonOut)
		}
		var rep checkReport
		if err := json.Unmarshal([]byte(jsonOut), &rep); err != nil {
			t.Fatal(err)
		}
		if rep.OK || rep.Smoke == nil || !rep.Smoke.InstanceRunning || !rep.Smoke.WeComSkipped {
			t.Fatalf("expected !rep.OK && Smoke.InstanceRunning && Smoke.WeComSkipped, got %+v / %+v", rep.OK, rep.Smoke)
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
		if observability.InspectInstanceLock(filepath.Join(dataDir, "wecom-agent-dock.lock")) {
			t.Fatal("instance lock leaked after stopped smoke probe")
		}
	})
}

func writeFakeClaudeCLI(t *testing.T, dir string) string {
	t.Helper()
	src := filepath.Join(dir, "fakeclaude.go")
	code := `package main
import ("fmt"; "os")
func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println("2.1.105 (Claude Code)")
		return
	}
	fmt.Println("-p --print --output-format --input-format --include-partial-messages --verbose --no-chrome --exclude-dynamic-system-prompt-sections --permission-mode --permission-prompts --dangerously-skip-permissions --append-system-prompt --append-system-prompt-file --add-dir --tools --allowedTools --disallowedTools --mcp-config --strict-mcp-config --restricted --setting-sources --settings --disable-slash-commands --no-session-persistence --resume --model --effort")
}
`
	if err := os.WriteFile(src, []byte(code), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "fake-claude")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput()
	if err != nil {
		t.Fatalf("build fake claude cli: %v\n%s", err, out)
	}
	return bin
}

func TestSmokeConcurrentAndConflictMatrix(t *testing.T) {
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

	t.Run("identity_mismatch_with_unlocked_new_data_dir_never_handshakes", func(t *testing.T) {
		oldDataDir := filepath.Join(t.TempDir(), "old-data")
		newDataDir := filepath.Join(t.TempDir(), "new-data")
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"instance":%q,"bots":{"main":true}}`, instanceID(cfgFile, oldDataDir))
		}))
		defer srv.Close()

		yaml := fmt.Sprintf(`data_dir: %q
default_agent: codex
group_mode: restricted
observability:
  health_addr: %q
bots:
  - name: "main"
    bot_id: "conflict-bot-id"
    bot_secret: "conflict-bot-secret"
agents:
  codex:
    binary: %q
  claude:
    binary: "__missing__"
  opencode:
    binary: "__missing__"
`, filepath.ToSlash(newDataDir), strings.TrimPrefix(srv.URL, "http://"), filepath.ToSlash(fakeCLI))
		if err := os.WriteFile(cfgFile, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}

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
		if probeCalls.Load() != 0 {
			t.Fatalf("P1-04 VIOLATION: ProbeSubscription called %d times on status identity conflict!", probeCalls.Load())
		}
		if code == 0 {
			t.Fatalf("expected non-zero exit code on identity conflict, got 0:\n%s", jsonOut)
		}
		var rep checkReport
		if err := json.Unmarshal([]byte(jsonOut), &rep); err != nil {
			t.Fatal(err)
		}
		if rep.OK || rep.Smoke == nil || !rep.Smoke.WeComSkipped {
			t.Fatalf("expected !rep.OK && Smoke.WeComSkipped on identity conflict, got ok=%v smoke=%+v", rep.OK, rep.Smoke)
		}
	})

	t.Run("two_concurrent_smoke_checks_allow_at_most_one_subscriber_and_no_lock_leak", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "shared-data")
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		yaml := fmt.Sprintf(`data_dir: %q
default_agent: codex
group_mode: restricted
observability:
  health_addr: "off"
bots:
  - name: "main"
    bot_id: "race-bot-id"
    bot_secret: "race-bot-secret"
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
		cfg, err := config.Load(cfgFile)
		if err != nil {
			t.Fatal(err)
		}
		eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{MaxSessions: 0})
		defer eng.Close()
		defaults := map[string]bool{"codex": true}

		entered := make(chan struct{}, 1)
		releaseProbe := make(chan struct{})
		var activeProbes atomic.Int32
		var maxActive atomic.Int32
		var totalProbes atomic.Int32

		wecomProbeFn = func(context.Context, string, string, string) error {
			cur := activeProbes.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			totalProbes.Add(1)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-releaseProbe
			activeProbes.Add(-1)
			return nil
		}
		agentSmokeDraft = func(context.Context, *agent.Engine, agent.Selection, string, string, []string) (*agent.TurnResult, error) {
			return &agent.TurnResult{Answer: "OK"}, nil
		}

		type res struct {
			rep *checkSmokeReport
			ok  bool
		}
		ch1 := make(chan res, 1)
		ch2 := make(chan res, 1)

		go func() {
			var buf strings.Builder
			r, ok := runSmokeChecks(context.Background(), &buf, cfgFile, cfg, eng, defaults)
			ch1 <- res{r, ok}
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(releaseProbe)
			t.Fatal("timed out waiting for first smoke probe to enter handshake")
		}

		go func() {
			var buf strings.Builder
			r, ok := runSmokeChecks(context.Background(), &buf, cfgFile, cfg, eng, defaults)
			ch2 <- res{r, ok}
		}()

		// Loser must fail lock acquisition immediately without waiting for releaseProbe.
		var loser res
		var winnerCh <-chan res
		select {
		case loser = <-ch2:
			winnerCh = ch1
		case loser = <-ch1:
			winnerCh = ch2
		case <-time.After(5 * time.Second):
			close(releaseProbe)
			t.Fatal("second concurrent smoke check blocked instead of skipping immediately on held lock")
		}
		close(releaseProbe)
		winner := <-winnerCh

		if maxActive.Load() != 1 || totalProbes.Load() != 1 {
			t.Fatalf("expected maxActive=1 and totalProbes=1, got maxActive=%d totalProbes=%d", maxActive.Load(), totalProbes.Load())
		}
		if !winner.ok || loser.ok || loser.rep == nil || !loser.rep.WeComSkipped {
			t.Fatalf("expected winner ok=true and loser ok=false/skipped=true, got winner=%+v loser=%+v", winner, loser)
		}
		lockPath := filepath.Join(dataDir, "wecom-agent-dock.lock")
		if observability.InspectInstanceLock(lockPath) {
			t.Fatal("instance lock leaked after concurrent smoke checks exited")
		}
	})

	t.Run("smoke_and_instance_startup_compete_with_at_most_one_owner", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "startup-race-data")
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		yaml := fmt.Sprintf(`data_dir: %q
default_agent: codex
group_mode: restricted
observability:
  health_addr: "off"
bots:
  - name: "main"
    bot_id: "startup-bot-id"
    bot_secret: "startup-bot-secret"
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
		cfg, err := config.Load(cfgFile)
		if err != nil {
			t.Fatal(err)
		}
		eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{MaxSessions: 0})
		defer eng.Close()
		defaults := map[string]bool{"codex": true}

		entered := make(chan struct{})
		releaseProbe := make(chan struct{})
		wecomProbeFn = func(context.Context, string, string, string) error {
			close(entered)
			<-releaseProbe
			return nil
		}
		agentSmokeDraft = func(context.Context, *agent.Engine, agent.Selection, string, string, []string) (*agent.TurnResult, error) {
			return &agent.TurnResult{Answer: "OK"}, nil
		}

		done := make(chan bool, 1)
		go func() {
			var buf strings.Builder
			_, ok := runSmokeChecks(context.Background(), &buf, cfgFile, cfg, eng, defaults)
			done <- ok
		}()
		<-entered

		// While smoke is probing WeCom WS, a concurrent bot startup attempting AcquireInstanceLock MUST be rejected.
		lockPath := filepath.Join(dataDir, "wecom-agent-dock.lock")
		if startupLock, err := observability.AcquireInstanceLock(lockPath); err == nil {
			startupLock.Release()
			close(releaseProbe)
			t.Fatal("startup acquired instance lock while smoke WeCom handshake was in progress!")
		}
		close(releaseProbe)
		if ok := <-done; !ok {
			t.Fatal("expected smoke check winner to succeed")
		}
		// Immediately after smoke finishes, startup must be able to acquire the lock cleanly.
		startupLock, err := observability.AcquireInstanceLock(lockPath)
		if err != nil {
			t.Fatalf("expected lock released after smoke finished, got: %v", err)
		}
		startupLock.Release()
	})

	t.Run("p2_06_stale_credentials_or_restart_required_or_missing_evidence_never_pass", func(t *testing.T) {
		dir := t.TempDir()
		dataDir := filepath.Join(dir, "data")
		credFile := filepath.Join(dir, "creds.yaml")
		cfgFile := filepath.Join(dir, "config.yaml")
		if err := os.WriteFile(credFile, []byte("bot_id: orig-id\nbot_secret: orig-secret\n"), 0600); err != nil {
			t.Fatal(err)
		}

		var statusHandler atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h, _ := statusHandler.Load().(http.HandlerFunc)
			h(w, r)
		}))
		defer srv.Close()

		yaml := fmt.Sprintf(`data_dir: %q
default_agent: codex
group_mode: restricted
observability:
  health_addr: %q
bots:
  - name: "main"
    credentials_file: %q
agents:
  codex:
    binary: %q
  claude:
    binary: "__missing__"
  opencode:
    binary: "__missing__"
`, filepath.ToSlash(dataDir), strings.TrimPrefix(srv.URL, "http://"), filepath.ToSlash(credFile), filepath.ToSlash(fakeCLI))
		if err := os.WriteFile(cfgFile, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}
		initialCfg, err := config.Load(cfgFile)
		if err != nil {
			t.Fatal(err)
		}

		var probeCalls atomic.Int32
		var draftCalls atomic.Int32
		wecomProbeFn = func(context.Context, string, string, string) error {
			probeCalls.Add(1)
			return nil
		}
		agentSmokeDraft = func(context.Context, *agent.Engine, agent.Selection, string, string, []string) (*agent.TurnResult, error) {
			draftCalls.Add(1)
			return &agent.TurnResult{Answer: "OK"}, nil
		}

		// Offline check & check -json must never call WeCom WS or DraftTurn.
		probeCalls.Store(0)
		draftCalls.Store(0)
		for _, args := range [][]string{{"-config", cfgFile}, {"-json", "-config", cfgFile}} {
			if _, _, c := captureOutput(t, func() int { return cmdCheck(args) }); c != 0 {
				t.Fatalf("offline check %v failed", args)
			}
		}
		if probeCalls.Load() != 0 || draftCalls.Load() != 0 {
			t.Fatalf("offline check invoked probe=%d draft=%d", probeCalls.Load(), draftCalls.Load())
		}

		// 1. restart_required=true while old connection online -> must fail (exit 1), 0 handshakes.
		statusHandler.Store(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"instance":         instanceID(cfgFile, dataDir),
				"bots":             map[string]bool{"main": true},
				"loaded_files":     initialCfg.LoadedFiles,
				"restart_required": true,
			})
		}))
		if out, _, c := captureOutput(t, func() int { return cmdCheck([]string{"-smoke", "-config", cfgFile}) }); c == 0 || probeCalls.Load() != 0 {
			t.Fatalf("restart_required=true must not pass (code=%d probes=%d):\n%s", c, probeCalls.Load(), out)
		}

		// 2. Missing loaded_files evidence -> must fail (exit 1), 0 handshakes.
		statusHandler.Store(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"instance": instanceID(cfgFile, dataDir),
				"bots":     map[string]bool{"main": true},
			})
		}))
		if out, _, c := captureOutput(t, func() int { return cmdCheck([]string{"-smoke", "-config", cfgFile}) }); c == 0 || probeCalls.Load() != 0 {
			t.Fatalf("missing loaded_files must not pass (code=%d probes=%d):\n%s", c, probeCalls.Load(), out)
		}

		// 3. Credentials file changed on disk while old connection online -> must fail (exit 1), 0 handshakes, no secret leak.
		if err := os.WriteFile(credFile, []byte("bot_id: orig-id\nbot_secret: brand-new-unverified-secret-xyz\n"), 0600); err != nil {
			t.Fatal(err)
		}
		statusHandler.Store(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"instance":         instanceID(cfgFile, dataDir),
				"bots":             map[string]bool{"main": true},
				"loaded_files":     initialCfg.LoadedFiles,
				"restart_required": false,
			})
		}))
		jsonOut, _, c := captureOutput(t, func() int { return cmdCheck([]string{"-smoke", "-json", "-config", cfgFile}) })
		if c == 0 || probeCalls.Load() != 0 {
			t.Fatalf("changed credentials_file must not pass (code=%d probes=%d):\n%s", c, probeCalls.Load(), jsonOut)
		}
		if strings.Contains(jsonOut, "brand-new-unverified-secret-xyz") || strings.Contains(jsonOut, "orig-id") {
			t.Fatalf("check -smoke -json leaked credential:\n%s", jsonOut)
		}
		// File stamps cannot prove which inline environment values the running process loaded.
		envYAML := strings.Replace(yaml, fmt.Sprintf("credentials_file: %q", filepath.ToSlash(credFile)), "bot_id: demo-id\n    bot_secret: '${DOCK_TEST_SECRET}'", 1)
		if err := os.WriteFile(cfgFile, []byte(envYAML), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DOCK_TEST_SECRET", "before-value")
		withEnv, err := config.Load(cfgFile)
		if err != nil {
			t.Fatal(err)
		}
		statusHandler.Store(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"instance": instanceID(cfgFile, dataDir), "bots": map[string]bool{"main": true}, "loaded_files": withEnv.LoadedFiles,
			})
		}))
		t.Setenv("DOCK_TEST_SECRET", "after-value")
		out, _, c := captureOutput(t, func() int { return cmdCheck([]string{"-smoke", "-json", "-config", cfgFile}) })
		var report checkReport
		if json.Unmarshal([]byte(out), &report) != nil || c == 0 || probeCalls.Load() != 0 || report.Smoke == nil || report.Smoke.ConfigSynced || !report.Smoke.WeComSkipped || len(report.Smoke.Bots) != 1 || report.Smoke.Bots[0].OK || !report.Smoke.Bots[0].Online || !strings.Contains(report.Smoke.Bots[0].Summary, "环境变量") || strings.Contains(out, "after-value") {
			t.Fatal("environment-based credentials must remain unverified without reconnecting or leaking values")
		}
	})
}

func TestDoctorSmokeEffectiveBotAgents(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), []byte(`{"token":"local"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"local"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	fakeCodex := writeFakeAgentCLI(t, home)
	fakeClaude := writeFakeClaudeCLI(t, home)

	origProbe := wecomProbeFn
	origDraft := agentSmokeDraft
	t.Cleanup(func() {
		wecomProbeFn = origProbe
		agentSmokeDraft = origDraft
	})
	wecomProbeFn = func(context.Context, string, string, string) error { return nil }

	t.Run("single_bot_override_calls_claude_not_unused_global_codex", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "data")
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		// Even when unused global codex binary is missing, sole bot uses claude -> must only call claude and pass!
		yaml := fmt.Sprintf(`data_dir: %q
default_agent: codex
group_mode: restricted
observability:
  health_addr: "off"
bots:
  - name: "main"
    bot_id: "b1-id"
    bot_secret: "b1-secret"
    default_agent: claude
agents:
  codex:
    binary: "__missing_unused_codex__"
  claude:
    binary: %q
  opencode:
    binary: "__missing__"
`, filepath.ToSlash(dataDir), filepath.ToSlash(fakeClaude))
		if err := os.WriteFile(cfgFile, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}

		var called []string
		agentSmokeDraft = func(_ context.Context, _ *agent.Engine, sel agent.Selection, _, _ string, _ []string) (*agent.TurnResult, error) {
			called = append(called, sel.Agent)
			return &agent.TurnResult{Answer: "OK"}, nil
		}

		stdout, _, code := captureOutput(t, func() int {
			return cmdCheck([]string{"-smoke", "-config", cfgFile})
		})
		if code != 0 {
			t.Fatalf("expected exit 0 when sole bot uses claude, got %d:\n%s", code, stdout)
		}
		if strings.Join(called, ",") != "claude" {
			t.Fatalf("P2-05 VIOLATION: expected only [claude] smoke inference, got %v\nout:\n%s", called, stdout)
		}
	})

	t.Run("two_bots_same_agent_deduplicated_and_multi_agent_partial_failure_fails", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "data")
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		yaml := fmt.Sprintf(`data_dir: %q
default_agent: claude
group_mode: restricted
observability:
  health_addr: "off"
bots:
  - name: "b1"
    bot_id: "b1-id"
    bot_secret: "b1-secret"
    default_agent: claude
  - name: "b2"
    bot_id: "b2-id"
    bot_secret: "b2-secret"
  - name: "b3"
    bot_id: "b3-id"
    bot_secret: "b3-secret"
    default_agent: codex
agents:
  codex:
    binary: %q
  claude:
    binary: %q
  opencode:
    binary: "__missing__"
`, filepath.ToSlash(dataDir), filepath.ToSlash(fakeCodex), filepath.ToSlash(fakeClaude))
		if err := os.WriteFile(cfgFile, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}

		var called []string
		agentSmokeDraft = func(_ context.Context, _ *agent.Engine, sel agent.Selection, _, _ string, _ []string) (*agent.TurnResult, error) {
			called = append(called, sel.Agent)
			if sel.Agent == "codex" {
				return nil, errors.New("codex auth expired")
			}
			return &agent.TurnResult{Answer: "OK"}, nil
		}

		stdout, _, code := captureOutput(t, func() int {
			return cmdCheck([]string{"-smoke", "-config", cfgFile})
		})
		if strings.Join(called, ",") != "claude,codex" {
			t.Fatalf("expected deduplicated [claude,codex] calls (2 total for 3 bots), got %v\nout:\n%s", called, stdout)
		}
		if code == 0 {
			t.Fatalf("expected non-zero exit when one bot's effective agent fails:\n%s", stdout)
		}
		if !strings.Contains(stdout, "#1") || !strings.Contains(stdout, "#2") || !strings.Contains(stdout, "#3") {
			t.Fatalf("expected bot index references #1, #2, #3 in smoke output:\n%s", stdout)
		}
		raw, _, code := captureOutput(t, func() int { return cmdCheck([]string{"-smoke", "-json", "-config", cfgFile}) })
		var report checkReport
		if json.Unmarshal([]byte(raw), &report) != nil || code == 0 || report.Smoke == nil || report.Smoke.DefaultAgent == nil || report.Smoke.DefaultAgent.Agent != "claude" || !report.Smoke.DefaultAgent.OK || len(report.Smoke.Agents) != 2 || report.Smoke.Agents[1].OK {
			t.Fatalf("default agent must remain Claude when Codex fails: %s", raw)
		}
	})
}
