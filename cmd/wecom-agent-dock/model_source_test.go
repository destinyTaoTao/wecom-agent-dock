package main

import (
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestModelSourceByPolicyAndBack(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	write := func(dir, file, content string) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	alt := filepath.Join(home, "private-location")
	t.Setenv("CODEX_HOME", alt)
	write(alt, "config.toml", "model = \"vendor/active\"\nmodel_reasoning_effort = \"high\"")
	write(filepath.Join(home, ".codex"), "config.toml", "model = \"vendor/usual\"\nmodel_reasoning_effort = \"low\"")
	for _, tc := range []struct{ mode, want, effort string }{
		{"native-full", "vendor/active", "high"},
		{"restricted", "vendor/usual", "low"},
	} {
		c := config.DefaultConfig()
		c.GroupMode = tc.mode
		w, out := newTestWizard(t, wizardLines("#1", "back", "", "medium"))
		w.navigating = true
		values, err := w.promptProfile(c, "codex")
		if err != nil || values["agents.codex.model"] != tc.want || values["agents.codex.effort"] != "medium" || c.Agents.Codex.Model != "" {
			t.Fatalf("wrong model or back behavior %s: %v\n%s", tc.mode, err, out)
		}
		for _, hint := range []string{"CODEX_HOME", "~/.codex", tc.effort, "回车保留 " + tc.want} {
			if !strings.Contains(out.String(), hint) {
				t.Errorf("missing %q for %s", hint, tc.mode)
			}
		}
		if strings.Contains(out.String(), "private-location") {
			t.Fatal("exposed a local path")
		}
	}
	t.Setenv("CLAUDE_CONFIG_DIR", alt)
	write(alt, "settings.json", `{"model":"vendor/alt","env":{"ANTHROPIC_API_KEY":"never-log-me"}}`)
	c := config.DefaultConfig()
	c.DefaultAgent = "claude"
	w, out := newTestWizard(t, wizardLines("#1", ""))
	if err := w.setupProfile(c); err != nil || c.Agents.Claude.UseModelSettings || !strings.Contains(out.String(), "CLAUDE_CONFIG_DIR") || !strings.Contains(out.String(), "仅供参考") || strings.Contains(out.String(), "never-log-me") {
		t.Fatalf("incorrect authentication source: %s", out)
	}
	write(filepath.Join(home, ".claude"), "settings.json", `{"env":{"ANTHROPIC_API_KEY":"never-log-me"}}`)
	w, out = newTestWizard(t, wizardLines("vendor/team", "low", "back", "high", "true"))
	w.navigating = true
	if err := w.setupProfile(c); err != nil || c.Agents.Claude.Model != "vendor/team" || c.Agents.Claude.Effort != "high" || !c.Agents.Claude.UseModelSettings || strings.Contains(out.String(), "never-log-me") {
		t.Fatalf("back from Claude consent lost the profile: %s", out)
	}
}
