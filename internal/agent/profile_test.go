package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestPerTurnEffortReachesBothCLIs(t *testing.T) {
	cfg := config.DefaultConfig().Agents
	cfg.Claude.Effort = "high"
	cx := NewCodexAdapter(cfg.Codex)
	cl := NewClaudeAdapter(cfg.Claude)
	for _, thread := range []string{"", "resumed"} {
		r := TurnRequest{Model: "selected", Effort: "medium", ThreadID: thread, PromptInput: PromptInput{IsAdmin: true}}
		cargs := strings.Join(cx.buildArgs(r), " ")
		largs := strings.Join(cl.buildBaseArgs(r, "", true), " ")
		if !strings.Contains(cargs, `model_reasoning_effort="medium"`) || !strings.Contains(largs, "--effort medium") || !strings.Contains(cargs, "--model selected") || !strings.Contains(largs, "--model selected") {
			t.Fatalf("missing selection for %q", thread)
		}
		fp := cl.SessionFingerprint(r)
		r.Effort = "high"
		if fp == cl.SessionFingerprint(r) {
			t.Fatal("warm Claude sessions cannot mix effort levels")
		}
	}
}

func TestRegisteredAgentIsSelectable(t *testing.T) {
	e := NewEngine(config.DefaultConfig().Agents, PoolOptions{})
	defer e.Close()
	e.Register(&captureAdapter{name: "future"})
	s, err := e.ParseSelection("future provider/model")
	if err != nil || s.Agent != "future" || s.Model != "provider/model" {
		t.Fatalf("selection: %+v %v", s, err)
	}
}

func TestProviderSecretsCollectsHostCredentialsAndSkipsPWD(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("MYSQL_PWD", "mysql-secret-value-123")
	t.Setenv("REDIS_PASS", "redis-secret-value-456")
	t.Setenv("PWD", "/workspace/should-not-be-redacted")
	t.Setenv("OLDPWD", "/workspace/old-should-not-be-redacted")

	putFixture(t, filepath.Join(home, ".claude", "settings.json"), `{"env":{"ANTHROPIC_AUTH_TOKEN":"claude-settings-token-999","CUSTOM_GATEWAY_SECRET":"gw-secret-888"}}`)
	putFixture(t, filepath.Join(home, ".claude", ".credentials.json"), `{"claudeAiOauth":{"accessToken":"oauth-access-token-777","refreshToken":"oauth-refresh-token-666"}}`)
	putFixture(t, filepath.Join(home, ".codex", "auth.json"), `{"OPENAI_API_KEY":"codex-openai-key-555","tokens":{"access_token":"codex-jwt-access-444","refresh_token":"codex-jwt-refresh-333"}}`)

	cfg := config.DefaultConfig().Agents
	cfg.Claude.UseModelSettings = false // default in native/native-full and admin DM
	got := ProviderSecrets(cfg)

	for _, want := range []string{
		"mysql-secret-value-123",
		"redis-secret-value-456",
		"claude-settings-token-999",
		"gw-secret-888",
		"oauth-access-token-777",
		"oauth-refresh-token-666",
		"codex-openai-key-555",
		"codex-jwt-access-444",
		"codex-jwt-refresh-333",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("ProviderSecrets missing %q", want)
		}
	}
	for _, forbidden := range []string{"/workspace/should-not-be-redacted", "/workspace/old-should-not-be-redacted"} {
		if slices.Contains(got, forbidden) {
			t.Errorf("ProviderSecrets wrongly captured PWD/OLDPWD value %q", forbidden)
		}
	}
	_ = os.RemoveAll(home)
}
