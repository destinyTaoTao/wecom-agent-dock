package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLiteralEnvironmentValuesAndChildIsolation(t *testing.T) {
	const value = "sample\\path\" # keep\nadmins: [unintended]"
	t.Setenv("DOCK_SAMPLE_SECRET", value)
	t.Setenv("DOCK_SAMPLE_ID", "009")
	t.Setenv("DOCK_SAMPLE_WORK", "false")
	c, err := Parse([]byte(`bots:
  - name: sample
    bot_id: "${DOCK_SAMPLE_ID}"
    bot_secret: "${DOCK_SAMPLE_SECRET}"
work_only: ${DOCK_SAMPLE_WORK}
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Bots[0].BotID != "009" || c.Bots[0].BotSecret != value || len(c.Admins) != 0 || c.WorkOnlyEnabled() {
		t.Fatal("environment changed the YAML structure or scalar value")
	}
	if _, err := Parse([]byte("bots: []")); err != nil {
		t.Fatal(err)
	}
	child := FilterBotEnv([]string{"DOCK_SAMPLE_ID=x", "Dock_sample_secret=x", "WECOM_CLAUDE_BOT_ID=x", "wecom_bot_secret=x", "PATH=bin"})
	if len(child) != 1 || child[0] != "PATH=bin" {
		t.Fatal("bot credential variable inherited after config change")
	}
	_, err = Parse([]byte("concurrency: {max_global: '${DOCK_SAMPLE_SECRET}'}"))
	if err == nil || strings.Contains(err.Error(), "sample") {
		t.Fatal("invalid scalar was accepted or echoed")
	}
}

func TestCredentialFileRelativeToConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	base := "bots:\n  - name: local\n    credentials_file: pair.yaml\n"
	path := write("bot.yaml", base)
	write("pair.yaml", "bot_id: test-id\nbot_secret: 'example\\x # test'\n")
	cfg, err := Load(path)
	if err != nil || cfg.Bots[0].BotID != "test-id" || cfg.Bots[0].BotSecret != `example\x # test` {
		t.Fatal("failed credential file hydration")
	}
	write("bot.yaml", base+"    bot_secret: forbidden-inline\n")
	if _, err := Load(path); err == nil {
		t.Fatal("ambiguous credential sources")
	}
	write("bot.yaml", base)
	for _, bad := range []string{"", "bot_id: test-id", "bot_secret: [example]", "bot_id: test-id\nbot_secret: example\nextra: field", "bot_id: test-id\nbot_secret: example\n---\n{}"} {
		write("pair.yaml", bad)
		if _, err := Load(path); err == nil || strings.Contains(err.Error(), "example") {
			t.Fatal("invalid private file accepted or echoed")
		}
	}
}
