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
}
