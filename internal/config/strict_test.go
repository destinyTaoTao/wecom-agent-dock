package config

import (
	"strings"
	"testing"
)

func TestMisspelledPolicyDoesNotSilentlyDefault(t *testing.T) {
	for _, input := range []string{
		"group_mod: trusted",
		"group_mode: trused",
		"dm_policy: allow_list",
		"mention_mode: rarely",
		"bots: [{name: demo, allowed_from: [staff]}]",
		"agents: {claude: {use_model_setting: true}}",
		"concurrency: {max_globals: 2}",
		"read_only_mcp: {docs: {scope: [test]}}",
		"agents: {codex: {sandbox_mode: writ}}",
		"admins: [owner]\n---\nadmins: [someone]",
		"project_root: data\nproject_root: private-value",
		"work_only: private-value",
	} {
		if _, err := Parse([]byte(input)); err == nil || strings.Contains(err.Error(), "private-value") {
			t.Errorf("invalid config accepted or exposed: %s", strings.SplitN(input, ":", 2)[0])
		}
	}
}

func TestConnectionsRequireSecureTransportOutsideLoopback(t *testing.T) {
	c := DefaultConfig()
	c.Bots = []BotConfig{{Name: "one", BotID: "id", BotSecret: "fixture"}}
	for _, ws := range []string{"ws://example.invalid", "https://example.invalid", "wss://u:private-value@example.invalid", "wss://example.invalid?key=private-value", "wss://example.invalid/#private-value", "wss://localhost:99999", "ws://localhost.example.invalid"} {
		c.Bots[0].WSURL = ws
		if err := c.ValidateForRun(); err == nil || strings.Contains(err.Error(), "private-value") {
			t.Error("invalid ws_url accepted or echoed")
		}
	}
	for _, ws := range []string{"wss://example.invalid/path", "ws://127.0.0.1:8910", "ws://[::1]:8192"} {
		c.Bots[0].WSURL = ws
		if err := c.ValidateForRun(); err != nil {
			t.Error(err)
		}
	}
	for _, url := range []string{"http://example.invalid/mcp", "https://example.invalid/mcp#private-value", "https://example.invalid:0/mcp"} {
		c.ReadOnlyMCP = map[string]ReadOnlyServer{"docs": {URL: url, Tools: []string{"search"}}}
		if err := c.ValidateForRun(); err == nil || strings.Contains(err.Error(), "private-value") {
			t.Error("invalid mcp URL accepted or echoed")
		}
	}
}

func TestStrictFieldsFollowAliasesAndPreserveTypedEnv(t *testing.T) {
	t.Setenv("DOCK_LIMIT", "2")
	text := "concurrency:\n  max_global: ${DOCK_LIMIT}\nbots:\n  - &first {bot_id: a, bot_secret: dummy, allow_from: [member]}\n  - {<<: *first, bot_id: b}\n"
	c, err := Parse([]byte(text))
	if err != nil || c.Concurrency.MaxGlobal != 2 || len(c.Bots) != 2 || len(c.Bots[1].AllowFrom) != 1 {
		t.Fatalf("typed placeholders or merged fields lost: %v", err)
	}
	if _, err = Parse([]byte(strings.Replace(text, "allow_from", "unknown_private_value", 1))); err == nil || !strings.Contains(err.Error(), "4") || strings.Contains(err.Error(), "unknown_private_value") {
		t.Fatal("unknown setting needs a safe source location")
	}
}

func TestBackgroundCutoff(t *testing.T) {
	for _, n := range []int{0, 1, 300, 540, 541, -1} {
		c := DefaultConfig()
		c.Bots = []BotConfig{{BotID: "sample", BotSecret: "test"}}
		c.Concurrency.BackgroundAfterSeconds = n
		c.ApplyDefaults()
		if valid := c.ValidateForRun() == nil; valid != (n >= 0 && n <= 540) {
			t.Fatalf("cutoff %d: valid=%v", n, valid)
		}
		if n == 0 && c.Concurrency.BackgroundAfterSeconds != 300 {
			t.Fatal("default cutoff changed")
		}
	}
}
