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

func TestModelSettingsRespectAdapterLimits(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.GroupMode = "restricted"
	w := &setupWizard{}
	if w.modelLabel(cfg, "agents.pi.model") != "CLI 默认" || w.modelLabel(cfg, "agents.codex.model") != "受控会话默认" {
		t.Error("native-only profiles must not advertise a controlled session")
	}
	raw := []byte("group_mode: restricted\n")
	for _, key := range []string{"agents.pi.binary", "agents.pi.env", "agents.zcode.model", "agents.opencode.effort", "agents.unknown.model"} {
		if _, err := settingValue(cfg, key, "high"); err == nil {
			t.Error("config set accepted", key)
		}
		if _, err := editConfigYAML(raw, map[string]any{key: "high"}); err == nil {
			t.Error("YAML editor accepted", key)
		}
	}
	for key, value := range map[string]string{"agents.pi.model": "vendor/small", "agents.pi.effort": "high", "agents.dsh.model": "vendor/model", "agents.workbuddy.effort": "low"} {
		if v, err := settingValue(cfg, key, value); err != nil || v != value {
			t.Error("config set rejected", key)
		}
	}
}

func TestWizardRetriesEachFieldAndKeepsAgentSettings(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	root, path := t.TempDir(), filepath.Join(home, "config.yaml")
	w, out := newTestWizard(t, wizardLines(
		"", "", "--help", "vendor/route.v1:fast", "max", "xhigh",
		"qa", "mistyped", "", root,
		"wecom-cli", "${VARIABLE}", "team", "two users", "one，two", "one",
		"", "sample-bot", "${EMPTY}", "", "sample-key", "y",
	))
	checks := 0
	w.hasWeComCLI = true
	w.detect = func(_ context.Context, c *config.Config) []agent.CheckStatus {
		checks++
		return []agent.CheckStatus{{Name: "codex", Available: true}}
	}
	if err := w.run(path); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(path)
	if err != nil || c.ValidateForRun() != nil {
		t.Fatal("invalid configuration after retry")
	}
	if checks != 2 || c.GroupMode != "native-full" || c.DefaultAgent != "codex" || c.DefaultRole != "qa" ||
		c.ProjectRoot != root || c.Agents.Codex.Model != "vendor/route.v1:fast" || c.Agents.Codex.Effort != "xhigh" ||
		c.Access.WeComCLI != "wecom-cli" || len(c.Admins) != 1 || c.Admins[0] != "one" ||
		len(c.Bots) != 1 || c.Bots[0].Name != "team" || c.Bots[0].BotID != "sample-bot" || c.Bots[0].BotSecret != "sample-key" {
		t.Fatal("setup restarted, changed settings or consumed the wrong field")
	}
	raw, _ := os.ReadFile(path)
	for _, marker := range []string{"sample-key", "sample-bot", "${EMPTY}", "${VARIABLE}"} {
		if strings.Contains(out.String(), marker) || bytes.Contains(raw, []byte(marker)) {
			t.Fatal("unexpected credential or placeholder in output")
		}
	}
	if strings.Count(out.String(), "已收到 Bot ID") != 1 || !strings.Contains(out.String(), "回车选 native-full") {
		t.Fatal("credential feedback or default mode hint missing")
	}
}

func TestWizardAgentSpecificModelAndWeComOptIn(t *testing.T) {
	for _, tc := range []struct{ agent, model, effort string }{
		{"claude", "other/sonnet[1m]", "max"},
		{"opencode", "gateway/family/model:free#deep", ""},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			home := t.TempDir()
			testcli.Isolate(t, home)
			path := filepath.Join(home, "config.yaml")
			input := []string{"restricted", tc.agent, tc.model}
			if tc.effort != "" {
				input = append(input, tc.effort)
			}
			input = append(input, "pm", "", t.TempDir(), "", "team", "", "sample-id", "sample-secret", "y")
			w, out := newTestWizard(t, wizardLines(input...))
			w.hasWeComCLI = true
			if err := w.run(path); err != nil {
				t.Fatal(err)
			}
			c, err := config.Load(path)
			if err != nil || c.DefaultAgent != tc.agent || c.DefaultRole != "pm" || c.Access.WeComCLI != "" || c.Agents.Claude.UseModelSettings {
				t.Fatal("wrong profile or implicit WeCom/Claude provider opt-in")
			}
			p := agent.ResolveProfile(c.Agents, tc.agent, "", "")
			if p.Model != tc.model || p.Effort != tc.effort || !strings.Contains(out.String(), "首次订阅成功") {
				t.Fatal("missing model, effort or pairing guidance")
			}
		})
	}
}

func TestWizardClaudeProviderRequiresSeparateConsent(t *testing.T) {
	for _, choice := range []string{"", "true"} {
		home := t.TempDir()
		testcli.Isolate(t, home)
		dir := filepath.Join(home, ".claude")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"model":"alias","env":{"ANTHROPIC_MODEL":"vendor/route","ANTHROPIC_AUTH_TOKEN":"private-placeholder"}}`), 0600); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(home, "config.yaml")
		w, out := newTestWizard(t, wizardLines("restricted", "claude", "#9", "#2", "high", choice, "", "", t.TempDir(), "team", "", "sample-id", "sample-secret", "y"))
		if err := w.run(path); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(path)
		if err != nil || cfg.Agents.Claude.Model != "vendor/route" || cfg.Agents.Claude.Effort != "high" || cfg.Agents.Claude.UseModelSettings != (choice == "true") {
			t.Fatal("selecting a model must be independent of authorizing personal settings")
		}
		data, err := os.ReadFile(path)
		if err != nil || strings.Contains(out.String(), "private-placeholder") || bytes.Contains(data, []byte("private-placeholder")) {
			t.Fatal("Claude credential crossed settings boundary")
		}
	}
}

func installedCodex(_ context.Context, _ *config.Config) []agent.CheckStatus {
	return []agent.CheckStatus{{Name: "codex", Available: true}}
}

func TestAgentChecksShowScopedAvailabilityWithoutCLIDiagnostics(t *testing.T) {
	bad := agent.CheckStatus{Name: "codex", Error: "private-diagnostic", Resolved: "private-path"}
	ok := agent.CheckStatus{Name: "codex", Available: true, Version: "codex-cli 0.123.0\nprivate-version"}
	var out bytes.Buffer
	defaults, scoped := reportAgentChecks(&out, []agent.ScopeChecks{{Group: ok, AdminDM: bad}}, true)
	if !defaults["codex"] || scoped["codex"] || !strings.Contains(out.String(), "管理员私聊") ||
		!strings.Contains(out.String(), "成员私聊 未开放") || !strings.Contains(out.String(), "0.123.0") ||
		strings.Contains(out.String(), "private-") {
		t.Fatalf("unexpected report: %s", out.String())
	}
	out.Reset()
	defaults, scoped = reportAgentChecks(&out, []agent.ScopeChecks{{Group: ok, AdminDM: ok, MemberDM: &bad}}, true)
	if defaults["codex"] || scoped["codex"] || !strings.Contains(out.String(), "成员私聊 不可用") || strings.Contains(out.String(), "private-") {
		t.Fatalf("missing active policy check: %s", out.String())
	}
	out.Reset()
	defaults, scoped = reportAgentChecks(&out, []agent.ScopeChecks{{Group: ok, AdminDM: ok}}, false)
	if !defaults["codex"] || !scoped["codex"] {
		t.Fatal("scoped group was omitted from local credential checks")
	}
}

func TestConfigureProfilesPreservesSettingsAndReferences(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	path, raw := editFixture(t)
	raw = append(raw, []byte("group_mode: trusted\r\ndefault_role: qa\r\ndm_policy: open\r\nagents:\r\n  codex:\r\n    model: \"${DOCK_EDIT_SAMPLE}\"  # keep this model\r\n    effort: low  # keep effort comment\r\n")...)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(action, input string, args ...string) string {
		t.Helper()
		w, out := newTestWizard(t, input)
		w.detect = installedCodex
		if err := w.settings(path, action, args); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		for _, marker := range []string{"synthetic-private", "sample-secret", "DOCK_EDIT_SAMPLE"} {
			if strings.Contains(out.String(), marker) {
				t.Fatal("sensitive configuration in console")
			}
		}
		return out.String()
	}
	run("configure", wizardLines("1", "", "2", "", "3", "", "4", "", "6", "", "9", "", "", "", "", ""))
	if got, _ := os.ReadFile(path); !bytes.Equal(got, raw) {
		t.Fatal("enter changed an existing preference")
	}
	out := run("configure", wizardLines(
		"9", "codex", "", "xhigh", "11",
		"9", "claude", "vendor/model[1m]", "none", "max",
		"9", "opencode", "vendor/model#fast", "10", "bad", "wecom-cli", "", "y"))
	if !strings.Contains(out, "需单独保存") || !strings.Contains(out, "推理强度无效") {
		t.Fatal("pending changes were lost or invalid input was accepted")
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.DefaultAgent != "codex" || cfg.Agents.Codex.Model != "synthetic-private" || cfg.Agents.Codex.Effort != "xhigh" ||
		cfg.Agents.Claude.Model != "vendor/model[1m]" || cfg.Agents.Claude.Effort != "max" ||
		cfg.Agents.OpenCode.Model != "vendor/model#fast" || cfg.Access.WeComCLI != "wecom-cli" {
		t.Fatal("profile overrides were not saved independently")
	}
	saved, _ := os.ReadFile(path)
	if !bytes.Contains(saved, []byte("\"${DOCK_EDIT_SAMPLE}\"  # keep this model\r\n")) || !bytes.Contains(saved, []byte("\"xhigh\"  # keep effort comment\r\n")) ||
		bytes.Contains(saved, []byte("synthetic-private")) || bytes.Contains(saved, []byte("sample-secret")) {
		t.Fatal("unrelated YAML or raw references changed")
	}
	info := run("show", "")
	for _, marker := range []string{"环境变量", "vendor/model#fast", "vendor/model[1m]", "xhigh", "max", "wecom-cli"} {
		if !strings.Contains(info, marker) {
			t.Errorf("missing %q in show", marker)
		}
	}
	run("set", "y\n", "agents.codex.effort", "default")
	run("set", "y\n", "agents.claude.model", "default")
	run("set", "y\n", "access.wecom_cli", "off")
	cfg, err = config.Load(path)
	if err != nil || cfg.Agents.Codex.Model != "synthetic-private" || cfg.Agents.Codex.Effort != "" ||
		cfg.Agents.Claude.Model != "" || cfg.Agents.Claude.Effort != "max" || cfg.Access.WeComCLI != "" {
		t.Fatal("default reset changed the wrong overrides")
	}
}

func TestModelCandidateNumberAndLiteralID(t *testing.T) {
	hints := agent.ModelHints{Models: []string{"vendor/demo", "default"}}
	for _, tc := range []struct{ input, want string }{
		{"1", "vendor/demo"}, {"#1", "vendor/demo"}, {"id 1", "1"},
		{"id 42", "42"}, {"vendor/1", "vendor/1"},
		{"2", "default"}, {"#2", "default"}, {"id default", "default"}, {"default", ""},
	} {
		w, _ := newTestWizard(t, wizardLines(tc.input))
		got, err := w.readModelField(config.DefaultConfig(), "agents.codex.model", hints, nil)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v", tc.input, got, err)
		}
	}
	for _, invalid := range []string{"0", "3", "42", "#3", strings.Repeat("9", 36), "id sk-test", "id https://example.invalid"} {
		w, out := newTestWizard(t, wizardLines(invalid, "1"))
		got, err := w.readModelField(config.DefaultConfig(), "agents.codex.model", hints, nil)
		if err != nil || got != "vendor/demo" || strings.Count(out.String(), "回车保留") != 2 {
			t.Fatalf("%q should prompt again: got %q err %v", invalid, got, err)
		}
	}
	w, _ := newTestWizard(t, wizardLines("42"))
	if got, err := w.readModelField(config.DefaultConfig(), "agents.codex.model", agent.ModelHints{}, nil); err != nil || got != "42" {
		t.Fatal("without a list, numeric model IDs should remain literal")
	}
	if got, err := modelSetting("agents.codex.model", "1"); err != nil || got != "1" {
		t.Fatal("noninteractive edits must preserve numeric IDs")
	}
}

func TestConfigureSelectsLocalModelWithoutImportingProvider(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	path, _ := editFixture(t)
	dir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("model = \"custom/team-route\"\n[model_providers.example]\napi_key = \"secret-never-copy\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w, out := newTestWizard(t, wizardLines("9", "codex", "#8", "#1", "high", "", "y"))
	w.detect = installedCodex
	if err := w.settings(path, "configure", nil); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.Agents.Codex.Model != "custom/team-route" || cfg.Agents.Codex.Effort != "high" {
		t.Fatal("did not select the offered third-party model")
	}
	saved, err := os.ReadFile(path)
	if err != nil || bytes.Contains(saved, []byte("secret-never-copy")) || strings.Contains(out.String(), "secret-never-copy") {
		t.Fatal("provider fields crossed the model selection boundary")
	}
}

func TestSetAddsMissingSectionsAndRejectsInvalidOverrides(t *testing.T) {
	path, raw := editFixture(t)
	for _, spec := range [][2]string{
		{"agents.codex.effort", "max"}, {"agents.claude.effort", "none"},
		{"agents.claude.use_model_settings", "enabled"},
		{"agents.opencode.effort", "high"}, {"agents.claude.model", "--help"},
		{"agents.codex.model", "bad\narg"}, {"agents.opencode.model", "provider/model#"},
		{"access.wecom_cli", "./untrusted"}, {"access.wecom_cli", "something-else"},
	} {
		w, _ := newTestWizard(t, "y\n")
		if err := w.settings(path, "set", spec[:]); err == nil {
			t.Fatalf("unsafe override accepted for %s", spec[0])
		}
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, raw) {
		t.Fatal("invalid edits changed the original file")
	}
	for _, spec := range [][2]string{
		{"agents.codex.model", "provider/route"}, {"agents.codex.effort", "minimal"},
		{"agents.claude.model", "vendor/third-party"}, {"agents.claude.effort", "HIGH"},
		{"agents.opencode.model", "vendor/model#deep"}, {"access.wecom_cli", filepath.Join(filepath.Dir(path), "cli dir", "wecom-cli")},
	} {
		w, _ := newTestWizard(t, "y\n")
		w.detect = installedCodex
		if err := w.settings(path, "set", spec[:]); err != nil {
			t.Fatalf("failed to add %s: %v", spec[0], err)
		}
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.Agents.Codex.Model != "provider/route" || cfg.Agents.Codex.Effort != "minimal" ||
		cfg.Agents.Claude.Effort != "high" || cfg.Agents.Claude.Model != "vendor/third-party" ||
		cfg.Agents.OpenCode.Model != "vendor/model#deep" || !filepath.IsAbs(cfg.Access.WeComCLI) {
		t.Fatal("missing nested settings")
	}
}

func TestClaudeProviderSettingsRequireExplicitOptIn(t *testing.T) {
	path, raw := editFixture(t)
	w, _ := newTestWizard(t, "12\n\n\n")
	if err := w.settings(path, "configure", nil); err != nil {
		t.Fatal(err)
	}
	w, _ = newTestWizard(t, "12\ntrue\n\nn\n")
	if err := w.settings(path, "configure", nil); err == nil {
		t.Fatal("cancelled provider opt-in succeeded")
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, raw) {
		t.Fatal("settings changed without consent")
	}
	w, out := newTestWizard(t, "12\ntrue\n\ny\n")
	if err := w.settings(path, "configure", nil); err != nil {
		t.Fatal(err)
	}
	if c, e := config.Load(path); e != nil || !c.Agents.Claude.UseModelSettings || !strings.Contains(out.String(), "认证环境变量") {
		t.Fatal("missing explicit provider opt-in or warning")
	}
	w, _ = newTestWizard(t, "y\n")
	if err := w.settings(path, "set", []string{"agents.claude.use_model_settings", "false"}); err != nil {
		t.Fatal(err)
	}
	if c, e := config.Load(path); e != nil || c.Agents.Claude.UseModelSettings {
		t.Fatal("cannot turn provider settings off")
	}
}

func TestDSHProfileValidatesEffortAgainstPendingModel(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	cfg := config.DefaultConfig()
	// A single setting key must fail at the input prompt, just like menu 9.
	single, prompt := newTestWizard(t, wizardLines("high", "default"))
	if v, err := single.promptSetting(cfg, "agents.dsh.effort"); err != nil || v != "" || !strings.Contains(prompt.String(), "DSH 覆盖模型") {
		t.Fatalf("invalid single-field override accepted: %v, %v", v, err)
	}
	cfg.GroupMode, cfg.DefaultAgent = "native-full", "dsh"
	w, out := newTestWizard(t, wizardLines("", "3", "back", "fixture/model", "high"))
	w.navigating = true
	if err := w.setupProfile(cfg); err != nil || cfg.Agents.DSH.Model != "fixture/model" || cfg.Agents.DSH.Effort != "high" || !strings.Contains(out.String(), "DSH 覆盖模型") {
		t.Fatalf("could not correct the profile in place: %v, %s", err, out)
	}
	// Clearing the model while retaining the old effort must allow clearing
	// that effort at the same prompt, without losing other wizard changes.
	w, out = newTestWizard(t, wizardLines("default", "", "default"))
	v, err := w.promptProfile(cfg, "dsh")
	if err != nil || v["agents.dsh.model"] != "" || v["agents.dsh.effort"] != "" || !strings.Contains(out.String(), "DSH 覆盖模型") {
		t.Fatalf("could not clear the profile in place: %v, %s", err, out)
	}
}

func TestNativeModelSettingsRoundTrip(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	for _, tc := range []struct{ name, model, effort string }{
		{"pi", "fixture/pi", "off"}, {"workbuddy", "fixture/model", "minimal"}, {"dsh", "fixture/deepseek-flash", "high"}, {"zcode", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.GroupMode = "native-full"
			cfg.DefaultAgent = tc.name
			w, _ := newTestWizard(t, wizardLines(tc.model, tc.effort))
			if err := w.setupProfile(cfg); err != nil {
				t.Fatal(err)
			}
			got := cfg.Agents.NativeCLI(tc.name)
			if got.Model != tc.model || got.Effort != tc.effort {
				t.Fatalf("profile %+v", got)
			}
			if tc.name == "zcode" {
				if err := config.ValidateModel(tc.name, "other", ""); err == nil {
					t.Fatal("accepted unusable model")
				}
				return
			}
			path, raw := editFixture(t)
			prefix := "agents." + tc.name + "."
			if err := editConfigFile(path, raw, map[string]any{prefix + "model": tc.model, prefix + "effort": tc.effort}); err != nil {
				t.Fatal(err)
			}
			round, err := config.Load(path)
			if err != nil || currentSetting(round, prefix+"model") != tc.model || currentSetting(round, prefix+"effort") != tc.effort {
				t.Fatal("profile not preserved", err)
			}
		})
	}
}
