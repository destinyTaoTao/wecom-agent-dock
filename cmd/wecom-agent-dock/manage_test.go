package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestManageStatusBindsConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := config.DefaultConfig()
	cfg.DataDir = dir
	cfg.Bots = []config.BotConfig{{Name: "private-b"}, {Name: "private-a"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			t.Error("unexpected request")
		}
		fmt.Fprintf(w, `{"instance":%q,"bots":{"private-a":true,"private-b":false},"group_mode":"native-full","default_agent":"codex","scheduler":{"active_global":1,"queued_global":2}}`, instanceID(path, dir))
	}))
	defer srv.Close()
	cfg.Observability.HealthAddr = strings.TrimPrefix(srv.URL, "http://")
	got := managementStatus(path, cfg)
	if !strings.Contains(got, "1/2") || !strings.Contains(got, "排队 2") || strings.Contains(got, "private-") {
		t.Fatal(got)
	}
	if !strings.Contains(got, "#1 未连接") || !strings.Contains(got, "#2 在线") {
		t.Fatalf("missing per-bot status in configuration order: %s", got)
	}
	if strings.Contains(managementStatus(path+".other", cfg), "1/2") {
		t.Fatal("accepted another local instance")
	}
	cfg.Observability.HealthAddr = "example.invalid:80"
	if !strings.Contains(managementStatus(path, cfg), "未确认") {
		t.Fatal("unexpected endpoint")
	}
}

func TestManagementWarningsAndDiagnostics(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Access.WeComCLI = filepath.Join(dir, "nonexistent.exe")
	cfg.Bots = []config.BotConfig{{Name: "fixture", AllowFrom: []string{"static"}}, {AllowFrom: []string{"*"}}}
	cfg.Admins = []string{"static"}
	var out bytes.Buffer
	checkAdmission(&out, cfg, []string{"paired-sensitive"})
	got := out.String()
	if !strings.Contains(got, "wecom-cli") || !strings.Contains(got, "#1") || strings.Contains(got, "#2") || strings.Contains(got, "paired-sensitive") {
		t.Fatal(got)
	}
	cfg.DataDir = dir
	cfg.Bots = []config.BotConfig{{Name: "private-bot"}, {Name: "private-2"}, {Name: "new-bot"}}
	status := "2026-12-30 12:00:30\n" +
		"[\"private-2\"] connected  企微长连接订阅成功，可以收发消息。\n" +
		"[\"private-bot\"] reconnecting  企微订阅被拒绝（errcode=40013）。private-data\n" +
		"[\"stale\"] reconnecting  企微订阅被拒绝（errcode=501）。\n"
	if err := os.WriteFile(filepath.Join(dir, "status.txt"), []byte(status), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.Logging.File = filepath.Join(t.TempDir(), "private-log.txt")
	if err := os.WriteFile(cfg.Logging.File, []byte("level=ERROR msg=private-data\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got = recentDiagnostics(cfg)
	for _, want := range []string{"2026-12-30 12:00:30", "#1 企微订阅被拒绝（errcode=40013）", "#2 企微长连接订阅成功", "#3 未找到", "错误 1"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s: %s", want, got)
		}
	}
	if strings.Contains(got, "private") || strings.Contains(got, "501") {
		t.Fatal(got)
	}
	cfg.Logging.File = ""
	if configuredLogPath(cfg) != filepath.Join(dir, "bot.log") {
		t.Fatal("default log path")
	}
}

func TestManagementFocusedBotMenus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("bots: [{name: main, bot_id: fixture, bot_secret: test-secret}]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ choice, wrong, show, hide string }{
		{"4", "8", "2 更新凭据", "8 撤销配对"},
		{"5", "2", "8 撤销配对", "2 更新凭据"},
	} {
		w, out := newTestWizard(t, tc.wrong+"\n")
		err := w.botMenu(path, tc.choice)
		if err == nil || !strings.Contains(err.Error(), "当前菜单") || !strings.Contains(out.String(), tc.show) || strings.Contains(out.String(), tc.hide) {
			t.Fatalf("%s: %s %v", tc.choice, out.String(), err)
		}
	}
}

func TestManagementRestartRequiresChecks(t *testing.T) {
	for _, tc := range []struct{ answer, fail, want string }{
		{"n", "", ""},
		{"y", "check", "check"},
		{"y", "stop", "check stop"},
		{"y", "", "check stop start"},
	} {
		var calls []string
		run := func(action string) error {
			calls = append(calls, action)
			if action == tc.fail {
				return fmt.Errorf("failed")
			}
			return nil
		}
		err := managePower("3", tc.answer, run)
		if (err != nil) != (tc.fail != "") || strings.Join(calls, " ") != tc.want {
			t.Fatalf("got %v %v", calls, err)
		}
	}
}
