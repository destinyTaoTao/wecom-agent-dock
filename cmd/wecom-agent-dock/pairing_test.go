package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/observability"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
)

func TestLocalPairingManagement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	raw := "data_dir: '" + dir + "'\nbots:\n  - name: main\n    bot_id: fixture\n    bot_secret: fixture-secret\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(dir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const users = `["paired-example","remaining-user"]`
	if err := db.SetKV("paired_admins", users); err != nil {
		t.Fatal(err)
	}
	check := func(input, want, hint string, fail bool) {
		t.Helper()
		w, out := newTestWizard(t, input)
		cfg, e := config.LoadPolicy(path)
		if e != nil {
			t.Fatal(e)
		}
		op, err := w.line()
		if err != nil {
			t.Fatal(err)
		}
		err = w.managePairing(path, op, cfg)
		got, e := db.GetKV("paired_admins")
		reply := out.String()
		if err != nil {
			reply += err.Error()
		}
		if e != nil || (err != nil) != fail || got != want || !strings.Contains(reply, hint) || strings.Contains(reply, "paired-example") || strings.Contains(reply, "fixture-secret") {
			t.Fatalf("pair control, got %q: %s", got, reply)
		}
	}
	check("7\n", users, "配对", false)
	lock, err := observability.AcquireInstanceLock(filepath.Join(dir, "wecom-agent-dock.lock"))
	if err != nil {
		t.Fatal(err)
	}
	check("8\npaired-example\nrevoke\n", users, "停止", true)
	lock.Release()
	check("8\npaired-example\nn\n", users, "未修改", false)
	check("8\n#2\nn\n", users, "未修改", false)
	check("8\n#0\nrevoke\n", users, "编号", true)
	check("8\n#3\nrevoke\n", users, "编号", true)
	check("8\n#2\nrevoke\n", `["paired-example"]`, "已撤销", false)
	const similar = `["same-111-id","same-222-id"]`
	if err := db.SetKV("paired_admins", similar); err != nil {
		t.Fatal(err)
	}
	check("8\n#1\nrevoke\n", similar, "完整 UserID", true)
	if err := db.SetKV("paired_admins", users); err != nil {
		t.Fatal(err)
	}
	check("8\npaired-example\nrevoke\n", `["remaining-user"]`, "已撤销", false)
	if err := os.WriteFile(path, []byte(raw+"admins: [static-admin]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check("9\npair\n", `["remaining-user"]`, "静态", true)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	check("9\nn\n", `["remaining-user"]`, "未修改", false)
	check("9\npair\n", "[]", "前台", false)
}
