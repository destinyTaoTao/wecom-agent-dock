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

func TestSelectionPreservesOnlyFieldsOfSameAdapter(t *testing.T) {
	e := NewEngine(config.DefaultConfig().Agents, PoolOptions{})
	defer e.Close()
	before := Selection{Agent: "claude", Model: "vendor/special", Effort: "max"}
	for cmd, want := range map[string]Selection{
		"claude":                     before,
		"claude other":               {Agent: "claude", Model: "other", Effort: "max"},
		"claude default":             {Agent: "claude", Effort: "max"},
		"claude default default":     {Agent: "claude"},
		"codex":                      {Agent: "codex"},
		"opencode vendor/route#fast": {Agent: "opencode", Model: "vendor/route#fast"},
		"default":                    {},
	} {
		if got, err := e.ParseSelectionFor(cmd, before); err != nil || got != want {
			t.Errorf("%s: got %+v %v", cmd, got, err)
		}
	}
}

func TestCheckConfiguredProfileFlags(t *testing.T) {
	st := CheckStatus{Available: true}
	base := profileFlags("", "", "--effort", "--tools")
	if !checkHelpText(st, "", "--tools", base...).Available {
		t.Fatal("default profile required an unused flag")
	}
	flags := profileFlags("vendor/alias", "high", "--effort", "--tools")
	if checkHelpText(st, "", "--tools --model --effort-other", flags...).Available ||
		!checkHelpText(st, "", "--tools --model --effort", flags...).Available {
		t.Fatal("Claude overrides require both flags")
	}
	if !checkHelpText(st, "run", "--model, -m string", "--model").Available ||
		checkHelpText(st, "exec resume", "--model", profileFlags("route", "medium", "--config")...).Available {
		t.Fatal("missing Codex config option or unexpected OpenCode alias rejection")
	}
}

func TestNoImplicitOverridesAndOpenCodeVariants(t *testing.T) {
	cfg := config.DefaultConfig().Agents
	for _, id := range []string{"", "existing-thread"} {
		req := TurnRequest{ThreadID: id, PromptInput: PromptInput{IsAdmin: true}}
		for _, args := range [][]string{
			NewCodexAdapter(cfg.Codex).buildArgs(req),
			NewClaudeAdapter(cfg.Claude).buildBaseArgs(req, "", false),
			NewOpenCodeAdapter(cfg.OpenCode).buildArgs(req),
		} {
			if slices.Contains(args, "--model") || slices.Contains(args, "--effort") || strings.Contains(strings.Join(args, " "), "model_reasoning_effort=") {
				t.Fatal("adapter overrode the CLI default")
			}
		}
		const route = "vendor/provider/model#deep"
		oc := NewOpenCodeAdapter(config.OpenCodeConfig{Model: route})
		args := oc.buildArgs(req)
		idx := slices.Index(args, "--model")
		if idx < 0 || idx+1 >= len(args) || args[idx+1] != route || slices.Contains(args, "--effort") {
			t.Fatal("OpenCode variant must stay in a single --model argument")
		}
	}
	e := NewEngine(cfg, PoolOptions{})
	defer e.Close()
	s, err := e.ParseSelection("opencode vendor/model#deep")
	if err != nil || s.Model != "vendor/model#deep" || s.Effort != "" {
		t.Fatal("OpenCode group selection lost its variant")
	}
}

func TestTurnAdapterKeepsOriginalConfigThroughReload(t *testing.T) {
	cfg := config.DefaultConfig().Agents
	e := NewEngine(cfg, PoolOptions{})
	defer e.Close()
	first := make(map[string]Adapter)
	for _, name := range e.Names() {
		a, err := e.turnAdapter(name)
		if err != nil {
			t.Fatal(err)
		}
		first[name] = a
	}
	next := cfg
	next.Codex.Binary = "new-codex"
	next.Claude.Binary = "new-claude"
	next.OpenCode.Binary = "new-opencode"
	e.UpdateConfig(next)
	if first["codex"].(*CodexAdapter).getConfig().Binary != cfg.Codex.Binary ||
		first["claude"].(*ClaudeAdapter).getConfig().Binary != cfg.Claude.Binary ||
		first["opencode"].(*OpenCodeAdapter).getConfig().Binary != cfg.OpenCode.Binary {
		t.Fatal("an in-flight CLI configuration changed during reload")
	}
	second, err := e.turnAdapter("claude")
	if err != nil || second.(*ClaudeAdapter).getConfig().Binary != next.Claude.Binary {
		t.Fatal("a new turn retained the old adapter")
	}
}

func TestProviderSecretsIncludeOpenCodeAuthFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "inherited"))
	cfg := config.DefaultConfig().Agents
	cfg.OpenCode.Env = map[string]string{"XDG_DATA_HOME": filepath.Join(home, "configured")}
	putFixture(t, filepath.Join(home, ".local", "share", "opencode", "auth.json"), `{"example":{"key":"fixture-api-key"}}`)
	putFixture(t, filepath.Join(home, "inherited", "opencode", "auth.json"), `{"example":{"access":"fixture-access"}}`)
	putFixture(t, filepath.Join(home, "configured", "opencode", "auth.json"), `{"example":{"refresh":"fixture-refresh"}}`)
	putFixture(t, filepath.Join(home, ".claude", "settings.json"), `{"key":"ordinary-field"}`)
	got := ProviderSecrets(cfg)
	if !slices.Contains(got, "fixture-api-key") || !slices.Contains(got, "fixture-access") ||
		!slices.Contains(got, "fixture-refresh") || slices.Contains(got, "ordinary-field") {
		t.Fatal("unexpected credential set for OpenCode")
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
