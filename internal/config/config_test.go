package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseAndDefaults(t *testing.T) {
	t.Setenv("TEST_BOT_SECRET", "super-secret-value")

	yamlData := `
data_dir: ~/test-wecom-agent-dock
admins:
  - "sample-user"
bots:
  - name: main
    bot_id: "aibot_12345"
    bot_secret: "${TEST_BOT_SECRET}"
repos:
  orders: "C:\\samples\\orders"
`
	cfg, err := Parse([]byte(yamlData))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if err := cfg.ValidateForRun(); err != nil {
		t.Fatalf("ValidateForRun failed: %v", err)
	}
	if cfg.Bots[0].BotSecret != "super-secret-value" {
		t.Fatalf("expected expanded secret, got %q", cfg.Bots[0].BotSecret)
	}
	if cfg.Bots[0].WSURL != DefaultWSURL {
		t.Fatalf("expected default ws url, got %q", cfg.Bots[0].WSURL)
	}
	if cfg.DefaultAgent != "codex" || cfg.Bots[0].DefaultAgent != "codex" {
		t.Fatalf("unexpected default agent: %q / %q", cfg.DefaultAgent, cfg.Bots[0].DefaultAgent)
	}
	if cfg.Concurrency.MaxGlobal != DefaultMaxGlobal {
		t.Fatalf("expected max_global=%d, got %d", DefaultMaxGlobal, cfg.Concurrency.MaxGlobal)
	}
	home, _ := os.UserHomeDir()
	wantDataDir := filepath.Join(home, "test-wecom-agent-dock")
	if cfg.DataDir != wantDataDir {
		t.Fatalf("expected data_dir %q, got %q", wantDataDir, cfg.DataDir)
	}
	if got, ok := cfg.ResolveRepoAlias("ORDERS"); !ok || got != filepath.Clean(`C:\samples\orders`) {
		t.Fatalf("expected case-insensitive alias match, got %q (%v)", got, ok)
	}
}

func TestNormalizeHelpers(t *testing.T) {
	if NormalizeAgent("claude-code") != "claude" {
		t.Fatal("claude-code should normalize to claude")
	}
	if NormalizeAgent("GPT") != "codex" {
		t.Fatal("GPT should normalize to codex")
	}
	if NormalizeAgent("oc") != "opencode" {
		t.Fatal("oc should normalize to opencode")
	}
	if NormalizeRole("产品") != "pm" || NormalizeRole("QA") != "qa" || NormalizeRole("研发") != "dev" {
		t.Fatal("role normalization failed")
	}
}

func TestRequireExactToolGrants(t *testing.T) {
	c := DefaultConfig()
	c.Bots = []BotConfig{{Name: "one", BotID: "fake", BotSecret: "fixture"}}
	for _, bad := range []string{"*", "server__tool", "read,write", ""} {
		c.ReadOnlyMCP = map[string]ReadOnlyServer{"gitnexus": {URL: "https://example.invalid", Tools: []string{bad}}}
		if c.ValidateForRun() == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	c.ReadOnlyMCP = map[string]ReadOnlyServer{"gitnexus": {URL: "https://example.invalid", Tools: []string{"query"}}}
	if err := c.ValidateForRun(); err != nil {
		t.Fatal(err)
	}
}

func TestBusinessProfileRestrictions(t *testing.T) {
	c := DefaultConfig()
	c.Bots = []BotConfig{{Name: "one", BotID: "fake", BotSecret: "fixture"}}
	for _, key := range []string{"WECOM_BOT_SECRET", "GITNEXUS_MCP_TOKEN"} {
		c.ReadOnlyMCP = map[string]ReadOnlyServer{"toolbox-sit1": {URL: "https://example.invalid", Tools: []string{"read"}, BearerEnv: key}}
		if c.ValidateForRun() == nil {
			t.Fatal("unauthorized credential source")
		}
	}
	c.ReadOnlyMCP = nil
	c.ReadOnlySkills = map[string]string{"../other": "untrusted"}
	if c.ValidateForRun() == nil {
		t.Fatal("skill path escaped")
	}
}

func TestTeamBearerIsolation(t *testing.T) {
	if !AllowedBearer("search_team", "SEARCH_TEAM_MCP_TOKEN") || AllowedBearer("search_team", "SEARCH_MCP_TOKEN") || AllowedBearer("search", "SEARCH_TEAM_MCP_TOKEN") {
		t.Fatal("GitNexus credential boundary")
	}
}

func TestGenericReadOnlyMCPAndScopedSelection(t *testing.T) {
	t.Setenv("LOGS_RO_MCP_TOKEN", "fixture-token")
	c := DefaultConfig()
	c.Bots = []BotConfig{{Name: "one", BotID: "fake", BotSecret: "fixture"}}
	c.ReadOnlyMCP = map[string]ReadOnlyServer{
		"logs-ro":      {URL: "http://127.0.0.1:9001/mcp", Tools: []string{"tail_logs"}, BearerEnv: "LOGS_RO_MCP_TOKEN"},
		"toolbox-sit1": {URL: "http://127.0.0.1:19081/mcp", Tools: []string{"redis-get"}, Scopes: []string{"sit1"}},
		"toolbox-sit6": {URL: "http://127.0.0.1:19085/mcp", Tools: []string{"redis-get"}, Scopes: []string{"sit6", "开发环境"}},
	}
	if err := c.ValidateForRun(); err != nil {
		t.Fatalf("custom read-only MCP rejected: %v", err)
	}

	// Reject invalid server names containing "__"
	bad := DefaultConfig()
	bad.Bots = c.Bots
	bad.ReadOnlyMCP = map[string]ReadOnlyServer{
		"bad__name": {URL: "http://127.0.0.1:9001/mcp", Tools: []string{"read"}},
	}
	if bad.ValidateForRun() == nil {
		t.Fatal("accepted server name with double underscore")
	}

	// Boundary-aware scope matching: sit1 must not match sit10 or visit1.
	sel := c.SelectReadOnlyMCP("环境：visit1 / sit10", "普通代码问题")
	if _, ok := sel["logs-ro"]; !ok {
		t.Fatal("unscoped server missing")
	}
	if _, ok := sel["toolbox-sit1"]; ok {
		t.Fatal("sit1 falsely matched sit10/visit1")
	}
	if _, ok := sel["toolbox-sit6"]; ok {
		t.Fatal("sit6 unexpectedly matched")
	}

	sel2 := c.SelectReadOnlyMCP("", "查sit1的缓存以及开发环境表名")
	if _, ok := sel2["toolbox-sit1"]; !ok {
		t.Fatal("sit1 failed to match Chinese-bounded text")
	}
	if _, ok := sel2["toolbox-sit6"]; !ok {
		t.Fatal("开发环境 failed to match")
	}
}

func TestValidateHealthAddr(t *testing.T) {
	newCfg := func(addr string) *Config {
		c := DefaultConfig()
		c.Bots = []BotConfig{{Name: "one", BotID: "fake", BotSecret: "fixture"}}
		c.Observability.HealthAddr = addr
		return c
	}

	for _, okAddr := range []string{
		"",
		"off",
		"OFF",
		"  off  ",
		"127.0.0.1:18900",
		"127.0.0.1:0",
		"localhost:18900",
		"[::1]:18900",
	} {
		if err := newCfg(okAddr).ValidateForRun(); err != nil {
			t.Errorf("expected valid health_addr %q to pass, got %v", okAddr, err)
		}
	}

	for _, badAddr := range []string{
		"0.0.0.0:18900",
		"[::]:18900",
		":18900",
		"192.168.1.10:18900",
		"example.com:18900",
		"127.0.0.1",
		"127.0.0.1:",
		"::1:18900",
		"not-a-host-port",
	} {
		if err := newCfg(badAddr).ValidateForRun(); err == nil {
			t.Errorf("expected invalid/non-loopback health_addr %q to be rejected", badAddr)
		}
	}
}
