package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

func wizardLines(answers ...string) string {
	return strings.Join(answers, "\n") + "\n"
}

func newTestWizard(t *testing.T, input string) (*setupWizard, *bytes.Buffer) {
	t.Helper()
	var output bytes.Buffer
	w := &setupWizard{in: bufio.NewScanner(strings.NewReader(input)), out: &output, detect: func(_ context.Context, cfg *config.Config) []agent.CheckStatus {
		if cfg.GroupMode != "restricted" && cfg.GroupMode != "trusted" && cfg.NativeGroupMode() == "" {
			t.Fatal("CLI detection requires a known group mode")
		}
		return []agent.CheckStatus{{Name: "codex", Error: "untrusted CLI output"}, {Name: "claude", Available: true}, {Name: "opencode", Available: cfg.NativeGroupMode() == ""}}
	}}
	w.secret = w.line
	return w, &output
}

func TestWizardCancelledDuringSave(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	cfg := config.DefaultConfig()
	cfg.ProjectRoot = t.TempDir()
	cfg.Bots = []config.BotConfig{{Name: "main", BotID: "synthetic-id", BotSecret: "synthetic-secret"}}
	path := filepath.Join(home, "config.yaml")
	w, _ := newTestWizard(t, "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := w.save(ctx, path, cfg); err == nil {
		t.Fatal("saved a cancelled setup")
	}
	for _, p := range []string{path, cfg.DataDir} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("partial installation left behind at %s: %v", p, err)
		}
	}
}

func TestWizardInstallsAndScans(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	root := filepath.Join(home, "sample projects")
	repo := filepath.Join(root, "orders")
	marker := filepath.Join(repo, ".git")
	if err := os.MkdirAll(marker, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(marker, "config"), []byte("[remote \"origin\"]\n url = https://test:private-synthetic-value@example.org/group/orders.git?param=private-param\n"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "config.yaml")
	// Reject an unavailable agent and invalid role, then accept the first usable CLI.
	w, out := newTestWizard(t, wizardLines("restricted", "codex", "", "", "", "unknown", "qa", "",
		"missing-directory", fmt.Sprintf("%q", filepath.ToSlash(root)), "Helpful Bot", "owner", "synthetic-id", "synthetic-secret", "Y"))
	if err := w.run(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateForRun(); err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultAgent != "claude" || cfg.DefaultRole != "qa" || cfg.DMPolicy != "admin_only" || cfg.GroupMode != "restricted" || len(cfg.Access.RawRoles) > 0 || cfg.Agents.Codex.Model != "" || cfg.Agents.Codex.Effort != "" {
		t.Fatal("defaults were not preserved")
	}
	if len(cfg.Admins) != 1 || cfg.Admins[0] != "owner" || len(cfg.Bots) != 1 || cfg.Bots[0].DefaultAgent != "claude" || cfg.Bots[0].BotSecret != "synthetic-secret" || cfg.Bots[0].Name != "Helpful Bot" || cfg.Bots[0].CredentialsFile == "" {
		t.Fatal("bot settings were not preserved")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	index, err := st.GetKV("local-projects-v2")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	const remote = "https://example.org/group/orders.git"
	if !strings.Contains(out.String(), remote) || !strings.Contains(index, remote) || !strings.Contains(index, "orders") {
		t.Fatal("expected sanitized project mapping in local output and index")
	}
	for _, s := range []string{"private-synthetic-value", "private-param", "synthetic-secret", "synthetic-id", "untrusted CLI output"} {
		if strings.Contains(string(raw)+out.String()+index, s) {
			t.Fatal("sensitive data copied into output, configuration or project index")
		}
	}
	if err := w.run(path); err == nil {
		t.Fatal("accepted existing config")
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, raw) {
		t.Fatal("existing config modified")
	}
	var listed bytes.Buffer
	if err := os.MkdirAll(filepath.Join(root, "payments", ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if code := cmdProjects([]string{"-config", path}, &listed); code != 0 || !strings.Contains(listed.String(), "payments") {
		t.Fatalf("local refresh failed: %d", code)
	}
}

func TestWizardSelectsAgentAndProtectsPreviousInstall(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	previous := config.DefaultConfig().DataDir
	if err := os.Mkdir(previous, 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(previous, "bot.db")
	if err := os.WriteFile(sentinel, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "config.yaml")
	w, out := newTestWizard(t, wizardLines("restricted", "2", "", "", "", t.TempDir(), "", "", "synthetic-id", "synthetic-secret", "yes"))
	if err := w.run(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GroupMode != "restricted" || cfg.DefaultAgent != "opencode" || cfg.DefaultRole != "dev" || cfg.DataDir == previous || len(cfg.Admins) > 0 || !strings.Contains(out.String(), "/pair") {
		t.Fatal("wrong default, pairing or workspace")
	}
	if raw, err := os.ReadFile(sentinel); err != nil || string(raw) != "preserve" {
		t.Fatal("existing database touched")
	}
}

func TestWizardDefaultsToNativeFullWithSaveConfirmation(t *testing.T) {
	for _, answer := range []string{"", "n", "y", "native", "native-full"} {
		t.Run("answer="+answer, func(t *testing.T) {
			home := t.TempDir()
			testcli.Isolate(t, home)
			path := filepath.Join(home, "config.yaml")
			// Take the first-run defaults for mode, CLI, model and preferences.
			// Always supply an isolated root, even on hosts with other drives.
			w, out := newTestWizard(t, wizardLines("", "", "", "", "", "", t.TempDir(), "", "", "synthetic-id", "synthetic-secret", answer))
			err := w.run(path)
			if !strings.Contains(out.String(), "回车选 native-full") || !strings.Contains(out.String(), "跳过 CLI 审批") ||
				!strings.Contains(out.String(), "确认以 native-full 保存") ||
				!strings.Contains(out.String(), "群内所有成员") {
				t.Fatal("native-full must explain the risk and require explicit confirmation")
			}
			if answer != "y" && answer != "native-full" {
				if err == nil {
					t.Fatal("enabled native-full without explicit confirmation")
				}
				for _, file := range []string{path, config.DefaultConfig().DataDir} {
					if _, err := os.Lstat(file); !os.IsNotExist(err) {
						t.Fatal("cancelled confirmation left installation files", err)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.GroupMode != "native-full" || cfg.DefaultRole != "dev" || cfg.DefaultAgent != "claude" ||
				cfg.DMPolicy != "admin_only" || cfg.Sync.TTLMinutes != 5 || len(cfg.Access.RawRoles) != 0 ||
				cfg.Concurrency.TurnTimeoutSeconds != 1800 || cfg.Concurrency.QueueTimeoutSeconds != 600 {
				t.Fatal("unexpected first-run defaults")
			}
			if config.DefaultConfig().GroupMode != "restricted" {
				t.Fatal("wizard defaults must not change existing or manually configured installations")
			}
		})
	}
}

func TestWizardShortConfirmationDoesNotExtendToOtherPermissionChanges(t *testing.T) {
	for _, tc := range []struct{ mode, dm, word string }{
		{"native-full", "open", "native-full"},
		{"native", "admin_only", "native"},
		{"restricted", "open", "open"},
	} {
		t.Run(tc.mode+"-"+tc.dm, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.GroupMode, cfg.DMPolicy = tc.mode, tc.dm
			for _, answer := range []string{"y", tc.word} {
				w, out := newTestWizard(t, wizardLines(answer))
				err := w.confirmSave(cfg, nil, true)
				if (err == nil) != (answer == tc.word) || !strings.Contains(out.String(), "输入 "+tc.word+" 确认") {
					t.Fatalf("expected full confirmation for %s/%s", tc.mode, tc.dm)
				}
			}
		})
	}
}

func TestWizardRetryAfterInstallingAgent(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	path := filepath.Join(t.TempDir(), "config.yaml")
	w, out := newTestWizard(t, wizardLines("", "retry", "", "", "", "", "", t.TempDir(), "", "pair", "sample-id", "sample-secret", "y"))
	attempts := 0
	w.detect = func(_ context.Context, cfg *config.Config) []agent.CheckStatus {
		attempts++
		return []agent.CheckStatus{{Name: "codex", Available: attempts > 1, Error: "private-cli-error"}}
	}
	if err := w.run(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.GroupMode != "native-full" || len(cfg.Admins) != 0 || strings.Contains(out.String(), "private-cli-error") {
		t.Fatal("retry changed mode, exposed diagnostics or disabled pairing")
	}
	for _, s := range []string{"codex --version", "claude --version", "opencode --version", "https://", "完整昵称"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("missing guidance: %s", s)
		}
	}
	w, _ = newTestWizard(t, wizardLines("id:pair"))
	if ids, err := w.setupAdmin(nil); err != nil || len(ids) != 1 || ids[0] != "pair" {
		t.Fatal("literal user ID was not accepted")
	}
}

func TestWizardOpenCodeOnlyRetriesInControlledMode(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	path := filepath.Join(home, "config.yaml")
	w, out := newTestWizard(t, wizardLines("", "", "", "", "", "", t.TempDir(), "", "", "synthetic-id", "synthetic-secret", "y"))
	var modes []string
	w.detect = func(_ context.Context, cfg *config.Config) []agent.CheckStatus {
		modes = append(modes, cfg.GroupMode)
		// Simulate a CLI missing the additional native-full approval flag.
		return []agent.CheckStatus{{Name: "opencode", Available: cfg.NativeGroupMode() == ""}}
	}
	if err := w.run(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(modes, ",") != "native-full,restricted" || !strings.Contains(out.String(), "换用受控模式") ||
		cfg.GroupMode != "restricted" || cfg.DefaultAgent != "opencode" || len(cfg.Bots) != 1 || cfg.Bots[0].DefaultAgent != "opencode" {
		t.Fatal("OpenCode-only setup did not retry under the selected controlled mode")
	}
}

func TestWizardEditDMAndSync(t *testing.T) {
	for _, tc := range []struct {
		policy, ttl, answer string
		minutes             int
		cancelled           bool
	}{
		{"open", "0", "y", 0, true},
		{"open", "0", "open", 0, false},
		{"admin_only", "12", "y", 12, false},
	} {
		t.Run(tc.policy+"-"+tc.answer, func(t *testing.T) {
			home := t.TempDir()
			testcli.Isolate(t, home)
			path := filepath.Join(home, "config.yaml")
			w, out := newTestWizard(t, wizardLines("restricted", "claude", "", "", "pm", "edit", tc.policy,
				"0", "1600", "140", "-1", tc.ttl, t.TempDir(), "", "", "synthetic-id", "synthetic-secret", tc.answer))
			err := w.run(path)
			if !strings.Contains(out.String(), "非负整数") {
				t.Fatal("invalid refresh interval should be rejected and retried")
			}
			if tc.cancelled {
				if err == nil || !strings.Contains(out.String(), "输入 open") {
					t.Fatal("open DM policy must require explicit confirmation")
				}
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatal("created config without permission to open private chats")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.DMPolicy != tc.policy || cfg.Sync.TTLMinutes != tc.minutes || cfg.DefaultRole != "pm" || cfg.GroupMode != "restricted" ||
				cfg.Concurrency.TurnTimeoutSeconds != 1600 || cfg.Concurrency.QueueTimeoutSeconds != 140 {
				t.Fatal("edited preferences were not preserved")
			}
			if tc.minutes == 0 && !strings.Contains(out.String(), "仅手动 /sync") {
				t.Fatal("disabled automatic sync missing from summary")
			}
		})
	}
}

func TestWizardRechecksNativeAgentForOpenDM(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	w, out := newTestWizard(t, wizardLines("native-full", "claude", "", "", "", "edit", "open", "5"))
	var policies []string
	w.detect = func(_ context.Context, cfg *config.Config) []agent.CheckStatus {
		policies = append(policies, cfg.DMPolicy)
		return []agent.CheckStatus{{Name: "claude", Available: cfg.DMPolicy == "admin_only"}}
	}
	path := filepath.Join(home, "config.yaml")
	if err := w.run(path); err == nil || !strings.Contains(out.String(), "受控私聊") || strings.Join(policies, ",") != "admin_only,open" {
		t.Fatalf("missing compatibility check before collecting credentials: %v, %v", policies, err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("saved incompatible group and private chat settings")
	}
	retry, _ := newTestWizard(t, wizardLines("native-full", "claude", "vendor/route", "low", "", "edit", "open", "", "", "", "", t.TempDir(), "", "", "sample-id", "sample-secret", "native-full"))
	retry.detect = w.detect
	if err := retry.run(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.DMPolicy != "admin_only" || cfg.GroupMode != "native-full" || cfg.Agents.Claude.Model != "vendor/route" || cfg.Agents.Claude.Effort != "low" {
		t.Fatal("retry should keep the selected agent profile and only correct the incompatible DM choice")
	}
}

func TestWizardNeverWritesBeforeConfirmation(t *testing.T) {
	for _, tc := range []string{"no-agent", "cancel", "eof", "missing-secret", "raced-config"} {
		t.Run(tc, func(t *testing.T) {
			home := t.TempDir()
			testcli.Isolate(t, home)
			path := filepath.Join(home, "config.yaml")
			input := wizardLines("restricted", "", "", "", "", "", t.TempDir(), "", "", "synthetic-id")
			if tc == "missing-secret" {
				input += "\ny\n"
			} else {
				input += "synthetic-secret\n"
			}
			if tc == "cancel" {
				input += "n\n"
			}
			if tc == "raced-config" {
				input += "y\n"
			}
			w, _ := newTestWizard(t, input)
			if tc == "no-agent" {
				w.detect = func(context.Context, *config.Config) []agent.CheckStatus { return nil }
			}
			if tc == "raced-config" {
				w.secret = func() (string, error) {
					if err := os.WriteFile(path, []byte("other-owner"), 0600); err != nil {
						t.Fatal(err)
					}
					return w.line()
				}
			}
			if err := w.run(path); err == nil {
				t.Fatal("unexpected success")
			}
			if _, err := os.Stat(config.DefaultConfig().DataDir); !os.IsNotExist(err) {
				t.Fatal("partial installation left behind")
			}
			if tc == "raced-config" {
				if raw, err := os.ReadFile(path); err != nil || string(raw) != "other-owner" {
					t.Fatal("overwrote another install")
				}
			} else if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("created configuration without approval")
			}
		})
	}
}
