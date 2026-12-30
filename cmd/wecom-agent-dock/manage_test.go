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
	for _, name := range []string{"status.txt", "bot.log"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("level=ERROR msg=private-data\n[private-bot] reconnecting  企微订阅被拒绝\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got = recentDiagnostics(dir)
	if strings.Contains(got, "private") || !strings.Contains(got, "订阅被拒绝") || !strings.Contains(got, "错误 1") {
		t.Fatal(got)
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
