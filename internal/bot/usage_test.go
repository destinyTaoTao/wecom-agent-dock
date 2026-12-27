package bot

import (
	"path/filepath"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
)

func TestUsageAfterRestartAndInterruptedTurn(t *testing.T) {
	file := filepath.Join(t.TempDir(), "meter.db")
	// Re-open the database between messages to exercise real persistence.
	for i, tc := range []struct {
		id                             string
		cumulative                     bool
		in, out, wantIn, wantOut, turn int64
	}{
		{"one", true, 15, 8, 15, 8, 1},
		{"one", false, 0, 0, 0, 0, 2},
		{"one", true, 22, 12, 7, 4, 3},
		{"one", true, 22, 12, 0, 0, 4},
		{"one", true, 3, 1, 3, 1, 5},
		{"other", true, 9, 8, 9, 8, 1},
		{"per-turn", false, 3, 2, 3, 2, 1},
		{"per-turn", false, 5, 6, 5, 6, 2},
	} {
		db, err := store.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		audit := &store.AuditLog{ChatID: "room", UserID: "member", Agent: "test"}
		prev, err := db.GetSession(audit.ChatID, audit.UserID, audit.Agent)
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		result := &agent.TurnResult{ThreadID: tc.id, Usage: agent.TokenUsage{Cumulative: tc.cumulative, InputTokens: tc.in, OutputTokens: tc.out}}
		next := sessionAfterTurn(prev, result, audit, "current")
		err = db.SaveSession(next)
		if e := db.Close(); e != nil {
			t.Fatal(e)
		}
		if err != nil || audit.InputTokens != tc.wantIn || audit.OutputTokens != tc.wantOut || next.TurnCount != tc.turn {
			t.Fatalf("step %d: in=%d out=%d turn=%d save=%v", i, audit.InputTokens, audit.OutputTokens, next.TurnCount, err)
		}
	}
}
