package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func botFixture(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")
	file := filepath.Join(dir, "primary.yaml")
	t.Setenv("DOCK_TEST_ADMIN", "private-owner")
	raw := fmt.Sprintf("\ufeffbots: # bots\r\n  - credentials_file: primary.yaml # keep this\r\n    name: main\r\n    allow_from: [user]\r\n# shared\r\nadmins: ['${DOCK_TEST_ADMIN}'] # team\r\ndata_dir: %q\r\n", dir)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("bot_id: fake-old-id\nbot_secret: fake-old-secret # keep secret comment\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return path, file
}

func botRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func manageFixture(t *testing.T, path string, answers ...string) *config.Config {
	t.Helper()
	w, out := newTestWizard(t, wizardLines(answers...))
	if err := w.manageBots(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.ValidateForRun() != nil {
		t.Fatal("edited configuration did not reload")
	}
	raw := string(botRead(t, path))
	for _, marker := range []string{"fake-old-id", "fake-old-secret", "fake-new-id", "fake-new-secret", "private-owner"} {
		if strings.Contains(raw+out.String(), marker) {
			t.Fatal("exposed secret or expanded variable")
		}
	}
	for _, marker := range []string{"\ufeffbots:", "# bots", "# keep this", "# shared", "# team", "${DOCK_TEST_ADMIN}"} {
		if !strings.Contains(raw, marker) {
			t.Fatalf("lost %s", marker)
		}
	}
	if strings.Contains(strings.ReplaceAll(raw, "\r\n", ""), "\n") || !slices.Equal(cfg.Bots[0].AllowFrom, []string{"user"}) {
		t.Fatal("line endings or access policy changed")
	}
	return cfg
}

func TestBotSettingsLifecycle(t *testing.T) {
	path, file := botFixture(t)
	cfg := manageFixture(t, path, "1", "研发 #1", "y")
	if cfg.Bots[0].Name != "研发 #1" {
		t.Fatal("failed to rename bot")
	}
	before := botRead(t, path)
	cfg = manageFixture(t, path, "2", "", "fake-new-id", "fake-new-secret", "y")
	if cfg.Bots[0].BotID != "fake-new-id" || cfg.Bots[0].BotSecret != "fake-new-secret" || !bytes.Equal(before, botRead(t, path)) ||
		!bytes.Contains(botRead(t, file), []byte("# keep secret comment")) {
		t.Fatal("credential replacement did not preserve file references or comments")
	}
	cfg = manageFixture(t, path, "3", "研发 #1", "second", "fake-old-id", "fake-old-secret", "y")
	if len(cfg.Bots) != 2 || cfg.Bots[1].Name != "second" || cfg.Bots[1].BotID != "fake-old-id" || cfg.Bots[1].BotSecret != "fake-old-secret" {
		t.Fatal("second bot configuration incorrect")
	}
	second := cfg.Bots[1].CredentialsFile
	cfg = manageFixture(t, path, "6", "7", "2", "y")
	if len(cfg.Bots) != 1 || cfg.Bots[0].BotID != "fake-new-id" || len(botRead(t, second)) == 0 {
		t.Fatal("removed wrong bot or erased independent credentials")
	}
	cfg = manageFixture(t, path, "4", "not valid", "@nickname", "new-user", "y")
	if !slices.Equal(cfg.Admins, []string{"private-owner", "new-user"}) {
		t.Fatal("wrong admins after adding a user")
	}
	cfg = manageFixture(t, path, "5", "new-user", "y")
	if !slices.Equal(cfg.Admins, []string{"private-owner"}) {
		t.Fatal("wrong admins after removal")
	}
}

func TestBotSettingsNullAdmins(t *testing.T) {
	t.Setenv("DOCK_TEST_SECRET", "private-fixture-secret")
	const prefix = "\ufeffbots:\r\n  - bot_id: example\r\n    bot_secret: '${DOCK_TEST_SECRET}'\r\n# static admins\r\n"
	const suffix = "\r\n  # keep this note\r\ndefault_role: qa\r\n"
	for _, tc := range []struct{ line, header string }{
		{"admins:", "admins:"},
		{"admins: # optional", "admins: # optional"},
		{"admins: null # optional", "admins: # optional"},
		{"admins: ~ # optional", "admins: # optional"},
	} {
		t.Run(tc.line, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			before := []byte(prefix + tc.line + suffix)
			if err := os.WriteFile(path, before, 0600); err != nil {
				t.Fatal(err)
			}
			w, out := newTestWizard(t, wizardLines("4", "operator", "n"))
			if err := w.manageBots(path); err == nil || !strings.Contains(out.String(), "确认保存") || !bytes.Equal(before, botRead(t, path)) {
				t.Fatal("cancel should leave the original null value untouched")
			}
			w, out = newTestWizard(t, wizardLines("4", "operator", "y"))
			if err := w.manageBots(path); err != nil {
				t.Fatal(err)
			}
			if string(botRead(t, path)) != prefix+tc.header+"\r\n  - operator"+suffix || strings.Contains(out.String(), "private-fixture-secret") {
				t.Fatal("admin edit changed comments, indentation, credentials or unrelated settings")
			}
			cfg, err := config.Load(path)
			if err != nil || !slices.Equal(cfg.Admins, []string{"operator"}) || cfg.Bots[0].BotSecret != "private-fixture-secret" {
				t.Fatal("saved admins or referenced credential did not reload")
			}
			w, _ = newTestWizard(t, wizardLines("5", "operator", "y"))
			if err := w.manageBots(path); err != nil {
				t.Fatal(err)
			}
			empty := strings.Replace(tc.header, "admins:", "admins: []", 1)
			if string(botRead(t, path)) != prefix+empty+suffix {
				t.Fatal("removing the last admin changed comments or unrelated settings")
			}
		})
	}
}

func TestBotSettingsNullHandlingIsSpecificToAdmins(t *testing.T) {
	for _, line := range []string{"admins: 'null'", "admins: \"~\"", "admins: ''", "admins: false", "admins: {}", "admins: &empty null", "bots:", "bots: null", "bots: ~"} {
		key, _, _ := strings.Cut(line, ":")
		if _, err := readBotSection([]byte(line+"\n"), key); !errors.Is(err, errEditYAML) {
			t.Errorf("accepted unsupported list %s", line)
		}
	}
}

func TestBotSettingsNoWritesOnFailure(t *testing.T) {
	for _, input := range [][]string{
		{"6", "y"}, {"1", "name", "n"}, {"2", "fake-new-id", "fake-new-secret", "n"},
		{"3", "second", "fake-new-id", "fake-new-secret", "n"}, {"3", "second", "fake-old-id", "fake-new-secret", "y"},
		{"4", "private-owner", "y"}, {"5", "private-owner", "y"}, {"5", "missing", "y"},
	} {
		t.Run("op"+input[0], func(t *testing.T) {
			path, file := botFixture(t)
			before, creds := botRead(t, path), botRead(t, file)
			w, _ := newTestWizard(t, wizardLines(input...))
			if err := w.manageBots(path); err == nil || !bytes.Equal(before, botRead(t, path)) || !bytes.Equal(creds, botRead(t, file)) {
				t.Fatal("unsafe edit accepted or original files modified")
			}
			if dirs, err := os.ReadDir(filepath.Join(filepath.Dir(path), "secrets")); len(dirs) > 0 || err != nil && !os.IsNotExist(err) {
				t.Fatal("orphan credentials on failed addition")
			}
		})
	}
}

func TestBotSettingsConcurrentEdit(t *testing.T) {
	for _, target := range []string{"config", "credentials"} {
		t.Run(target, func(t *testing.T) {
			path, file := botFixture(t)
			configBytes, creds := botRead(t, path), botRead(t, file)
			w, _ := newTestWizard(t, wizardLines("2", "fake-new-id", "fake-new-secret", "y"))
			w.secret = func() (string, error) {
				w.secret = w.line
				changed := file
				if target == "config" {
					changed = path
				}
				if err := os.WriteFile(changed, []byte("# other writer"), 0600); err != nil {
					t.Fatal(err)
				}
				return w.line()
			}
			if !errors.Is(w.manageBots(path), errEditChanged) {
				t.Fatal("missed concurrent modification")
			}
			if target == "config" {
				configBytes = []byte("# other writer")
			} else {
				creds = []byte("# other writer")
			}
			if !bytes.Equal(configBytes, botRead(t, path)) || !bytes.Equal(creds, botRead(t, file)) {
				t.Fatal("overwrote a simultaneous edit")
			}
		})
	}
}

func TestBotSettingsCredentialSource(t *testing.T) {
	for _, secret := range []string{"fake-old-secret", "${DOCK_TEST_SECRET}"} {
		t.Setenv("DOCK_TEST_SECRET", "fake-old-secret")
		path := filepath.Join(t.TempDir(), "config.yaml")
		before := []byte("bots:\n  - bot_id: fake-old-id\n    bot_secret: " + secret)
		if err := os.WriteFile(path, before, 0600); err != nil {
			t.Fatal(err)
		}
		w, out := newTestWizard(t, wizardLines("2"))
		w.secret = func() (string, error) { t.Fatal("prompted for unsupported source"); return "", nil }
		err := w.manageBots(path)
		if err == nil || strings.Contains(out.String()+err.Error(), "fake-old") || !bytes.Equal(before, botRead(t, path)) {
			t.Fatal("unsafe change to inline credential source")
		}
		cfg := func(args ...string) *config.Config {
			w, _ := newTestWizard(t, wizardLines(args...))
			if err := w.manageBots(path); err != nil {
				t.Fatal(err)
			}
			c, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			return c
		}
		if cfg("4", "user", "y").Admins[0] != "user" || len(cfg("5", "user", "y").Admins) != 0 || cfg("1", "new name", "y").Bots[0].Name != "new name" {
			t.Fatal("failed handling of absent admins or name")
		}
		if !bytes.Contains(botRead(t, path), []byte(secret)) {
			t.Fatal("credential source changed")
		}
	}
}

func TestBotSettingsEntryPoints(t *testing.T) {
	path, _ := botFixture(t)
	var out bytes.Buffer
	if code := cmdBots([]string{"-config", path}, strings.NewReader(wizardLines("1", "renamed", "yes")), &out); code != 0 {
		t.Fatal("bots command failed")
	}
	if code := cmdSettings([]string{"configure", "-config", path}, strings.NewReader(wizardLines("11", "4", "admin2", "yes")), &out); code != 0 {
		t.Fatal("configure did not open bot management")
	}
	if !strings.Contains(out.String(), "allow_from") || !strings.Contains(out.String(), "企微后台") {
		t.Fatal("missing UserID fallback for users blocked by the bot allowlist")
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.Bots[0].Name != "renamed" || !slices.Equal(cfg.Admins, []string{"private-owner", "admin2"}) {
		t.Fatal("CLI did not save the requested configuration")
	}
	if cmdBots([]string{"--fake-sensitive-flag"}, strings.NewReader(""), &out) != 2 {
		t.Fatal("unexpected flag accepted")
	}
	for _, private := range []string{"fake-sensitive-flag", "fake-old-id", "fake-old-secret", "private-owner", "admin2"} {
		if strings.Contains(out.String(), private) {
			t.Fatal("entry point echoed sensitive values")
		}
	}
}

func TestBotSettingsAdminPreviewAndBack(t *testing.T) {
	path, file := botFixture(t)
	before := bytes.Replace(botRead(t, path), []byte("# shared"), []byte(
		"  - name: wildcard\r\n    allow_from: ['*']\r\n    bot_id: second-id\r\n    bot_secret: second-token\r\n"+
			"  - name: open\r\n    bot_id: third-id\r\n    bot_secret: third-token\r\n# shared"), 1)
	if err := os.WriteFile(path, before, 0600); err != nil {
		t.Fatal(err)
	}
	creds := botRead(t, file)
	w, out := newTestWizard(t, wizardLines("4", "preview-only", "back", "user", "y"))
	if err := w.manageBots(path); err != nil {
		t.Fatal(err)
	}
	first, last, ok := strings.Cut(out.String(), "确认保存")
	if !ok || !strings.Contains(first, "准入 2/3") || !strings.Contains(first, "#1 受 allow_from 限制") ||
		!strings.Contains(first, "#2 可用") || !strings.Contains(first, "#3 可用") || !strings.Contains(last, "准入 3/3") {
		t.Fatal("preview should reflect the selected user and each bot before consent")
	}
	cfg, err := config.Load(path)
	if err != nil || !slices.Equal(cfg.Admins, []string{"private-owner", "user"}) || !slices.Equal(cfg.Bots[0].AllowFrom, []string{"user"}) ||
		!bytes.Equal(creds, botRead(t, file)) || strings.Contains(out.String(), "preview-only") || strings.Contains(out.String(), "second-token") {
		t.Fatal("admin retry exposed data, changed credentials or expanded access")
	}
}

func TestBotSettingsAdminNoAdmission(t *testing.T) {
	path, _ := botFixture(t)
	before := botRead(t, path)
	w, out := newTestWizard(t, wizardLines("4", "private-user", "n"))
	if err := w.manageBots(path); err == nil || !bytes.Equal(before, botRead(t, path)) {
		t.Fatal("cancelled admin change was applied")
	}
	s, _, _ := strings.Cut(out.String(), "确认保存")
	if !strings.Contains(s, "准入 0/1") || !strings.Contains(s, "无法通过任何机器人") || strings.Contains(s, "private-user") {
		t.Fatal("missing actionable warning before saving an unreachable administrator")
	}
}

func TestBotSettingsCredentialBackKeepsDraftUntilIDChanges(t *testing.T) {
	path, _ := botFixture(t)
	cfg := manageFixture(t, path, "3", "second", "fake-new-id", "draft-secret", "back", "", "", "fake-new-secret", "y")
	if len(cfg.Bots) != 2 || cfg.Bots[1].BotID != "fake-new-id" || cfg.Bots[1].BotSecret != "fake-new-secret" || cfg.Bots[1].Name != "second" {
		t.Fatal("addition lost the draft or published an unconfirmed bot")
	}
	if dirs, err := os.ReadDir(filepath.Join(filepath.Dir(path), "secrets")); err != nil || len(dirs) != 1 {
		t.Fatal("created extra files while returning to the draft")
	}
	old := botRead(t, cfg.Bots[1].CredentialsFile)
	w, out := newTestWizard(t, wizardLines("2", "2", "draft-id", "draft-secret", "back", "replacement", "", "new-secret", "n"))
	if err := w.manageBots(path); err == nil || !strings.Contains(out.String(), "Bot Secret 不能为空") ||
		strings.Contains(out.String(), "draft-") || !bytes.Equal(old, botRead(t, cfg.Bots[1].CredentialsFile)) {
		t.Fatal("rotation reused a secret after an identity change or persisted a cancelled draft")
	}
}

func TestBotSettingsMixedLines(t *testing.T) {
	path, _ := botFixture(t)
	raw := append(botRead(t, path), []byte("# extra line\n")...)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	w, _ := newTestWizard(t, wizardLines("2"))
	if !errors.Is(w.manageBots(path), errMixedLineEndings) || !bytes.Equal(raw, botRead(t, path)) {
		t.Fatal("mixed line endings require an actionable error without modifying configuration")
	}
}

func TestBotSettingsRejectSharedCredential(t *testing.T) {
	for _, tc := range []string{"hardlink", "shared", "locked"} {
		t.Run(tc, func(t *testing.T) {
			path, file := botFixture(t)
			raw := botRead(t, path)
			switch tc {
			case "hardlink":
				if err := os.Link(file, filepath.Join(filepath.Dir(file), "link.yaml")); err != nil {
					t.Fatal(err)
				}
			case "shared":
				raw = bytes.Replace(raw, []byte("# shared"), []byte("  - name: other\r\n    credentials_file: ./primary.yaml\r\n# shared"), 1)
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			case "locked":
				if err := os.WriteFile(path+".edit-lock", nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			creds := botRead(t, file)
			input := []string{"2"}
			if tc == "shared" {
				input = append(input, "1")
			}
			w, _ := newTestWizard(t, wizardLines(append(input, "fake-new-id", "fake-new-secret", "y")...))
			if err := w.manageBots(path); err == nil || !bytes.Equal(raw, botRead(t, path)) || !bytes.Equal(creds, botRead(t, file)) {
				t.Fatal("replaced credentials with an ambiguous owner or pending writer")
			}
		})
	}
}

func TestBotSettingsAdditionKeepsDataVariableAndNeedsConsent(t *testing.T) {
	path, _ := botFixture(t)
	dir := filepath.Dir(path)
	t.Setenv("DOCK_BOT_DATA", dir)
	raw := botRead(t, path)
	raw = append(raw[:bytes.Index(raw, []byte("data_dir:"))], []byte("data_dir: '${DOCK_BOT_DATA}'\r\ngroup_mode: native-full\r\n")...)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	w, _ := newTestWizard(t, wizardLines("3", "second", "fake-new-id", "fake-new-secret", "y"))
	if err := w.manageBots(path); err == nil || !bytes.Equal(raw, botRead(t, path)) {
		t.Fatal("new native-full bot did not require explicit consent")
	}
	cfg := manageFixture(t, path, "3", "second", "fake-new-id", "fake-new-secret", "native-full")
	if len(cfg.Bots) != 2 || cfg.Bots[1].BotID != "fake-new-id" || bytes.Count(botRead(t, path), []byte("${DOCK_BOT_DATA}")) != 2 {
		t.Fatal("new credential reference must preserve the original environment placeholder")
	}
	cfg = manageFixture(t, path, "2", "2", "000123", "#sample:not-a-secret", "native-full")
	if cfg.Bots[1].BotID != "000123" || cfg.Bots[1].BotSecret != "#sample:not-a-secret" {
		t.Fatal("credential scalar changed on YAML round-trip")
	}
}

func TestBotSettingsRotationConfirmsNewIdentityOnly(t *testing.T) {
	for _, tc := range []struct{ policy, word string }{
		{"group_mode: native", "native"},
		{"group_mode: native-full", "native-full"},
		{"dm_policy: open", "open"},
	} {
		t.Run(tc.word, func(t *testing.T) {
			path, file := botFixture(t)
			raw := append(botRead(t, path), []byte(tc.policy+"\r\n")...)
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			cfg := manageFixture(t, path, "2", "fake-old-id", "fake-new-secret", "y")
			if cfg.Bots[0].BotID != "fake-old-id" || cfg.Bots[0].BotSecret != "fake-new-secret" {
				t.Fatal("same-ID secret rotation failed")
			}
			old := botRead(t, file)
			w, out := newTestWizard(t, wizardLines("2", "fake-new-id", "fake-old-secret", "y"))
			if err := w.manageBots(path); err == nil || !bytes.Equal(old, botRead(t, file)) || !bytes.Equal(raw, botRead(t, path)) {
				t.Fatal("new identity inherited permissions without explicit consent")
			}
			for _, marker := range []string{"输入 " + tc.word, "群数据", "管理员", "allow_from", "独立实例"} {
				if !strings.Contains(out.String(), marker) {
					t.Fatal("missing identity change warning", marker)
				}
			}
			cfg = manageFixture(t, path, "2", "fake-new-id", "fake-old-secret", tc.word)
			if cfg.Bots[0].BotID != "fake-new-id" || !bytes.Equal(raw, botRead(t, path)) {
				t.Fatal("confirmed identity replacement failed")
			}
		})
	}
}
