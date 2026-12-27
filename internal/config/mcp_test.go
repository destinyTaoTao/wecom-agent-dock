package config

import "testing"

func TestMCPRejectsAccidentalWriteTools(t *testing.T) {
	c := DefaultConfig()
	c.Bots = []BotConfig{{Name: "test", BotID: "demo", BotSecret: "demo"}}
	for _, name := range []string{"gitPush", "git-commit", "filesystem_write_file", "trigger-build", "run_shell", "dbUpdate", "redis-del", "deploy", "deleteRecord", "apply_patch"} {
		c.ReadOnlyMCP = map[string]ReadOnlyServer{"example": {URL: "https://example.invalid/mcp", Tools: []string{name}}}
		if err := c.ValidateForRun(); err == nil {
			t.Errorf("allowed %s", name)
		}
	}
	c.ReadOnlyMCP = map[string]ReadOnlyServer{"example": {URL: "https://example.invalid/mcp", Tools: []string{"orders-execute-sql", "getCommit", "get-build-status", "list_commits", "list-merge-requests", "redis-get", "read_document"}, DisabledTools: []string{"write"}}}
	if err := c.ValidateForRun(); err != nil {
		t.Fatalf("read tools: %v", err)
	}
}
