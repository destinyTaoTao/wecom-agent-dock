package config

import "testing"

func TestModelDefaultsAndValidation(t *testing.T) {
	cfg, err := Parse([]byte("{}"))
	if err != nil || cfg.DefaultAgent != "codex" || cfg.Agents.Codex.Model != "gpt-6.2-sol" || cfg.Agents.Codex.Effort != "high" || cfg.Concurrency.MaxGlobal != 5 || cfg.Concurrency.MaxPerGroup != 5 {
		t.Fatal("unexpected defaults")
	}
	cfg, err = Parse([]byte("agents: {codex: {model: '', effort: ''}}"))
	if err != nil || cfg.Agents.Codex.Model != "" || cfg.Agents.Codex.Effort != "" {
		t.Error("explicit empty settings must preserve native defaults")
	}
	for _, raw := range []string{"default_agent: misspelled", "bots: [{default_agent: unknown}]"} {
		if _, err = Parse([]byte(raw)); err == nil {
			t.Fatal("invalid agent silently fell back")
		}
	}
	for _, raw := range []string{"agents: {codex: {effort: max}}", "agents: {claude: {model: '--oops'}}"} {
		cfg, err = Parse([]byte(raw))
		if err != nil || cfg.Agents.validateModels() == nil {
			t.Fatal("invalid model configuration accepted")
		}
	}
}
