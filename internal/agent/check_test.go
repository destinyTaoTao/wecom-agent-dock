package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestScopedWarningsDoNotConsultRealCredentialsOrLeaveProbes(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE"} {
		t.Setenv(key, home)
	}
	for _, key := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "OPENAI_API_KEY"} {
		t.Setenv(key, "")
	}
	c := config.DefaultConfig()
	c.DataDir = t.TempDir()
	c.GroupMode = "trusted"
	available := map[string]bool{"claude": true, "codex": true}
	warnings := strings.Join(ScopedWarnings(c, available), " ")
	if !strings.Contains(warnings, "Codex") || !strings.Contains(warnings, "use_model_settings") {
		t.Fatal("missing login warnings")
	}
	c.Agents.Claude.UseModelSettings = true
	putFixture(t, filepath.Join(home, ".claude", "settings.json"), "{\"env\":{\"ANTHROPIC_API_KEY\":\"local-test\"}}")
	putFixture(t, filepath.Join(home, ".codex", "auth.json"), "fixture")
	if got := ScopedWarnings(c, available); len(got) > 0 {
		t.Fatal("unexpected warnings:", got)
	}
	entries, err := os.ReadDir(c.DataDir)
	if err != nil || len(entries) != 0 {
		t.Fatal("probe left a file behind")
	}
	c.DataDir = filepath.Join(home, "missing")
	if got := ScopedWarnings(c, available); len(got) != 1 || !strings.Contains(got[0], "权限") {
		t.Fatal("unusable directory was not detected")
	}
}
