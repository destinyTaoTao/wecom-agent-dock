package config

import "testing"

func TestModelDefaultsAndValidation(t *testing.T) {
	cfg, err := Parse([]byte("{}"))
	if err != nil || cfg.DefaultAgent != "codex" || cfg.Agents.Codex.Model != "" || cfg.Agents.Codex.Effort != "" || cfg.Concurrency.MaxGlobal != 5 || cfg.Concurrency.MaxPerGroup != 5 {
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

func TestThirdPartyRoutesAndAdapterSpecificEffort(t *testing.T) {
	for _, tc := range []struct {
		name, model, effort string
		valid               bool
	}{
		{"codex", "proxy/team/model:fast", "xhigh", true},
		{"codex", "alias", "max", false},
		{"claude", "third-party[1m]", "max", true},
		{"claude", "alias", "minimal", false},
		{"opencode", "vendor/model#reasoning", "", true},
		{"opencode", "vendor/provider/model:free#deep-v2", "", true},
		{"opencode", "vendor/model", "low", false},
		{"opencode", "vendor/model#", "", false},
		{"opencode", "vendor/model#a#b", "", false},
		{"opencode", "vendor/#deep", "", false},
		{"opencode", "vendor/model#--flag", "", false},
		{"opencode", "vendor/model#deep --flag", "", false},
		{"opencode", "vendor/model#deep\n", "", false},
		{"codex", "vendor/model#deep", "", false},
		{"codex", "https://models.invalid", "", false},
		{"claude", "sk-example-placeholder", "", false},
		{"opencode", "vendor/sk-example-placeholder", "", false},
	} {
		if err := ValidateModel(tc.name, tc.model, tc.effort); (err == nil) != tc.valid {
			t.Errorf("%s %q %q: %v", tc.name, tc.model, tc.effort, err)
		}
	}
}
