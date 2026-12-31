package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReadKVDoesNotCreateOrMigrate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db#trial%.db")
	if _, err := ReadKV(path, "paired_admins"); err == nil {
		t.Fatal("accepted missing database")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read created a database")
	}
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE kv_state (key TEXT PRIMARY KEY, value TEXT); INSERT INTO kv_state VALUES ('paired_admins', '[]')"); err != nil {
		t.Fatal(err)
	}
	if raw, err := ReadKV(path, "paired_admins"); err != nil || raw != "[]" {
		t.Fatalf("%s: %v", raw, err)
	}
	var tables int
	if err = db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table'").Scan(&tables); err != nil || tables != 1 {
		t.Fatal("read migrated a legacy database", err)
	}
}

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

func TestSQLiteOpenSpecialPathsPragmasAndDeleteSession(t *testing.T) {
	// 1. In-memory DB and path with spaces, #, %, and Chinese characters all open cleanly with PRAGMAs applied.
	specialDir := filepath.Join(t.TempDir(), "测试 dir #1 %20")
	for _, tc := range []struct {
		name    string
		path    string
		wantWAL bool
	}{
		{"memory", ":memory:", false},
		{"special_path", filepath.Join(specialDir, "bot#1.db"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Open(tc.path)
			if err != nil {
				t.Fatalf("Open(%q) failed: %v", tc.path, err)
			}
			defer st.Close()
			var busy, fk int
			var mode string
			if err := st.db.QueryRow("PRAGMA busy_timeout").Scan(&busy); err != nil || busy != 5000 {
				t.Fatalf("busy_timeout=%d err=%v, want 5000", busy, err)
			}
			if err := st.db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
				t.Fatalf("foreign_keys=%d err=%v, want 1", fk, err)
			}
			if err := st.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
				t.Fatalf("journal_mode scan failed: %v", err)
			}
			if tc.wantWAL && mode != "wal" {
				t.Fatalf("journal_mode=%q, want wal", mode)
			}
		})
	}

	// 2. DeleteSession removes only the targeted agent session & recovery row.
	st, err := Open(filepath.Join(t.TempDir(), "sess.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, ag := range []string{"codex", "claude"} {
		if err := st.SaveSession(&Session{
			ChatID: "c1", UserID: "u1", Agent: ag, ThreadID: "tid-" + ag, LastActiveAt: time.Now().Unix(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveRecovery("c1", "u1", ag, Recovery{Answer: "ans-" + ag, Scope: "scope1", Pending: true}); err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := st.DeleteSession("c1", "u1", "codex")
	if err != nil || deleted != 1 {
		t.Fatalf("DeleteSession: deleted=%d err=%v", deleted, err)
	}
	if s, err := st.GetSession("c1", "u1", "codex"); err != nil || s != nil {
		t.Fatalf("codex session still exists: %+v %v", s, err)
	}
	if r, err := st.Recovery("c1", "u1", "codex"); err != nil || r.Answer != "" {
		t.Fatalf("codex recovery still exists: %+v %v", r, err)
	}
	if s, err := st.GetSession("c1", "u1", "claude"); err != nil || s == nil || s.ThreadID != "tid-claude" {
		t.Fatalf("claude session should remain intact: %+v %v", s, err)
	}
	if r, err := st.Recovery("c1", "u1", "claude"); err != nil || r.Answer != "ans-claude" {
		t.Fatalf("claude recovery should remain intact: %+v %v", r, err)
	}
}

func TestWALReadWritePoolSeparationAndIndexes(t *testing.T) {
	mem, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer mem.Close()
	if mem.readDB != nil || mem.reader() != mem.db {
		t.Fatal("expected :memory: store to reuse single db connection")
	}

	dbPath := filepath.Join(t.TempDir(), "wal_pool.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	defer st.Close()

	if st.readDB == nil || st.readDB == st.db {
		t.Fatal("expected separate readDB pool for disk WAL database")
	}
	if got := st.db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("writer MaxOpenConnections=%d, want 1", got)
	}
	if got := st.readDB.Stats().MaxOpenConnections; got != 4 {
		t.Fatalf("reader MaxOpenConnections=%d, want 4", got)
	}

	var queryOnly, busy, fk int
	if err := st.readDB.QueryRow("PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 1 {
		t.Fatalf("readDB query_only=%d err=%v, want 1", queryOnly, err)
	}
	if err := st.readDB.QueryRow("PRAGMA busy_timeout").Scan(&busy); err != nil || busy != 5000 {
		t.Fatalf("readDB busy_timeout=%d err=%v, want 5000", busy, err)
	}
	if err := st.readDB.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("readDB foreign_keys=%d err=%v, want 1", fk, err)
	}
	if _, err := st.readDB.Exec(`INSERT INTO kv_state(key, value, updated_at) VALUES ('ro', '1', 1)`); err == nil {
		t.Fatal("expected readDB with query_only(1) to reject writes")
	}

	for _, idx := range []string{"idx_recovery_chat", "idx_recovery_updated"} {
		var count int
		if err := st.reader().QueryRow(
			`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND tbl_name='turn_recovery' AND name=?`, idx,
		).Scan(&count); err != nil || count != 1 {
			t.Fatalf("missing index %s on turn_recovery: count=%d err=%v", idx, count, err)
		}
	}

	// Verify AuditDetails.CachedTokens JSON omitempty and round-trip persistence.
	if rawZero, err := json.Marshal(AuditDetails{QueueMS: 5}); err != nil || strings.Contains(string(rawZero), "cached_tokens") {
		t.Fatalf("expected zero CachedTokens omitted, got %s (%v)", rawZero, err)
	}
	now := time.Now()
	if err := st.InsertAudit(&AuditLog{
		BotName:      "main",
		ChatID:       "chat-wal",
		UserID:       "u1",
		MsgID:        "msg-cached",
		Agent:        "claude",
		Status:       "ok",
		DurationMS:   120,
		InputTokens:  500,
		OutputTokens: 100,
		Details:      AuditDetails{CachedTokens: 4096},
		CreatedAt:    now.Unix(),
	}); err != nil {
		t.Fatalf("InsertAudit with CachedTokens: %v", err)
	}
	var detailsJSON string
	if err := st.reader().QueryRow(`SELECT details FROM audit_logs WHERE msgid='msg-cached'`).Scan(&detailsJSON); err != nil {
		t.Fatal(err)
	}
	var gotDetails AuditDetails
	if err := json.Unmarshal([]byte(detailsJSON), &gotDetails); err != nil || gotDetails.CachedTokens != 4096 {
		t.Fatalf("CachedTokens round-trip got %+v (%v), raw=%s", gotDetails, err, detailsJSON)
	}

	// Seed baseline rows so all read-only methods exercise real queries.
	if err := st.SaveGroupWithRevision(&Group{
		ChatID:  "chat-wal",
		Name:    "WAL群",
		Enabled: true,
		Agent:   "codex",
	}, false, &ContextRevision{At: now.Unix(), Text: "rev-1", Env: "SIT1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSession(&Session{ChatID: "chat-wal", UserID: "u1", Agent: "codex", ThreadID: "t1", LastActiveAt: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveRecovery("chat-wal", "u1", "codex", Recovery{Answer: "ok", Scope: "s1", Pending: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveRecentReply(&RecentReply{StreamID: "s-wal-1", ChatID: "chat-wal", UserID: "u1", Agent: "codex", Question: "q", Answer: "a", CreatedAt: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordFeedback(&FeedbackLog{EventKey: "ev-wal-1", StreamID: "s-wal-1", ChatID: "chat-wal", Voter: "u2", Rating: 1, CreatedAt: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetKV(MemberRolePrefix+"u1", "qa"); err != nil {
		t.Fatal(err)
	}

	// Deterministically hold the single writer connection with an uncommitted write transaction.
	// If any read-only method still routed through st.db, it would block until ctx timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	wconn, err := st.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer wconn.Close()
	if _, err := wconn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	if _, err := wconn.ExecContext(ctx, `INSERT INTO kv_state(key, value, updated_at) VALUES ('inflight', '1', 1)`); err != nil {
		_, _ = wconn.ExecContext(context.Background(), "ROLLBACK")
		t.Fatal(err)
	}

	readDone := make(chan error, 1)
	go func() {
		if _, err := st.QueryStats(now.Add(-time.Hour)); err != nil {
			readDone <- fmt.Errorf("QueryStats: %w", err)
			return
		}
		if _, err := st.ReviewCounts("chat-wal", now.Add(-time.Hour)); err != nil {
			readDone <- fmt.Errorf("ReviewCounts: %w", err)
			return
		}
		if _, err := st.ReviewEntries("chat-wal", now.Add(-time.Hour), ""); err != nil {
			readDone <- fmt.Errorf("ReviewEntries: %w", err)
			return
		}
		if n, err := st.PendingPositiveReviewCount("chat-wal", now.Add(-time.Hour)); err != nil || n != 1 {
			readDone <- fmt.Errorf("PendingPositiveReviewCount: n=%d err=%w", n, err)
			return
		}
		if _, err := st.ListGroups(); err != nil {
			readDone <- fmt.Errorf("ListGroups: %w", err)
			return
		}
		if _, err := st.GetGroup("chat-wal"); err != nil {
			readDone <- fmt.Errorf("GetGroup: %w", err)
			return
		}
		if _, err := st.GetSession("chat-wal", "u1", "codex"); err != nil {
			readDone <- fmt.Errorf("GetSession: %w", err)
			return
		}
		if _, err := st.LatestReplyInChat("chat-wal"); err != nil {
			readDone <- fmt.Errorf("LatestReplyInChat: %w", err)
			return
		}
		if _, err := st.ListRecentRepliesInChat("chat-wal", now.Add(-time.Hour), 10); err != nil {
			readDone <- fmt.Errorf("ListRecentRepliesInChat: %w", err)
			return
		}
		if _, err := st.GetReplyByStreamID("s-wal-1"); err != nil {
			readDone <- fmt.Errorf("GetReplyByStreamID: %w", err)
			return
		}
		if _, err := st.LastPublicStream("chat-wal", "u1", now.Add(-time.Hour)); err != nil {
			readDone <- fmt.Errorf("LastPublicStream: %w", err)
			return
		}
		if _, err := st.Recovery("chat-wal", "u1", "codex"); err != nil {
			readDone <- fmt.Errorf("Recovery: %w", err)
			return
		}
		if v, err := st.GetKV("inflight"); err != nil || v != "" {
			readDone <- fmt.Errorf("GetKV saw uncommitted or failed: v=%q err=%w", v, err)
			return
		}
		if _, err := st.ContextHistory("chat-wal"); err != nil {
			readDone <- fmt.Errorf("ContextHistory: %w", err)
			return
		}
		if seen, err := st.HasChatSender("chat-wal", "u1"); err != nil || !seen {
			readDone <- fmt.Errorf("HasChatSender: seen=%v err=%w", seen, err)
			return
		}
		if roles, err := st.ListMemberRoles(); err != nil || len(roles) != 1 {
			readDone <- fmt.Errorf("ListMemberRoles: roles=%+v err=%w", roles, err)
			return
		}
		readDone <- nil
	}()

	select {
	case err := <-readDone:
		_, _ = wconn.ExecContext(context.Background(), "ROLLBACK")
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(1500 * time.Millisecond):
		_, _ = wconn.ExecContext(context.Background(), "ROLLBACK")
		t.Fatal("read-only queries blocked while writer transaction was held")
	}
	_ = wconn.Close()

	// Parallel read/write contention stress check.
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 30 {
			msgID := fmt.Sprintf("stress-msg-%d", i)
			if first, err := st.BeginMessage(&AuditLog{
				BotName: "main", ChatID: "chat-wal", UserID: "u1", MsgID: msgID, CreatedAt: now.Unix(),
			}); err != nil || !first {
				errCh <- fmt.Errorf("BeginMessage(%d): first=%v err=%w", i, first, err)
				return
			}
			if err := st.InsertAudit(&AuditLog{
				BotName: "main", ChatID: "chat-wal", UserID: "u1", MsgID: msgID,
				Agent: "codex", Status: "ok", DurationMS: 50, CreatedAt: now.Unix(),
			}); err != nil {
				errCh <- fmt.Errorf("InsertAudit(%d): %w", i, err)
				return
			}
		}
	}()
	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 30 {
				if _, err := st.QueryStats(now.Add(-time.Hour)); err != nil {
					errCh <- fmt.Errorf("reader %d QueryStats: %w", id, err)
					return
				}
				if _, err := st.PendingPositiveReviewCount("chat-wal", now.Add(-time.Hour)); err != nil {
					errCh <- fmt.Errorf("reader %d PendingPositiveReviewCount: %w", id, err)
					return
				}
			}
		}(r)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestPendingPositiveReviewCount(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "review_count.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now()
	since := now.Add(-7 * 24 * time.Hour)
	g := &Group{ChatID: "g1", Enabled: true, Agent: "codex"}
	if err := st.UpsertGroup(g); err != nil {
		t.Fatal(err)
	}

	// 4 clean positive replies (>3 to verify count is not truncated to ReviewEntries' top-3 display cap).
	for i := 1; i <= 4; i++ {
		sid := fmt.Sprintf("posstream%02d", i)
		if err := st.SaveRecentReply(&RecentReply{
			StreamID: sid, ChatID: "g1", UserID: "u1", Agent: "codex", Question: "q", Answer: "a", CreatedAt: now.Unix(),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.RecordFeedback(&FeedbackLog{
			EventKey: "ev-pos-" + sid, StreamID: sid, ChatID: "g1", Voter: "v1", Rating: 1, CreatedAt: now.Unix(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Mixed votes (1 like + 1 dislike) -> must NOT count.
	if err := st.SaveRecentReply(&RecentReply{
		StreamID: "mixed00001", ChatID: "g1", UserID: "u1", Agent: "codex", Question: "qm", Answer: "am", CreatedAt: now.Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = st.RecordFeedback(&FeedbackLog{EventKey: "ev-m1", StreamID: "mixed00001", ChatID: "g1", Voter: "v1", Rating: 1, CreatedAt: now.Unix()})
	_, _ = st.RecordFeedback(&FeedbackLog{EventKey: "ev-m2", StreamID: "mixed00001", ChatID: "g1", Voter: "v2", Rating: 2, CreatedAt: now.Unix()})

	// Cancelled positive vote (rating=1 then rating=3 by same voter) -> must NOT count.
	if err := st.SaveRecentReply(&RecentReply{
		StreamID: "cancel0001", ChatID: "g1", UserID: "u1", Agent: "codex", Question: "qc", Answer: "ac", CreatedAt: now.Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = st.RecordFeedback(&FeedbackLog{EventKey: "ev-c1", StreamID: "cancel0001", ChatID: "g1", Voter: "v1", Rating: 1, CreatedAt: now.Unix()})
	_, _ = st.RecordFeedback(&FeedbackLog{EventKey: "ev-c2", StreamID: "cancel0001", ChatID: "g1", Voter: "v1", Rating: 3, CreatedAt: now.Unix()})

	// Dislike later cancelled by v2 while v1's like stands -> MUST count (+1 = 5).
	if err := st.SaveRecentReply(&RecentReply{
		StreamID: "clearedbad", ChatID: "g1", UserID: "u1", Agent: "codex", Question: "qb", Answer: "ab", CreatedAt: now.Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = st.RecordFeedback(&FeedbackLog{EventKey: "ev-cb1", StreamID: "clearedbad", ChatID: "g1", Voter: "v1", Rating: 1, CreatedAt: now.Unix()})
	_, _ = st.RecordFeedback(&FeedbackLog{EventKey: "ev-cb2", StreamID: "clearedbad", ChatID: "g1", Voter: "v2", Rating: 2, CreatedAt: now.Unix()})
	_, _ = st.RecordFeedback(&FeedbackLog{EventKey: "ev-cb3", StreamID: "clearedbad", ChatID: "g1", Voter: "v2", Rating: 3, CreatedAt: now.Unix()})

	// Elevated :exec reply, expired reply, and other-chat reply -> must NOT count.
	_ = st.SaveRecentReply(&RecentReply{StreamID: "exec000001", ChatID: "g1", UserID: "u1", Agent: "codex:exec", CreatedAt: now.Unix()})
	_, _ = st.RecordFeedback(&FeedbackLog{EventKey: "ev-ex", StreamID: "exec000001", ChatID: "g1", Voter: "v1", Rating: 1, CreatedAt: now.Unix()})
	_ = st.SaveRecentReply(&RecentReply{StreamID: "old0000001", ChatID: "g1", UserID: "u1", Agent: "codex", CreatedAt: since.Add(-time.Hour).Unix()})
	_, _ = st.RecordFeedback(&FeedbackLog{EventKey: "ev-old", StreamID: "old0000001", ChatID: "g1", Voter: "v1", Rating: 1, CreatedAt: now.Unix()})
	_ = st.SaveRecentReply(&RecentReply{StreamID: "otherchat1", ChatID: "g2", UserID: "u1", Agent: "codex", CreatedAt: now.Unix()})
	_, _ = st.RecordFeedback(&FeedbackLog{EventKey: "ev-oth", StreamID: "otherchat1", ChatID: "g2", Voter: "v1", Rating: 1, CreatedAt: now.Unix()})

	n, err := st.PendingPositiveReviewCount("g1", since)
	if err != nil || n != 5 {
		t.Fatalf("PendingPositiveReviewCount got (%d, %v), want (5, nil)", n, err)
	}

	// Excluding top-3 pinned codes reduces pending count to 2 and promotes posstream04 + clearedbad into ReviewEntries top-3.
	if nEx, err := st.PendingPositiveReviewCount("g1", since, "posstream0", "clearedbad"); err != nil || nEx != 0 {
		// Note: substr("posstream01",1,10) is "posstream0"! Let's also verify distinct 10-char codes below.
		t.Fatalf("PendingPositiveReviewCount with 10-char prefix exclusion got (%d, %v), want (0, nil)", nEx, err)
	}
	for i := 1; i <= 4; i++ {
		code := fmt.Sprintf("abc123450%d", i)
		if err := st.SaveRecentReply(&RecentReply{
			StreamID: code + "rest", ChatID: "g3", UserID: "u1", Agent: "codex",
			Question: fmt.Sprintf("q-%d", i), Answer: fmt.Sprintf("a-%d", i), CreatedAt: now.Unix() + int64(i),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.RecordFeedback(&FeedbackLog{
			EventKey: "ev-g3-" + code, StreamID: code + "rest", ChatID: "g3", Voter: "v1", Rating: 1, CreatedAt: now.Unix(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	entriesBefore, err := st.ReviewEntries("g3", since, "")
	if err != nil || len(entriesBefore) != 3 {
		t.Fatalf("expected 3 top review entries before exclusion, got %d (%v)", len(entriesBefore), err)
	}
	entriesAfter, err := st.ReviewEntries("g3", since, "", "abc1234504", "abc1234503", "abc1234502")
	if err != nil || len(entriesAfter) != 1 || entriesAfter[0].Code != "abc1234501" {
		t.Fatalf("expected 4th entry abc1234501 promoted after excluding top 3, got %+v (%v)", entriesAfter, err)
	}
	// Single-code history lookup still finds an already-pinned code even if passed in excludeCodes.
	singleHist, err := st.ReviewEntries("g3", since, "abc1234504", "abc1234504")
	if err != nil || len(singleHist) != 1 || singleHist[0].Code != "abc1234504" {
		t.Fatalf("expected single-code lookup to remain available, got %+v (%v)", singleHist, err)
	}

	// QueryStats separates QA turns from command DraftTurn token usage.
	if err := st.InsertAudit(&AuditLog{
		BotName: "main", ChatID: "g3", UserID: "u1", MsgID: "m-qa-1", Agent: "claude",
		Status: "ok", DurationMS: 1200, InputTokens: 500, OutputTokens: 150, CreatedAt: now.Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertAudit(&AuditLog{
		BotName: "main", ChatID: "g3", UserID: "admin1", MsgID: "m-cmd-draft", Agent: "claude",
		Prompt: "/pin", Status: "command", DurationMS: 800, InputTokens: 310, OutputTokens: 64, CreatedAt: now.Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertAudit(&AuditLog{
		BotName: "main", ChatID: "g3", UserID: "admin1", MsgID: "m-cmd-zero",
		Prompt: "/status", Status: "command", CreatedAt: now.Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	sum, err := st.QueryStats(since)
	if err != nil {
		t.Fatal(err)
	}
	if sum.TotalRequests != 1 || sum.InputTokens != 500 || sum.OutputTokens != 150 ||
		sum.DraftCalls != 1 || sum.DraftInputTokens != 310 || sum.DraftOutputTokens != 64 {
		t.Fatalf("unexpected QueryStats QA vs Draft breakdown: %+v", sum)
	}

	// Archiving replies on workspace rebind clears pending review count and LatestReplyInChat for g1 without affecting g2.
	if err := st.SaveGroup(g, true); err != nil {
		t.Fatal(err)
	}
	if latestG1, err := st.LatestReplyInChat("g1"); err != nil || latestG1 != nil {
		t.Fatalf("expected archived LatestReplyInChat(g1) to be nil, got %+v (%v)", latestG1, err)
	}
	if recentG1, err := st.ListRecentRepliesInChat("g1", since, 10); err != nil || len(recentG1) != 0 {
		t.Fatalf("expected archived ListRecentRepliesInChat(g1) to be empty, got %d (%v)", len(recentG1), err)
	}
	if nAfter, err := st.PendingPositiveReviewCount("g1", since); err != nil || nAfter != 0 {
		t.Fatalf("after archive PendingPositiveReviewCount(g1)=(%d, %v), want (0, nil)", nAfter, err)
	}
	if nOther, err := st.PendingPositiveReviewCount("g2", since); err != nil || nOther != 1 {
		t.Fatalf("PendingPositiveReviewCount(g2)=(%d, %v), want (1, nil)", nOther, err)
	}
}
