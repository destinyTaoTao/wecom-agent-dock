package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

func TestSettingsShowAndChange(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	path := filepath.Join(home, "config.yaml")
	raw := []byte("# preserve this\nbots:\n  - name: main\n    bot_id: fake-demo-id\n    bot_secret: fake-demo-secret\nadmins: [fake-admin]\ndefault_role: dev # role\n")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	call := func(input string, fail bool, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		code := cmdSettings(args, strings.NewReader(input), &out)
		for _, private := range []string{"fake-demo-id", "fake-demo-secret", "fake-admin"} {
			if strings.Contains(out.String(), private) {
				t.Fatal("sensitive value in console")
			}
		}
		if fail != (code != 0) {
			t.Fatalf("code %d, %s", code, out.String())
		}
		return out.String()
	}
	info := call("", false, "config", "show", "-config", path)
	for _, key := range []string{"codex", "dev", "restricted", "admin_only", "分支同步", "并发与超时", "数据目录", "健康检查", "project_root"} {
		if !strings.Contains(info, key) {
			t.Errorf("missing %s", key)
		}
	}
	for _, setting := range [][]string{
		{"default_role", "oops"}, {"default_agent", "typo"}, {"default_agent", ""}, {"bots.0.bot_secret", "overwrite"},
		{"sync.ttl_minutes", "-1"}, {"sync.ttl_minutes", "9223372036854775807"}, {"project_root", home},
		{"concurrency.queue_timeout_seconds", "0"}, {"concurrency.turn_timeout_seconds", "-1"},
		{"concurrency.turn_timeout_seconds", "9223372036854775807"},
		{"project_root", config.DefaultConfig().DataDir}, {"dm_policy", "typo"}, {"dm_policy", "allowlist"}, {"group_mode", "full"},
	} {
		call("y\n", true, "config", "set", "-config", path, setting[0], setting[1])
	}
	call("2\nqa\n5\n0\nq\n", true, "configure", "-config", path)
	call("n\n", true, "config", "set", "-config", path, "default_role", "qa")
	if got, _ := os.ReadFile(path); !bytes.Equal(raw, got) {
		t.Fatal("invalid or canceled edits changed the file")
	}
	root := filepath.Join(home, "demo projects")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	out := call("2\nqa\n4\n"+root+"\n5\n0\n7\n1200\n8\n150\n\ny\n", false, "configure", "-config", path)
	cfg, err := config.Load(path)
	if err != nil || cfg.DefaultRole != "qa" || cfg.ProjectRoot != root || cfg.Sync.TTLMinutes != 0 || cfg.GroupMode != "restricted" {
		t.Fatalf("multi-edit failed: %v", err)
	}
	if cfg.Concurrency.TurnTimeoutSeconds != 1200 || cfg.Concurrency.QueueTimeoutSeconds != 150 {
		t.Fatal("timeouts were not saved together")
	}
	for _, expected := range []string{"已保存配置文件", "/role default", "/reload", "/project scan", "仅手动 /sync", "执行 1200 秒", "排队 150 秒"} {
		if !strings.Contains(out, expected) {
			t.Errorf("missing %q", expected)
		}
	}
	call("y\n", false, "config", "set", "-config", path, "sync.ttl_minutes", "15")
	call("y\n", false, "config", "set", "-config", path, "concurrency.turn_timeout_seconds", "1600")
	call("y\n", false, "config", "set", "-config", path, "concurrency.queue_timeout_seconds", "240")
	if cfg, err := config.Load(path); err != nil || cfg.Concurrency.TurnTimeoutSeconds != 1600 || cfg.Concurrency.QueueTimeoutSeconds != 240 {
		t.Fatal("individual timeout changes did not persist")
	}
	saved, _ := os.ReadFile(path)
	if !bytes.Contains(saved, []byte("ttl_minutes: 15")) || !bytes.Contains(saved, []byte("# role")) || !bytes.Contains(saved, []byte("fake-demo-secret")) {
		t.Fatal("unexpected contents after single change")
	}
	if _, err := os.Stat(config.DefaultConfig().DataDir); !os.IsNotExist(err) {
		t.Fatal("settings unexpectedly opened a database")
	}
}

func TestConfigureReviewRetainsDraft(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := []byte("default_role: dev # keep\nsync:\n  ttl_minutes: 5\nbots:\n  - name: main\n    bot_id: sample-id\n    bot_secret: sample-secret\n")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{"2\nqa\n\nyy\n\n", "2\nqa\n\nback\nq\n"} {
		w, _ := newTestWizard(t, input)
		if err := w.settings(path, "configure", nil); err == nil || !bytes.Equal(botRead(t, path), raw) {
			t.Fatal("canceled draft was saved")
		}
	}
	w, out := newTestWizard(t, wizardLines("2", "qa", "", "yy", "back", "5", "18", "", "y"))
	if err := w.settings(path, "configure", nil); err != nil {
		t.Fatal(err)
	}
	c, err := config.LoadPolicy(path)
	if err != nil || c.DefaultRole != "qa" || c.Sync.TTLMinutes != 18 || !strings.Contains(out.String(), "未识别确认输入") || !bytes.Contains(botRead(t, path), []byte("# keep")) {
		t.Fatal("review lost edits or comment")
	}
}

func TestSettingsExplainMixedLineEndings(t *testing.T) {
	for _, eol := range []string{"\r\n", "\n", "\n# mixed\r\n"} {
		input := []byte("default_role: dev" + eol + "admins: []" + eol)
		_, err := editConfigYAML(input, map[string]any{"default_role": "qa"})
		if strings.Contains(eol, "mixed") {
			if err == nil || !strings.Contains(err.Error(), "CRLF") || !strings.Contains(err.Error(), "LF") {
				t.Fatalf("no actionable line ending hint: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

func TestConfigurePermissionAndAgent(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	path := filepath.Join(home, "config.yaml")
	raw := []byte("bots:\n  - name: main\n    bot_id: fake-id\n    bot_secret: fake-secret\ndefault_agent: opencode\n")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		in     string
		wantOK bool
	}{
		{"3\nnative-full\n\ny\n", false},
		{"3\nnative-full\n1\nclaude\n\ny\n", false},
		{"3\nnative-full\n1\nclaude\n\nnative-full\n", true},
	} {
		w, out := newTestWizard(t, tc.in)
		w.detect = func(_ context.Context, c *config.Config) []agent.CheckStatus {
			if c.GroupMode != "native-full" {
				t.Fatal("checked wrong mode")
			}
			return []agent.CheckStatus{{Name: "claude", Available: true}, {Name: "opencode", Available: true}, {Name: "scoped-only", Available: true}}
		}
		err := w.settings(path, "configure", nil)
		if (err == nil) != tc.wantOK {
			t.Fatalf("unexpected result %v", err)
		}
		if !tc.wantOK {
			if got, _ := os.ReadFile(path); !bytes.Equal(got, raw) {
				t.Fatal("unconfirmed permission change")
			}
			continue
		}
		cfg, err := config.Load(path)
		if err != nil || cfg.DefaultAgent != "claude" || cfg.GroupMode != "native-full" || cfg.DMPolicy != "admin_only" || len(cfg.Access.RawRoles) > 0 {
			t.Fatal("wrong effective permission after edit")
		}
		if !strings.Contains(out.String(), "全部启用的群") || !strings.Contains(out.String(), "不支持原生群") {
			t.Fatal("missing scope or compatibility warning")
		}
	}
}

func TestConfigureIncompatibleAgentKeepsChanges(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	for _, tc := range []struct {
		name, input, mode, agent string
		claudeAvailable          bool
	}{
		{"no compatible CLI", wizardLines("1", "", "3", "restricted", "", "y"), "restricted", "opencode", false},
		{"explicit replacement", wizardLines("1", "", "", "1", "claude", "", "native-full"), "native-full", "claude", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			raw := []byte("bots:\n  - name: main\n    bot_id: fake-id\n    bot_secret: fake-secret\ndefault_agent: opencode\n")
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			w, out := newTestWizard(t, wizardLines("2", "qa", "3", "native-full")+tc.input)
			w.detect = func(_ context.Context, c *config.Config) []agent.CheckStatus {
				return []agent.CheckStatus{{Name: "claude", Available: tc.claudeAvailable}, {Name: "opencode", Available: c.NativeGroupMode() == ""}}
			}
			if err := w.settings(path, "configure", nil); err != nil {
				t.Fatalf("failed to correct settings: %v\n%s", err, out)
			}
			cfg, err := config.Load(path)
			if err != nil || cfg.DefaultRole != "qa" || cfg.DefaultAgent != tc.agent || cfg.GroupMode != tc.mode || cfg.DMPolicy != "admin_only" {
				t.Fatalf("wrong settings after correction: %v\n%s", err, out)
			}
			_, afterChange, _ := strings.Cut(out.String(), "待保存  group_mode = native-full")
			guidance, _, _ := strings.Cut(afterChange, "常用设置")
			if !strings.Contains(guidance, "群权限") || !strings.Contains(out.String(), "已保留") || strings.Contains(out.String(), "[回车选 opencode]") {
				t.Fatalf("missing early guidance, lost draft or offered an incompatible default:\n%s", out)
			}
			if !tc.claudeAvailable && !strings.Contains(guidance, "未发现兼容引擎") {
				t.Fatalf("missing no-compatible-CLI warning:\n%s", out)
			}
		})
	}
}

func TestConfigureBotAgentConflict(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	path := filepath.Join(t.TempDir(), "config.yaml")
	// Explicit overrides must also be identified when they match the default.
	for _, name := range []string{"claude", "opencode"} {
		raw := []byte("default_agent: " + name + "\nbots:\n  - name: main\n    bot_id: fake-id\n    bot_secret: fake-secret\n  - name: second\n    bot_id: private-id\n    bot_secret: private-secret\n    default_agent: opencode\n")
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		w, out := newTestWizard(t, wizardLines("2", "pm", "3", "native", "", "3", "trusted", "", "y"))
		if err := w.settings(path, "configure", nil); err != nil {
			t.Fatalf("failed to recover from bot override conflict: %v\n%s", err, out)
		}
		_, afterChange, _ := strings.Cut(out.String(), "待保存  group_mode = native")
		guidance, _, _ := strings.Cut(afterChange, "常用设置")
		if !strings.Contains(guidance, "机器人 #2") || strings.Contains(guidance, "机器人 #1") || !strings.Contains(guidance, "default_agent") || strings.Contains(out.String(), "private-") {
			t.Fatalf("missing safe bot-specific warning:\n%s", out)
		}
		cfg, err := config.Load(path)
		if err != nil || cfg.DefaultRole != "pm" || cfg.GroupMode != "trusted" || cfg.DefaultAgent != name || cfg.Bots[1].DefaultAgent != "opencode" {
			t.Fatal("bot-specific or pending settings changed unexpectedly")
		}
	}
}

func TestSettingsSetIncompatibleAgentFailsImmediately(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	path, raw := editFixture(t)
	w, out := newTestWizard(t, "native-full\n")
	if err := w.settings(path, "set", []string{"group_mode", "native-full"}); err == nil || strings.Contains(out.String(), "常用设置") || !w.in.Scan() {
		t.Fatal("config set prompted or accepted an unavailable CLI")
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, raw) {
		t.Fatal("invalid settings changed the file")
	}
}

func TestConfigureDMRechecksAgentBeforeSaving(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	path, _ := editFixture(t)
	w, out := newTestWizard(t, wizardLines("2", "qa", "6", "open", "", "1", "claude", "", "open"))
	checks := 0
	w.detect = func(_ context.Context, c *config.Config) []agent.CheckStatus {
		checks++
		if c.DMPolicy != "open" {
			t.Fatal("checked wrong DM policy")
		}
		// Codex becomes unavailable after the first policy check.
		return []agent.CheckStatus{{Name: "codex", Available: checks == 1}, {Name: "claude", Available: true}}
	}
	if err := w.settings(path, "configure", nil); err != nil {
		t.Fatalf("failed to correct unavailable CLI: %v\n%s", err, out)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.DefaultAgent != "claude" || cfg.DMPolicy != "open" || cfg.DefaultRole != "qa" || !strings.Contains(out.String(), "输入 open 确认") {
		t.Fatalf("DM change was lost or unconfirmed: %v\n%s", err, out)
	}
}
