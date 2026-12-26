package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestSQLiteLifecycle(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bot.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	now := time.Now()
	first, err := st.MarkMessageSeen("msg-1", now)
	if err != nil || !first {
		t.Fatalf("expected first=true, err=nil; got %v, %v", first, err)
	}
	second, err := st.MarkMessageSeen("msg-1", now)
	if err != nil || second {
		t.Fatalf("expected second=false, err=nil; got %v, %v", second, err)
	}

	g := &Group{
		ChatID:         "chat-001",
		Name:           "活动联调群",
		Enabled:        true,
		Agent:          "codex",
		Role:           "dev",
		RepoAlias:      "orders",
		RepoOriginPath: `C:\samples\orders`,
		Branch:         "feat/checkout",
		WorktreePath:   `C:\tmp\wt`,
		AllowedUsers:   []string{"u1", "u2"},
	}
	if err := st.UpsertGroup(g); err != nil {
		t.Fatalf("UpsertGroup: %v", err)
	}
	loaded, err := st.GetGroup("chat-001")
	if err != nil || loaded == nil {
		t.Fatalf("GetGroup: %v, %v", loaded, err)
	}
	if !loaded.Enabled || loaded.Branch != "feat/checkout" || len(loaded.AllowedUsers) != 2 {
		t.Fatalf("unexpected group: %+v", loaded)
	}

	if err := st.SaveSession(&Session{
		ChatID:       "chat-001",
		UserID:       "u1",
		Agent:        "codex",
		ThreadID:     "thread-abc",
		ContextHash:  "hash1",
		TurnCount:    1,
		LastActiveAt: now.Unix(),
	}); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	sess, err := st.GetSession("chat-001", "u1", "codex")
	if err != nil || sess == nil || sess.ThreadID != "thread-abc" {
		t.Fatalf("GetSession: %+v, %v", sess, err)
	}

	if err := st.InsertAudit(&AuditLog{
		BotName:      "main",
		ChatID:       "chat-001",
		UserID:       "u1",
		MsgID:        "msg-1",
		Agent:        "codex",
		Model:        "gpt-5",
		Prompt:       "why failed",
		Status:       "ok",
		DurationMS:   2500,
		InputTokens:  1200,
		OutputTokens: 300,
		CreatedAt:    now.Unix(),
	}); err != nil {
		t.Fatalf("InsertAudit: %v", err)
	}

	if err := st.SaveRecentReply(&RecentReply{
		StreamID:  "stream-1",
		ChatID:    "chat-001",
		UserID:    "u1",
		Agent:     "codex",
		Question:  "why failed",
		Answer:    "fixed in OrderService.java:42",
		CreatedAt: now.Unix(),
	}); err != nil {
		t.Fatalf("SaveRecentReply: %v", err)
	}
	latest, err := st.LatestReplyInChat("chat-001")
	if err != nil || latest == nil || latest.StreamID != "stream-1" {
		t.Fatalf("LatestReplyInChat: %+v, %v", latest, err)
	}

	recorded, err := st.RecordFeedback(&FeedbackLog{
		EventKey:  "ev-1",
		StreamID:  "stream-1",
		ChatID:    "chat-001",
		Voter:     "u1",
		Rating:    1,
		CreatedAt: now.Unix(),
	})
	if err != nil || !recorded {
		t.Fatalf("RecordFeedback: %v, %v", recorded, err)
	}

	stats, err := st.QueryStats(now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("QueryStats: %v", err)
	}
	if stats.TotalRequests != 1 || stats.SuccessCount != 1 || stats.Likes != 1 || stats.InputTokens != 1200 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// Verify DefaultEnv persistence and multi-agent P50/P95/timeout breakdown
	g.DefaultEnv = "sit6"
	if err := st.UpsertGroup(g); err != nil {
		t.Fatalf("UpsertGroup default_env: %v", err)
	}
	loaded2, err := st.GetGroup("chat-001")
	if err != nil || loaded2 == nil || loaded2.DefaultEnv != "sit6" {
		t.Fatalf("expected DefaultEnv=sit6, got %+v, %v", loaded2, err)
	}
	for _, row := range []*AuditLog{
		{BotName: "main", ChatID: "chat-001", UserID: "u1", MsgID: "msg-2", Agent: "claude", Status: "ok", DurationMS: 10000, CreatedAt: now.Unix()},
		{BotName: "main", ChatID: "chat-001", UserID: "u2", MsgID: "msg-3", Agent: "claude", Status: "timeout", DurationMS: 600000, CreatedAt: now.Unix()},
		{BotName: "main", ChatID: "chat-001", UserID: "u2", MsgID: "msg-4", Agent: "codex", Status: "ok", DurationMS: 5000, CreatedAt: now.Unix()},
	} {
		if err := st.InsertAudit(row); err != nil {
			t.Fatal(err)
		}
	}
	stats2, err := st.QueryStats(now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if stats2.TotalRequests != 4 || stats2.TimeoutCount != 1 || stats2.P50DurationMS != 5000 || stats2.P95DurationMS != 600000 {
		t.Fatalf("unexpected extended stats: %+v", stats2)
	}
	if len(stats2.ByAgent) != 2 {
		t.Fatalf("expected 2 agent buckets, got %+v", stats2.ByAgent)
	}

	// Verify startup recovery of stale "running" audit rows
	if err := st.InsertAudit(&AuditLog{
		BotName: "main", ChatID: "chat-001", UserID: "u1", MsgID: "msg-crash",
		Status: "running", CreatedAt: now.Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	n, err := st.RecoverAbortedRuns()
	if err != nil || n != 1 {
		t.Fatalf("expected RecoverAbortedRuns=1, got %d, %v", n, err)
	}
}
