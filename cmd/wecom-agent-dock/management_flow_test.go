package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

func TestTrialRootSkipsAutomaticDiscovery(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	if err := os.MkdirAll(filepath.Join(home, "projects", "other", ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "config.yaml")
	for _, choice := range []string{"n", "y"} {
		w, out := newTestWizard(t, wizardLines("", "", "", "", "", "", "none", "Demo", "owner", "fixture", "fixture-secret", choice))
		err := w.run(path)
		if choice == "n" {
			files, _ := filepath.Glob(filepath.Join(home, "wecom-agent-trial-*"))
			if err == nil || len(files) != 0 {
				t.Fatal("cancel created a trial directory")
			}
			continue
		}
		if err != nil {
			t.Fatalf("setup: %v %s", err, out.String())
		}
		if !strings.Contains(out.String(), "索引 0 个 Git 项目") {
			t.Fatal("auto discovery ran")
		}
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.GroupMode != "native-full" || !filepath.IsAbs(cfg.ProjectRoot) {
		t.Fatalf("trial configuration: %v", err)
	}
	files, err := os.ReadDir(cfg.ProjectRoot)
	if err != nil || len(files) > 0 || filepath.Dir(cfg.ProjectRoot) != home {
		t.Fatal("not a clean trial directory")
	}
	w, _ := newTestWizard(t, "2\nnone\n\ny\n")
	w.section = "access"
	if err := w.settings(path, "configure", nil); err != nil {
		t.Fatal(err)
	}
	newCfg, err := config.Load(path)
	if err != nil || !filepath.IsAbs(newCfg.ProjectRoot) || newCfg.ProjectRoot == cfg.ProjectRoot {
		t.Fatal("expected separate persistent empty project root")
	}
}

func TestManageReadinessAndPower(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.yaml")
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		id := instanceID(path, home)
		if n == 1 {
			id = "other"
		}
		fmt.Fprintf(w, `{"instance":%q,"bots":{"main":true,"second":%t},"scheduler":{"active_global":1,"queued_global":3}}`, id, n != 2)
	}))
	defer srv.Close()
	raw := fmt.Sprintf("data_dir: %s\nadmins: [owner]\nobservability: {health_addr: %s}\nbots: [{name: main}, {name: second}]\n", filepath.ToSlash(home), strings.TrimPrefix(srv.URL, "http://"))
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadPolicy(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	s := waitForStartup(ctx, path, cfg, time.Millisecond)
	if !s.ready || attempts.Load() != 3 || !strings.Contains(s.summary, "2/2") {
		t.Fatalf("accepted wrong or unready instance: %v", s)
	}
	var calls []string
	run := func(action, state string) error {
		calls = append(calls, action)
		if state != loginEnabled {
			t.Fatal("unexpected foreground selection")
		}
		return nil
	}
	w, out := newTestWizard(t, "2\nn\n1\n2\ny\n")
	if err := w.power(path, "1", loginEnabled, run); err != nil || len(calls) != 0 {
		t.Fatal("unexpected duplicate start")
	}
	for _, want := range []string{"", "check", "check check stop start"} {
		if err := w.afterSave(path, loginEnabled, run); err != nil || strings.Join(calls, " ") != want {
			t.Fatalf("calls %v: %v", calls, err)
		}
	}
	if !strings.Contains(out.String(), "执行 1，排队 3") {
		t.Fatal("no current work count")
	}
}

func TestManageForegroundPairingPrompt(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.yaml")
	raw := "data_dir: " + filepath.ToSlash(home) + "\nobservability: {health_addr: off}\nbots: [{name: main}]\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var starts []string
	run := func(action, state string) error {
		if action != "start" {
			t.Fatal(action)
		}
		starts = append(starts, state)
		return nil
	}
	w, out := newTestWizard(t, "\ny\n")
	for _, want := range []int{0, 1} {
		if err := w.power(path, "1", loginEnabled, run); err != nil || len(starts) != want {
			t.Fatal(err)
		}
	}
	if starts[0] == loginEnabled || !strings.Contains(out.String(), "前台启动") {
		t.Fatal("would hide the pairing code")
	}
	db, err := store.Open(filepath.Join(home, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SetKV(pairedAdminsKey, `["owner"]`); err != nil {
		t.Fatal(err)
	}
	if err := w.power(path, "1", loginEnabled, run); err != nil || len(starts) != 2 || starts[1] != loginEnabled {
		t.Fatal("should resume existing background task")
	}
}

func TestManageListsPreserveYAMLAndAdmission(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	path := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("DOCK_TEST_TOKEN", "fixture-secret")
	raw := "admins: [owner]\r\nbots:\r\n  - name: main\r\n    bot_id: demo-id\r\n    bot_secret: '${DOCK_TEST_TOKEN}' # keep\r\n    allow_from: # restrict\r\n      - owner\r\n      - member\r\nallowed_dm_users: # dm\r\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	check := func(dm, admit []string) {
		t.Helper()
		c, e := config.Load(path)
		if e != nil || !slices.Equal(c.AllowedDMUsers, dm) || !slices.Equal(c.Bots[0].AllowFrom, admit) {
			t.Fatalf("wrong admission: %v", e)
		}
		got := botRead(t, path)
		if !bytes.Contains(got, []byte("# restrict")) || !bytes.Contains(got, []byte("# keep")) || !bytes.Contains(got, []byte("# dm")) || bytes.Contains(got, []byte("fixture-secret")) || !bytes.Contains(got, []byte("${DOCK_TEST_TOKEN}")) || bytes.Contains(bytes.ReplaceAll(got, []byte("\r\n"), nil), []byte("\n")) {
			t.Fatal("unrelated data changed")
		}
	}
	w, out := newTestWizard(t, wizardLines("4", "add alice", "add bob", "remove alice", "", "y"))
	w.section = "access"
	if err := w.settings(path, "configure", nil); err != nil || !w.saved {
		t.Fatalf("dm edit: %v %s", err, out.String())
	}
	check([]string{"bob"}, []string{"owner", "member"})
	for _, tc := range []struct {
		input string
		want  []string
		saved bool
	}{
		{"5\nremove owner\n\nq\n", []string{"owner", "member"}, false},
		{"5\nremove member\nadd alice\n\ny\n", []string{"owner", "alice"}, true},
		{"5\nclear\n\ny\n", []string{"owner", "alice"}, false},
		{"5\nclear\n\nopen\n", nil, true},
	} {
		w, out := newTestWizard(t, tc.input)
		if err := w.botMenu(path, "4"); err != nil || w.saved != tc.saved || strings.Contains(out.String(), "fixture-secret") {
			t.Fatalf("bot edit: %v %s", err, out.String())
		}
		check([]string{"bob"}, tc.want)
	}
}

func TestManageDirectWeComAndNumbering(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "bots: [{name: main, bot_id: demo, bot_secret: test-secret}]\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	w, out := newTestWizard(t, wizardLines("wecom-cli", "y"))
	if err := w.settings(path, "wecom", nil); err != nil || !w.saved || strings.Contains(out.String(), "输入序号或设置键") {
		t.Fatal("unexpected extra menu", err)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.Access.WeComCLI != "wecom-cli" {
		t.Fatal("missing WeCom setting")
	}
	if err := os.WriteFile(path, []byte(strings.Replace(raw, "}]", "}, {name: second, credentials_file: missing.yaml}]", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = config.Load(path)
	if err == nil || !strings.Contains(err.Error(), "机器人 #2") || !strings.Contains(err.Error(), "4 → 2") {
		t.Fatal("missing repair guidance", err)
	}
}

func TestManageAdmissionEnvironmentReferencesArePrivate(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("LIST_TEST_USER", "fixture-user")
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "bots: [{name: main, bot_id: demo, bot_secret: test-secret, allow_from: ['${LIST_TEST_USER}']}]\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	w, out := newTestWizard(t, "5\nclear\n\nopen\n")
	err := w.botMenu(path, "4")
	if err == nil || !strings.Contains(err.Error(), "环境变量") || w.saved || strings.Contains(out.String(), "fixture-user") || string(botRead(t, path)) != raw {
		t.Fatal("edited or showed an expanded UserID")
	}
}

func TestManageAgentNumbersAreLocal(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	path, _ := editFixture(t)
	w, out := newTestWizard(t, wizardLines("9", "2", "codex", "vendor/route", "high", "", "y"))
	w.detect, w.section = installedCodex, "agent"
	if err := w.settings(path, "configure", nil); err != nil || !w.saved || !strings.Contains(out.String(), "未识别") {
		t.Fatalf("agent menu: %v %s", err, out.String())
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.Agents.Codex.Model != "vendor/route" || cfg.Agents.Codex.Effort != "high" {
		t.Fatal("did not select the requested model")
	}
}
