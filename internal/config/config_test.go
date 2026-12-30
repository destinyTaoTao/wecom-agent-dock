package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIndependentTurnTimeoutDefaults(t *testing.T) {
	for _, tc := range []struct {
		raw         string
		queue, turn int
	}{
		{"{}", 600, 1800},
		{"concurrency: {queue_timeout_seconds: 0, turn_timeout_seconds: 0}", 600, 1800},
		{"concurrency: {turn_timeout_seconds: 600}", 600, 600},
		{"concurrency: {turn_timeout_seconds: 4500}", 600, 4500},
		{"concurrency: {queue_timeout_seconds: 80}", 80, 1800},
		{"concurrency: {queue_timeout_seconds: 100, turn_timeout_seconds: 300}", 100, 300},
	} {
		cfg, err := Parse([]byte(tc.raw))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Concurrency.QueueTimeoutSeconds != tc.queue || cfg.Concurrency.TurnTimeoutSeconds != tc.turn {
			t.Fatalf("wrong timeouts for %q: %+v", tc.raw, cfg.Concurrency)
		}
	}
}

func TestSessionRotationIsOptIn(t *testing.T) {
	for _, tc := range []struct {
		raw         string
		idle, turns int
	}{
		{"{}", 0, 0},
		{"sync: {ttl_minutes: 5}", 0, 0},
		{"sync: {session_idle_minutes: 0, session_max_turns: 0}", 0, 0},
		{"sync: {session_idle_minutes: 30}", 30, 0},
		{"sync: {session_max_turns: 8}", 0, 8},
		{"sync: {session_idle_minutes: 120, session_max_turns: 20}", 120, 20},
	} {
		cfg, err := Parse([]byte(tc.raw))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Sync.SessionIdleMinutes != tc.idle || cfg.Sync.SessionMaxTurns != tc.turns || cfg.Sync.CleanupSessionDays != 14 {
			t.Errorf("wrong session settings for %q: %+v", tc.raw, cfg.Sync)
		}
	}
}

func TestNegativeTimeoutRejectedAfterDefaults(t *testing.T) {
	for _, field := range []string{"queue_timeout_seconds", "turn_timeout_seconds"} {
		cfg, err := Parse([]byte("concurrency: {" + field + ": -1}"))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Bots = []BotConfig{{Name: "one", BotID: "fake", BotSecret: "fixture"}}
		if err := cfg.ValidateForRun(); err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("negative %s did not fail validation: %v", field, err)
		}
	}
}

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

func TestAdminTakeoverSkillTiersAndDropEnvConfig(t *testing.T) {
	// Defaults from DefaultConfig & Parse when fields are omitted.
	yamlMinimal := `
bots:
  - name: main
    bot_id: "b1"
    bot_secret: "s1"
`
	cfg, err := Parse([]byte(yamlMinimal))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if err := cfg.ValidateForRun(); err != nil {
		t.Fatalf("ValidateForRun failed: %v", err)
	}
	if cfg.AdminGroupTakeover {
		t.Fatal("admin_group_takeover must default to false")
	}
	if cfg.AdminTakeoverMaxMinutes != DefaultAdminTakeoverMaxMinutes {
		t.Fatalf("expected default admin_takeover_max_minutes=%d, got %d", DefaultAdminTakeoverMaxMinutes, cfg.AdminTakeoverMaxMinutes)
	}
	if cfg.Agents.Claude.AdminInjectReadOnlyMCP {
		t.Fatal("agents.claude.admin_inject_read_only_mcp must default to false")
	}

	// Explicit YAML parsing for all new fields.
	yamlFull := `
admin_group_takeover: true
admin_takeover_max_minutes: 30
privileged_skills:
  - "ops-git-*"
  - "ops-release-upgrade"
delegable_skills:
  - "ops-ci-deploy"
  - "ops-config-*"
trusted_drop_env_vars:
  - "CORP_INTERNAL_SECRET"
  - "_EXTRA_TOKEN_2"
agents:
  claude:
    admin_inject_read_only_mcp: true
bots:
  - name: main
    bot_id: "b1"
    bot_secret: "s1"
`
	cfgFull, err := Parse([]byte(yamlFull))
	if err != nil {
		t.Fatalf("Parse full failed: %v", err)
	}
	if err := cfgFull.ValidateForRun(); err != nil {
		t.Fatalf("ValidateForRun full failed: %v", err)
	}
	if !cfgFull.AdminGroupTakeover || cfgFull.AdminTakeoverMaxMinutes != 30 || !cfgFull.Agents.Claude.AdminInjectReadOnlyMCP {
		t.Fatalf("unexpected parsed takeover/claude fields: %+v", cfgFull)
	}
	if len(cfgFull.PrivilegedSkills) != 2 || len(cfgFull.DelegableSkills) != 2 || len(cfgFull.TrustedDropEnvVars) != 2 {
		t.Fatalf("unexpected skill/drop slices: priv=%v deleg=%v drop=%v", cfgFull.PrivilegedSkills, cfgFull.DelegableSkills, cfgFull.TrustedDropEnvVars)
	}

	// AdminTakeoverMaxMinutes range validation (1..60).
	for _, badMin := range []int{-5, 0, 61, 120} {
		c := DefaultConfig()
		c.Bots = []BotConfig{{Name: "one", BotID: "b1", BotSecret: "s1"}}
		c.AdminTakeoverMaxMinutes = badMin
		if c.ValidateForRun() == nil {
			t.Errorf("expected admin_takeover_max_minutes=%d to be rejected", badMin)
		}
	}
	for _, okMin := range []int{1, 15, 60} {
		c := DefaultConfig()
		c.Bots = []BotConfig{{Name: "one", BotID: "b1", BotSecret: "s1"}}
		c.AdminTakeoverMaxMinutes = okMin
		if err := c.ValidateForRun(); err != nil {
			t.Errorf("expected admin_takeover_max_minutes=%d to pass, got %v", okMin, err)
		}
	}

	// PrivilegedSkills & DelegableSkills pattern validation.
	for _, badPat := range []string{"", " ", "*", "**", "a**", "a*b", "*foo", "a/b", `a\b`, "../x", "a..b", ".hidden", ".hidden*", "-flag", "foo bar", " foo", "foo ", "foo?", "foo[0]"} {
		if ValidSkillPattern(badPat) {
			t.Errorf("ValidSkillPattern(%q) = true, want false", badPat)
		}
		c1 := DefaultConfig()
		c1.Bots = []BotConfig{{Name: "one", BotID: "b1", BotSecret: "s1"}}
		c1.PrivilegedSkills = []string{badPat}
		if c1.ValidateForRun() == nil {
			t.Errorf("ValidateForRun accepted invalid privileged_skills pattern %q", badPat)
		}
		c2 := DefaultConfig()
		c2.Bots = []BotConfig{{Name: "one", BotID: "b1", BotSecret: "s1"}}
		c2.DelegableSkills = []string{badPat}
		if c2.ValidateForRun() == nil {
			t.Errorf("ValidateForRun accepted invalid delegable_skills pattern %q", badPat)
		}
	}

	// TrustedDropEnvVars validation.
	for _, badEnv := range []string{"", " ", "1ABC", "FOO=BAR", "FOO-BAR", "*TOKEN*", "${SECRET}", " FOO", "FOO ", "FOO.BAR"} {
		if ValidEnvVarName(badEnv) {
			t.Errorf("ValidEnvVarName(%q) = true, want false", badEnv)
		}
		c := DefaultConfig()
		c.Bots = []BotConfig{{Name: "one", BotID: "b1", BotSecret: "s1"}}
		c.TrustedDropEnvVars = []string{badEnv}
		if c.ValidateForRun() == nil {
			t.Errorf("ValidateForRun accepted invalid trusted_drop_env_vars %q", badEnv)
		}
	}
	for _, okEnv := range []string{"A", "_PRIVATE", "CORP_SECRET_1", "lower_var"} {
		if !ValidEnvVarName(okEnv) {
			t.Errorf("ValidEnvVarName(%q) = false, want true", okEnv)
		}
	}
}

func TestMatchSkillPattern(t *testing.T) {
	patterns := []string{"ops-git-*", "ops-ci-deploy", "k8s.io_ops*", "Tool.V2"}
	cases := []struct {
		name string
		pats []string
		want bool
	}{
		{"ops-git-push", patterns, true},
		{"OPS-GIT-COMMIT-PUSH", patterns, true},
		{"ops-git-", patterns, true},
		{"ops-git", patterns, false},
		{"ops-ci-deploy", patterns, true},
		{"OPS-CI-DEPLOY", patterns, true},
		{"ops-ci-deploy-extra", patterns, false},
		{"k8s.io_ops-apply", patterns, true},
		{"tool.v2", patterns, true},
		{"regular-logs-query", patterns, false},
		// Invalid patterns must never match even if passed unvalidated.
		{"anything", []string{"*"}, false},
		{"anything", []string{""}, false},
		{"anything", []string{"a/b*", "../anything"}, false},
		// Invalid skill names must never match.
		{"", patterns, false},
		{" ops-git-push", patterns, false},
		{".ops-git-push", patterns, false},
		{"ops-git-push/sub", patterns, false},
		{`ops-git-push\sub`, patterns, false},
		{"ops-git-..push", patterns, false},
		{"ops-git-*", patterns, false},
	}
	for _, tc := range cases {
		if got := MatchSkillPattern(tc.name, tc.pats); got != tc.want {
			t.Errorf("MatchSkillPattern(%q, %v) = %v, want %v", tc.name, tc.pats, got, tc.want)
		}
	}
}

func TestAmbiguousRepoAliasesRejected(t *testing.T) {
	c := DefaultConfig()
	c.Repos = map[string]string{"Orders": "one", "orders": "two"}
	if err := c.ValidateForRun(); err == nil || !strings.Contains(err.Error(), "unique local aliases") {
		t.Fatalf("ambiguous repository set: %v", err)
	}
}
