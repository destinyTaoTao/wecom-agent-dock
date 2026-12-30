package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

func TestLocalModelHintsAreBoundedAndNeverLoadProviderFields(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.DefaultConfig()
	check := func(name string, want ...string) {
		t.Helper()
		if got := LocalModelHints(cfg, name).Models; !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	write(filepath.Join(home, ".codex", "config.toml"), "model = \"vendor/alias\"\nmodel_reasoning_effort = \"high\"\n[profiles.other]\nmodel = \"irrelevant\"")
	if effort := LocalModelHints(cfg, "codex").Effort; effort != "high" {
		t.Fatal("missing local effort hint")
	}
	t.Setenv("CODEX_HOME", filepath.Join(home, "alternate"))
	write(filepath.Join(home, "alternate", "config.toml"), "model = \"alternate-alias\"")
	check("codex", "vendor/alias", "alternate-alias")
	cfg.Agents.Codex.CodexHome = filepath.Join(home, "alternate")
	check("codex", "alternate-alias")
	claude := filepath.Join(home, ".claude", "settings.json")
	write(claude, `{"model":"route","env":{"ANTHROPIC_MODEL":"route","ANTHROPIC_DEFAULT_SONNET_MODEL":"route/x[1m]","ANTHROPIC_DEFAULT_OPUS_MODEL":"sk-sample","ANTHROPIC_DEFAULT_HAIKU_MODEL":"https://invalid","ANTHROPIC_API_KEY":"private-placeholder"}}`)
	check("claude", "route", "route/x[1m]")
	if !HasClaudeModelSettings() {
		t.Fatal("missing explicit opt-in prompt for an available Claude account")
	}
	write(claude, `{"model":"route","effortLevel":"max"}`)
	if effort := LocalModelHints(cfg, "claude").Effort; effort != "max" {
		t.Fatal("missing local Claude effort hint")
	}
	if HasClaudeModelSettings() {
		t.Fatal("a model name does not imply authentication")
	}
	oc := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode", "opencode.json")
	write(oc, `{"model":"beta/current","provider":{"beta":{"options":{"apiKey":"private-placeholder"},"models":{"current":{"variants":{"deep":{},"off":{"disabled":true}}},"other":{}}},"alpha":{"models":{"light":{},"sk-example":{}}}}}`)
	check("opencode", "beta/current", "alpha/light", "beta/current#deep", "beta/other")
	write(oc, `{"providers":{"alpha":{"settings":{"apiKey":"private-placeholder"},"models":{"tiny":{"variants":{"quick":{},"off":{"disabled":true}}},"x":{}}}},"provider":{"alpha":{"models":{"tiny":{},"legacy":{}}}}}`)
	check("opencode", "alpha/legacy", "alpha/tiny", "alpha/tiny#quick", "alpha/x")
	write(oc, `{"model":"route"}`+strings.Repeat(" ", maxModelFile))
	check("opencode")
	write(oc, `{"model":"partial"`)
	check("opencode")
	check("unknown")
}
