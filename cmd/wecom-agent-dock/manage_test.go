package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/observability"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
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

func TestManageShowsOnlyPendingActions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cred := filepath.Join(dir, "sample.yaml")
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(cred, "bot_id: demo-id\nbot_secret: old-secret\n")
	raw := "data_dir: " + filepath.ToSlash(dir) + "\nbots:\n  - name: main\n    credentials_file: sample.yaml\n"
	write(path, raw)
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	check := func(restart bool, want, avoid string) {
		t.Helper()
		live, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"instance": instanceID(path, dir), "bots": map[string]bool{"main": true},
				"loaded_files": loaded.LoadedFiles, "restart_required": restart,
			})
		}))
		defer s.Close()
		live.Observability.HealthAddr = strings.TrimPrefix(s.URL, "http://")
		got := managementStatus(path, live)
		if !strings.Contains(got, want) || strings.Contains(got, avoid) || strings.Contains(got, "secret") || strings.Contains(got, "vendor/") {
			t.Fatalf("incorrect action: %s", got)
		}
	}
	check(false, "在线 1/1", "待处理")
	write(path, raw+"agents:\n  codex:\n    model: vendor/other\n")
	check(false, "/reload", "需重启")
	loaded, err = config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	check(false, "在线 1/1", "待处理")
	check(true, "需重启", "/reload")
	write(cred, "bot_id: demo-id\nbot_secret: replacement-secret\n")
	check(false, "凭据文件", "/reload")
}

func TestManagementAdminCountsAreReadOnly(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	path := filepath.Join(cfg.DataDir, "bot.db")
	if !strings.Contains(managementAdmins(cfg), "未确认") {
		t.Fatal("missing database must not be reported as zero")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("dashboard created a database")
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !strings.Contains(managementAdmins(cfg), "/pair") {
		t.Fatal("missing pairing guidance")
	}
	cfg.Admins = []string{"private-id"}
	if err := db.SetKV(pairedAdminsKey, `["private-id2"]`); err != nil {
		t.Fatal(err)
	}
	if got := managementAdmins(cfg); got != "静态 1 人 · 配对 1 人" {
		t.Fatal("unexpected admin counts or disclosure")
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
		{"4", "8", "2 更新凭据", "4 撤销配对"},
		{"5", "8", "4 撤销配对", "2 更新凭据"},
	} {
		w, out := newTestWizard(t, tc.wrong+"\n\n")
		err := w.botMenu(path, tc.choice)
		if err != nil || !strings.Contains(out.String(), "当前菜单") || !strings.Contains(out.String(), "未修改配置。") || !strings.Contains(out.String(), tc.show) || strings.Contains(out.String(), tc.hide) {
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

func TestManagePowerTaskCountStates(t *testing.T) {
	t.Run("unknown_states_never_print_zero_zero", func(t *testing.T) {
		// 1. health_addr=off with instance lock held
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yaml")
		if err := os.WriteFile(path, []byte("data_dir: "+filepath.ToSlash(dir)+"\nadmins: [owner]\nobservability: {health_addr: off}\nbots: [{name: main}]\n"), 0600); err != nil {
			t.Fatal(err)
		}
		lock, err := observability.AcquireInstanceLock(filepath.Join(dir, "wecom-agent-dock.lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Release()

		for _, actionChoice := range []string{"2", "3", "afterSave2"} {
			called := false
			input := "\n"
			if actionChoice == "afterSave2" {
				input = "2\n\n\n"
			}
			w, out := newTestWizard(t, input)
			run := func(action, state string) error {
				called = true
				return nil
			}
			var runErr error
			if actionChoice == "afterSave2" {
				runErr = w.afterSave(path, loginEnabled, run)
			} else {
				runErr = w.power(path, actionChoice, loginEnabled, run)
			}
			if runErr != nil || called {
				t.Fatalf("%s: expected cancel on Enter without calling stop, err=%v called=%v", actionChoice, runErr, called)
			}
			if strings.Contains(out.String(), "当前执行 0，排队 0") || !strings.Contains(out.String(), "实例可能正在运行，暂时无法确认任务数。") {
				t.Fatalf("P2-07 VIOLATION [%s]: unexpected prompt for locked health_addr=off:\n%s", actionChoice, out.String())
			}
		}

		// 2. Instance mismatch & 3. Missing scheduler field & 4. Port timeout
		var mode string
		blockCh := make(chan struct{})
		defer close(blockCh)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch mode {
			case "mismatch":
				fmt.Fprintf(w, `{"instance":"foreign-id","bots":{"main":true},"scheduler":{"active_global":0,"queued_global":0}}`)
			case "empty_scheduler":
				fmt.Fprintf(w, `{"instance":%q,"bots":{"main":true},"scheduler":{}}`, instanceID(path, dir))
			case "partial_scheduler":
				fmt.Fprintf(w, `{"instance":%q,"bots":{"main":true},"scheduler":{"active_global":0}}`, instanceID(path, dir))
			case "missing_scheduler":
				fmt.Fprintf(w, `{"instance":%q,"bots":{"main":true}}`, instanceID(path, dir))
			case "timeout":
				select {
				case <-r.Context().Done():
				case <-blockCh:
				}
			case "zero_zero":
				fmt.Fprintf(w, `{"instance":%q,"bots":{"main":true},"scheduler":{"active_global":0,"queued_global":0}}`, instanceID(path, dir))
			case "two_three":
				fmt.Fprintf(w, `{"instance":%q,"bots":{"main":true},"scheduler":{"active_global":2,"queued_global":3}}`, instanceID(path, dir))
			}
		}))
		defer srv.Close()

		lock.Release()
		addr := strings.TrimPrefix(srv.URL, "http://")
		if err := os.WriteFile(path, []byte("data_dir: "+filepath.ToSlash(dir)+"\nadmins: [owner]\nobservability: {health_addr: "+addr+"}\nbots: [{name: main}]\n"), 0600); err != nil {
			t.Fatal(err)
		}

		origTimeout := statusHTTPTimeout
		statusHTTPTimeout = 100 * time.Millisecond
		t.Cleanup(func() { statusHTTPTimeout = origTimeout })

		for _, m := range []string{"mismatch", "missing_scheduler", "empty_scheduler", "partial_scheduler", "timeout"} {
			mode = m
			called := false
			w, out := newTestWizard(t, "\n")
			if err := w.power(path, "2", loginEnabled, func(string, string) error { called = true; return nil }); err != nil || called {
				t.Fatalf("%s: err=%v called=%v", m, err, called)
			}
			if strings.Contains(out.String(), "当前执行 0，排队 0") || !strings.Contains(out.String(), "实例可能正在运行，暂时无法确认任务数。") {
				t.Fatalf("P2-07 VIOLATION [%s]: unexpected prompt:\n%s", m, out.String())
			}
		}

		// 5. Real 0/0 & 6. Real 2/3
		for _, tc := range []struct {
			m    string
			want string
		}{
			{"zero_zero", "当前执行 0，排队 0。"},
			{"two_three", "当前执行 2，排队 3。"},
		} {
			mode = tc.m
			called := false
			w, out := newTestWizard(t, "\n")
			if err := w.power(path, "3", loginEnabled, func(string, string) error { called = true; return nil }); err != nil || called {
				t.Fatalf("%s: err=%v called=%v", tc.m, err, called)
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("[%s]: expected %q, got:\n%s", tc.m, tc.want, out.String())
			}
		}
	})
}
