package store

import (
	"testing"
	"time"
)

func TestCrashRecoveryKeepsDeduplicationAndReceipt(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := &AuditLog{MsgID: "first", ChatID: "g", UserID: "user"}
	if first, err := st.BeginMessage(a); err != nil || !first {
		t.Fatalf("begin: %v", err)
	}
	if n, err := st.RecoverAbortedRuns(); err != nil || n != 1 {
		t.Fatalf("aborted: %d %v", n, err)
	}
	if _, err := st.PruneDedup(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if first, err := st.BeginMessage(a); err != nil || first {
		t.Fatalf("late duplicate: %v", err)
	}
	if c, err := st.ReviewCounts("g", time.Time{}); err != nil || c.Aborted != 1 {
		t.Fatalf("missing interruption: %v %+v", err, c)
	}
}
