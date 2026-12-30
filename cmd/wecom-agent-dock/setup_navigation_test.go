package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

func TestSetupNavigationPreservesDraft(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	path := filepath.Join(home, "config.yaml")
	root, changedRoot := t.TempDir(), t.TempDir()
	w, out := newTestWizard(t, wizardLines(
		"restricted", "claude", "vendor/route", "high",
		"qa", "edit", "admin_only", "720", "back", "", "90", "12", root,
		"wecom-cli", "https://example.invalid/private-token", "Demo", "李示例", "demo-admin", "https://example.invalid/private-token", "sample-id",
		"back", "", "qyapi.weixin.qq.com/cgi-bin/webhook/send?key=private-token", "sample-secret",
		"1", "", "", "", "", // keep the already selected mode, engine and profile
		"2", "pm", "", "3", changedRoot,
		"back", "", "", "pair", "", "", "y",
	))
	w.hasWeComCLI = true
	if err := w.run(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.GroupMode != "restricted" || cfg.DefaultAgent != "claude" || cfg.Agents.Claude.Model != "vendor/route" ||
		cfg.Agents.Claude.Effort != "high" || cfg.DefaultRole != "pm" || cfg.Sync.TTLMinutes != 12 ||
		cfg.Concurrency.QueueTimeoutSeconds != 90 || cfg.Concurrency.TurnTimeoutSeconds != 720 || cfg.ProjectRoot != changedRoot ||
		cfg.Access.WeComCLI != "wecom-cli" || cfg.Bots[0].Name != "Demo" || cfg.Bots[0].BotID != "sample-id" ||
		cfg.Bots[0].BotSecret != "sample-secret" || len(cfg.Admins) != 0 {
		t.Fatal("previous fields or edits lost on review")
	}
	for _, want := range []string{"推荐留空", "昵称", "Webhook", path, cfg.Bots[0].CredentialsFile, "back", "回车保留", "/pair"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing setup hint %s", want)
		}
	}
	for _, hidden := range []string{"private-token", "sample-id", "sample-secret", "李示例", "demo-admin"} {
		if strings.Contains(out.String()+string(botRead(t, path)), hidden) {
			t.Fatal("echoed a credential, invalid field or discarded admin")
		}
	}
}

func TestBotSettingsStaticAdminRejectsDisplayNamesAndLinks(t *testing.T) {
	path, _ := botFixture(t)
	w, out := newTestWizard(t, wizardLines("4", "示例用户", "@example", "https://example.invalid/private-token", "valid-id", "y"))
	if err := w.manageBots(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil || len(cfg.Admins) != 2 || cfg.Admins[1] != "valid-id" ||
		strings.Count(out.String(), "无法确认身份") != 3 || strings.Contains(out.String(), "private-token") {
		t.Fatal("administrator identification must reject display names and URLs before confirmation")
	}
}

func TestSetupNavigationChangingIdentityClearsSecret(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	path := filepath.Join(t.TempDir(), "config.yaml")
	w, out := newTestWizard(t, wizardLines(
		"", "", "", "", "", "", t.TempDir(), "Demo", "admin1", "sample-id", "old-secret",
		"4", "", "", "replaced-id", "", "new-secret", "y",
	))
	if err := w.run(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.Bots[0].BotID != "replaced-id" || cfg.Bots[0].BotSecret != "new-secret" || cfg.Admins[0] != "admin1" ||
		cfg.GroupMode != "native-full" || !strings.Contains(out.String(), "重新填写") || strings.Contains(out.String(), "old-secret") {
		t.Fatal("changed ID must prompt for a new secret")
	}
}

func TestSetupNavigationCancelAfterBack(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	path := filepath.Join(t.TempDir(), "config.yaml")
	w, out := newTestWizard(t, wizardLines(
		"back", "restricted", "claude", "back", "opencode", "", "", "", t.TempDir(),
		"", "", "sample-id", "sample-secret", "1", "native-full", "claude", "", "", "n",
	))
	if err := w.run(path); err == nil || !strings.Contains(out.String(), "确认以 native-full 保存") {
		t.Fatal("expected a fresh confirmation after permission change")
	}
	for _, target := range []string{path, config.DefaultConfig().DataDir} {
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Fatal("cancelled edits were saved")
		}
	}
}

func TestConfigureSectionsAndBack(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	path, raw := editFixture(t)
	for section, marker := range map[string]string{"agent": "Agent 与模型", "access": "访问权限", "wecom": "企业微信"} {
		var out bytes.Buffer
		input := strings.NewReader(wizardLines("all", "2", "back", "9", "back", ""))
		if cmdSettings([]string{"configure", "-config", path, "-section", section}, input, &out) != 0 ||
			!strings.Contains(out.String(), marker) || !strings.Contains(out.String(), "常用设置") || !bytes.Equal(raw, botRead(t, path)) {
			t.Fatalf("wrong menu or unexpected save in %s", section)
		}
		if section == "access" {
			menu, _, _ := strings.Cut(out.String(), "输入 all")
			if !strings.Contains(menu, "2 项目目录") {
				t.Fatal("settings group hides the project root")
			}
		}
	}
	var out bytes.Buffer
	if cmdSettings([]string{"configure", "-section", "invalid", "-config", path}, strings.NewReader(""), &out) != 2 {
		t.Fatal("accepted unsupported configuration menu")
	}
}
