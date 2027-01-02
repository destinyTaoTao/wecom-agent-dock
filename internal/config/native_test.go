package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNativeModeRequiresExplicitLocalChoice(t *testing.T) {
	for value, want := range map[string]NativeMode{"native": Native, "Native-Full": NativeFull, "trusted": "", "restricted": "", "": ""} {
		path := filepath.Join(t.TempDir(), "policy.yaml")
		body := "group_mode: '" + value + "'\n"
		if want != "" {
			body += "trusted_skill_packs: [absent-old-pack.yaml]\n"
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadPolicy(path)
		if err != nil || cfg.NativeGroupMode() != want || (want != "" && cfg.IsTrustedGroupMode()) {
			t.Fatalf("policy %q: %v", value, err)
		}
	}
	for _, invalid := range []string{"full", "native_full", "native-fll", "on"} {
		if _, err := Parse([]byte("group_mode: " + invalid)); err == nil {
			t.Errorf("invalid mode %q accepted", invalid)
		}
	}
	if _, err := Parse([]byte("native_dev_sit: -1")); err == nil {
		t.Fatal("accepted negative SIT number")
	}
}

func TestNativePolicyNeverInstantiatesUnusedTools(t *testing.T) {
	const base = "group_mode: native-full\nbots: [{bot_id: fixture, bot_secret: example}]\n" +
		"trusted_skill_packs: [missing.yaml]\ntrusted_queries: {old: {script: never.py}}\n" +
		"trusted_lark_docs_as: bot\ntrusted_lark_tables: links\n" +
		"read_only_mcp: {obsolete: {url: 'http://obsolete.invalid/mcp', tools: [read]}}\n"
	for _, tc := range []struct {
		name, extra string
		usesMCP     bool
	}{
		{"native-only", "read_only_skills: {uninstalled: example}\n", false},
		{"allowed-dm", "dm_policy: allowlist\nallowed_dm_users: [staff]\n", true},
		{"open-dm", "dm_policy: open\n", true},
		{"admin-explicit", "agents: {claude: {admin_inject_read_only_mcp: true}}\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "test.yaml")
			if err := os.WriteFile(p, []byte(base+tc.extra), 0600); err != nil {
				t.Fatal(err)
			}
			c, err := LoadPolicy(p)
			if err != nil {
				t.Fatal(err)
			}
			if len(c.TrustedQueries)+len(c.TrustedSkillPacks) > 0 || c.TrustedLarkDocsAs != "" || c.TrustedLarkTables != "" || len(c.ReadOnlySkills) > 0 {
				t.Fatal("unused policy retained")
			}
			if (len(c.ReadOnlyMCP) > 0) != tc.usesMCP || (c.ValidateForRun() != nil) != tc.usesMCP {
				t.Fatal("unused backend blocked startup or active backend lost validation")
			}
		})
	}
}
