package bot

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
)

func TestAuditAdmissionFailureIsSafeAndObservable(t *testing.T) {
	b, a, tr := fixture(t)
	dispatch(b, tr, "init", "owner", "/init")
	dispatch(b, tr, "set-effort", "owner", "/agent codex default high")
	db, err := sql.Open("sqlite", filepath.Join(b.cfg.DataDir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TRIGGER fail_receipt BEFORE INSERT ON audit_logs
		WHEN NEW.status='received' BEGIN SELECT RAISE(FAIL,'simulated receipt failure'); END`)
	dispatch(b, tr, "retry", "member", "查订单")
	if len(a.calls) != 0 || !strings.Contains(tr.latest(), "审计") {
		t.Fatalf("failed receipt dispatched: %s", tr.latest())
	}
	exec("DROP TRIGGER fail_receipt")
	dispatch(b, tr, "retry", "member", "查订单")
	dispatch(b, tr, "retry", "member", "重复消息")
	if len(a.calls) != 1 {
		t.Fatal("failed receipt consumed retry, or duplicate executed twice")
	}
	exec(`CREATE TRIGGER fail_start BEFORE INSERT ON audit_logs
		WHEN NEW.status='running' BEGIN SELECT RAISE(FAIL,'simulated admission failure'); END`)
	dispatch(b, tr, "no-admission", "member", "再查")
	if len(a.calls) != 1 || !strings.Contains(tr.latest(), "未调用模型") {
		t.Fatalf("missing admission enforcement: %s", tr.latest())
	}
	exec("DROP TRIGGER fail_start")
	if n := b.StatusSnapshot()["audit_write_failures"]; n != uint64(2) {
		t.Fatalf("write failures: %v", n)
	}
	var raw, status string
	if err := db.QueryRow("SELECT status,details FROM audit_logs WHERE msgid='retry'").Scan(&status, &raw); err != nil {
		t.Fatal(err)
	}
	var details store.AuditDetails
	if err := json.Unmarshal([]byte(raw), &details); err != nil || details.StreamID == "" || details.Effort != "high" || status != "ok" {
		t.Fatalf("bad evidence: %v %#v %s", err, details, status)
	}
	if err := db.QueryRow("SELECT status FROM audit_logs WHERE msgid='no-admission'").Scan(&status); err != nil || status != "error" {
		t.Fatalf("missed final state: %s %v", status, err)
	}
}
