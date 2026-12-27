package config

import (
	"slices"
	"testing"
)

func TestTrustedQueryValidation(t *testing.T) {
	query := TrustedQuery{Skill: "read-invoice", Script: "scripts/lookup.py", Description: "Look up an invoice.", Args: []string{"--id", "{invoice_id}", "--site", "sandbox"}}
	cfg := Config{TrustedQueries: map[string]TrustedQuery{"invoice": query}, TrustedLarkDocsAs: "bot"}
	if err := cfg.validateTrustedQueries(); err != nil {
		t.Fatal(err)
	}
	got, err := query.Arguments(map[string]string{"invoice_id": "INV-SAMPLE_12"})
	if err != nil || !slices.Equal(got, []string{"--id", "INV-SAMPLE_12", "--site", "sandbox"}) {
		t.Fatalf("arguments: %v %v", got, err)
	}
	for _, v := range []string{"", "../file", "--mode", "a b", "a;b", "a\nb", "https://example.invalid", "a\\b", "a/b", "a&b", "/x", "' or 1=1", "a..b", "$(task)"} {
		if _, err := query.Arguments(map[string]string{"invoice_id": v}); err == nil {
			t.Errorf("accepted identifier %q", v)
		}
	}
	for _, key := range []string{"../private", "scripts/../../entry.py", "scripts/.hidden.py", "scripts/run.cmd", "scripts/%3F.py", "/scripts/check.py", "scripts/test.py --other"} {
		copy := query
		copy.Script = key
		if copy.Validate() == nil {
			t.Errorf("accepted script %q", key)
		}
	}
	for _, arg := range []string{"--option={id}", "{id} {cmd}", "bad\x00flag", "{user-input}"} {
		copy := query
		copy.Args = []string{arg}
		if copy.Validate() == nil {
			t.Errorf("accepted placeholder %q", arg)
		}
	}
	cfg.PrivilegedSkills = []string{"read-*"}
	if cfg.validateTrustedQueries() == nil {
		t.Fatal("exposed privileged skill")
	}
	cfg.PrivilegedSkills = nil
	cfg.TrustedLarkDocsAs = "admin"
	if cfg.validateTrustedQueries() == nil {
		t.Fatal("unknown Lark identity")
	}
}
