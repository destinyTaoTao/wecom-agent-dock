package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExampleAndAccessBoundaries(t *testing.T) {
	t.Setenv("WECOM_BOT_ID", "synthetic-id")
	t.Setenv("WECOM_BOT_SECRET", "synthetic-secret")
	c, err := Load(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err = c.ValidateForRun(); err != nil {
		t.Fatal(err)
	}
	if len(c.Bots) != 1 || c.Bots[0].BotID != "synthetic-id" || c.Bots[0].BotSecret != "synthetic-secret" {
		t.Fatal("template must resolve environment credentials")
	}
	if c.GroupMode != "restricted" || c.Access.WeComCLI != "" || len(c.Access.RawRoles) > 0 || len(c.TrustedStateDirs) > 0 || len(c.Repos) > 0 {
		t.Fatal("example contains local grants")
	}
	for _, bad := range []string{".ssh", ".CLAUDE", ".codex", "../dir", "x", ".", "~/.state", ".tools/x"} {
		c.TrustedStateDirs = []string{bad}
		if c.ValidateForRun() == nil {
			t.Errorf("accepted invalid state directory %q", bad)
		}
	}
	c.TrustedStateDirs = []string{".test-state"}
	c.Access.Positions = map[string]string{"主管": "admin"}
	if c.ValidateForRun() == nil {
		t.Fatal("position grants admin")
	}
	c.Access.Positions = nil
	c.Access.Users = map[string]string{"user": "admin"}
	if c.ValidateForRun() == nil {
		t.Fatal("local binding grants admin")
	}
	c.Access.Users = nil
	c.RepoPatterns = []string{"../{name}"}
	if c.ValidateForRun() == nil {
		t.Fatal("repo path not local")
	}
	c.RepoPatterns = []string{"projects/{name}/{name}"}
	if err := c.ValidateForRun(); err != nil {
		t.Fatal(err)
	}
	c.ProjectRoot = t.TempDir()
	target := filepath.Join(c.ProjectRoot, "projects", "demo", "demo")
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	if got, ok := c.ResolveRepoAlias("demo"); !ok || got != target {
		t.Fatal("nested lookup failed")
	}
}
