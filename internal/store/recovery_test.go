package store

import (
	"testing"
	"time"
)

func TestForgetThreadPreservesNewerSessionAndRecovery(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.SaveSession(&Session{ChatID: "g", UserID: "u", Agent: "codex", ThreadID: "new"}); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveRecovery("g", "u", "codex", Recovery{Answer: "answer", Scope: "scope", Pending: true}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"old", "new"} {
		if err = s.ForgetThread("g", "u", "codex", id); err != nil {
			t.Fatal(err)
		}
		if thread, err := s.GetSession("g", "u", "codex"); err != nil || (thread == nil) != (id == "new") {
			t.Fatal("removed wrong session", err)
		}
		if cached, err := s.Recovery("g", "u", "codex"); err != nil || !cached.Pending || cached.Answer != "answer" {
			t.Fatal("lost pending recovery", err)
		}
	}
}

func TestRecoveredReplyScopeExpiryAndCleanup(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cache := Recovery{Answer: "private answer", Scope: "scope", Pending: true,
		Reply: &RecoveryReply{StreamID: "first", Question: "question"}}
	if err = s.SaveRecovery("g", "u", "codex", cache); err != nil {
		t.Fatal(err)
	}
	original := RecentReply{StreamID: "first", ChatID: "g", UserID: "u", Agent: "codex", Question: "question", Answer: "filtered"}
	if err = s.SaveRecentReply(&original); err != nil {
		t.Fatal(err)
	}
	replay := original
	replay.StreamID = "repeat"
	foreign := replay
	foreign.ChatID = "other"
	if err = s.ConfirmRecoveredReply(cache, foreign); err == nil {
		t.Fatal("cross-chat confirmation accepted")
	}
	wrong := cache
	wrong.Scope = "different"
	if err = s.ConfirmRecoveredReply(wrong, replay); err == nil {
		t.Fatal("wrong scope accepted")
	}
	if r, err := s.GetReplyByStreamID("repeat"); err != nil || r != nil {
		t.Fatal("rolled back alias still visible", err)
	}
	expiring := time.Now().Add(-29 * time.Minute).Unix()
	if _, err = s.db.Exec("UPDATE turn_recovery SET updated_at=?", expiring); err != nil {
		t.Fatal(err)
	}
	if err = s.ConfirmRecoveredReply(cache, replay); err != nil {
		t.Fatal(err)
	}
	var ttl int64
	if err := s.db.QueryRow("SELECT updated_at FROM turn_recovery").Scan(&ttl); err != nil || ttl != expiring {
		t.Fatal("replay extended cache lifetime", err)
	}
	if r, err := s.GetReplyByStreamID("repeat"); err != nil || r == nil || r.StreamID != original.StreamID || r.Answer != original.Answer {
		t.Fatal("valid replay missing", err)
	}
	if _, err = s.db.Exec("INSERT INTO archived_reply_ids VALUES ('first')"); err != nil {
		t.Fatal(err)
	}
	replay.StreamID = "third"
	if err := s.ConfirmRecoveredReply(cache, replay); err == nil {
		t.Fatal("archived answer restored")
	}
	// Historical event IDs remain resolvable, but archived replies never
	// become feedback targets in the new group context.
	historical, err := s.GetReplyByStreamID("repeat")
	if err != nil || historical == nil || historical.StreamID != original.StreamID {
		t.Fatal("lost historical feedback mapping", err)
	}
	if _, err = s.RecordFeedback(&FeedbackLog{EventKey: "late", StreamID: historical.StreamID, ChatID: "g", Voter: "u", Rating: 1}); err != nil {
		t.Fatal(err)
	}
	if entries, err := s.ReviewEntries("g", time.Time{}, ""); err != nil || len(entries) != 0 {
		t.Fatal("late vote surfaced an archived answer", err)
	}
	if id, err := s.LastPublicStream("g", "u", time.Time{}); err != nil || id != "" {
		t.Fatal("archived reply became a feedback target", err)
	}
	if _, err = s.PruneOldReplies(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if target, err := s.GetKV("replay:repeat"); err != nil || target != "" {
		t.Fatal("replay alias not pruned", err)
	}
}

func TestLegacyElevatedRepliesStayOutOfPublicHistory(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, agent := range []string{"codex:exec", "claude@window:exec"} {
		if err := s.SaveRecentReply(&RecentReply{StreamID: agent, ChatID: "group", UserID: "admin", Agent: agent, Answer: "private"}); err != nil {
			t.Fatal(err)
		}
	}
	if r, err := s.LatestReplyInChat("group"); err != nil || r != nil {
		t.Error("implicit /pin could select an elevated answer", err)
	}
	if rs, err := s.ListRecentRepliesInChat("group", time.Time{}, 10); err != nil || len(rs) != 0 {
		t.Error("elevated answer entered shared context", err)
	}
	for _, agent := range []string{"codex", "codex:exec"} {
		if err := s.SaveRecentReply(&RecentReply{StreamID: "new-" + agent, ChatID: "group", UserID: "admin", Agent: agent}); err != nil {
			t.Fatal(err)
		}
	}
	if id, err := s.LastPublicStream("group", "admin", time.Time{}); err != nil || id != "" {
		t.Error("legacy elevated delivery redirected feedback to an older answer", err)
	}
}
