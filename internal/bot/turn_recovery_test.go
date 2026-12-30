package bot

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func TestConfirmedResultWithForcedExitWarnsOnDeliveryAndReplay(t *testing.T) {
	b, a, tr := newScenarioHarness(t, func(context.Context, agent.TurnRequest, agent.EventFunc) (*agent.TurnResult, error) {
		return &agent.TurnResult{ThreadID: "complete", Answer: "answer-after-cleanup", ForcedExit: true}, nil
	}, func(c *config.Config) { c.GroupMode = "native" })
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	for _, msg := range []string{"check", "/last"} {
		sendMsg(b, tr, "room", "group", "user", msg, msg, "")
		got := tr.latest()
		if !strings.Contains(got, "退出超时") || !strings.Contains(got, "answer-after-cleanup") || len(a.snapshotCalls()) != 1 {
			t.Fatal("missing warning, lost result, or unexpected retry")
		}
	}
}

func TestNativeExpiredSessionKeepsLastAnswer(t *testing.T) {
	b, a, tr := newScenarioHarness(t, func(_ context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		if r.ThreadID != "" {
			return nil, agent.ErrStaleSession
		}
		return &agent.TurnResult{ThreadID: "expired", Answer: "saved answer"}, nil
	}, func(c *config.Config) { c.GroupMode = "native-full" })
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	send := func(id, text string) { sendMsg(b, tr, "room", "group", "user", id, text, "") }
	send("1", "first")
	send("2", "second")
	if !strings.Contains(tr.latest(), "失效") {
		t.Fatal(tr.latest())
	}
	send("3", "/last")
	if !strings.Contains(tr.latest(), "saved answer") || len(a.snapshotCalls()) != 2 {
		t.Fatal("lost last answer or replayed an expired request", tr.latest())
	}
	send("4", "/continue")
	if len(a.snapshotCalls()) != 2 {
		t.Fatal("expired thread still active")
	}
}

func TestEmptyFailedResumePreservesLastConfirmedContext(t *testing.T) {
	b, a, tr := newScenarioHarness(t, func(_ context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		if r.PromptInput.Question == "second" {
			return &agent.TurnResult{ThreadID: r.ThreadID}, errors.New("CLI exited before result")
		}
		return &agent.TurnResult{ThreadID: "one", Answer: "ok"}, nil
	}, func(c *config.Config) { c.Sync.SessionMaxTurns = 2 })
	sendMsg(b, tr, "g", "group", "admin1", "init", "/init", "")
	send := func(id string) { sendMsg(b, tr, "g", "group", "user", id, id, "") }
	send("first")
	before, err := b.store.GetSession("g", "user", "claude")
	if err != nil || before == nil {
		t.Fatal(err)
	}
	if _, err := b.ws.WriteContext("g", "new context"); err != nil {
		t.Fatal(err)
	}
	send("second")
	after, err := b.store.GetSession("g", "user", "claude")
	if err != nil || after == nil || *before != *after {
		t.Fatal("an echoed thread ID advanced the session")
	}
	send("third")
	calls := a.snapshotCalls()
	if len(calls) != 3 || calls[2].ThreadID != "one" || !strings.Contains(calls[2].UserPrompt, "new context") {
		t.Fatal("new context not sent again on the original thread")
	}
}

func TestFailedTurnAtLimitDoesNotAdvertiseContinue(t *testing.T) {
	b, a, tr := newScenarioHarness(t, func(_ context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		return &agent.TurnResult{ThreadID: "one", Answer: "partial"}, errors.New("disconnect")
	}, func(c *config.Config) { c.Sync.SessionMaxTurns = 1 })
	sendMsg(b, tr, "g", "group", "admin1", "init", "/init", "")
	sendMsg(b, tr, "g", "group", "user", "1", "question", "")
	if strings.Contains(tr.latest(), "/continue") {
		t.Fatal("offered continuation on a thread at the turn limit")
	}
	sendMsg(b, tr, "g", "group", "user", "2", "/continue", "")
	if len(a.snapshotCalls()) != 1 {
		t.Fatal("continuation started a new thread")
	}
}

func TestRecoveredAnswerFeedbackFollowsConfirmedDelivery(t *testing.T) {
	b, a, tr := fixture(t)
	dispatch(b, tr, "1", "owner", "/init")
	dispatch(b, tr, "2", "member", "previous question")
	previous := tr.lastID
	tr.reject = true
	dispatch(b, tr, "3", "member", "order ORD728534 test@example.com")
	dispatch(b, tr, "4", "member", "/last")
	if id, err := b.store.LastPublicStream("g", "member", time.Time{}); err != nil || id != previous {
		t.Fatal("unconfirmed replay became public")
	}
	tr.reject = false
	dispatch(b, tr, "5", "member", "/continue")
	first := tr.lastID
	r, err := b.store.GetReplyByStreamID(first)
	if err != nil || r == nil || r.StreamID == previous || !strings.Contains(r.Question, "ORD728534") ||
		strings.Contains(r.Question, "test@example.com") || !strings.Contains(r.Answer, "OrderService") {
		t.Fatal("first confirmed delivery did not record the original filtered question and answer")
	}
	dispatch(b, tr, "6", "member", "/反馈 有误")
	dispatch(b, tr, "7", "member", "/last")
	replayed := tr.lastID
	if first == replayed || len(a.calls) != 2 {
		t.Fatal("cached delivery needs a fresh stream and no model dispatch")
	}
	check := func(likes, dislikes int) {
		t.Helper()
		items, err := b.store.ReviewEntries("g", time.Time{}, "")
		if err != nil || len(items) != 1 || items[0].Code != first[:10] ||
			items[0].Likes != likes || items[0].Dislikes != dislikes {
			t.Fatalf("feedback on wrong answer: %v, %v", items, err)
		}
	}
	check(0, 1)
	if replies, err := b.store.ListRecentRepliesInChat("g", time.Time{}, 10); err != nil || len(replies) != 1 || replies[0].StreamID != previous {
		t.Fatal("replay reinstated a disputed reply")
	}
	b.HandleFeedback(&wecom.FeedbackEvent{MsgID: "foreign", StreamID: replayed, Voter: "member", ChatID: "other", Rating: 1})
	check(0, 1)
	b.HandleFeedback(&wecom.FeedbackEvent{MsgID: "valid", StreamID: replayed, Voter: "member", ChatID: "g", Rating: 1})
	check(1, 0)
}

func TestElevatedRecoveryNeverBecomesPublic(t *testing.T) {
	b, _, tr := newScenarioHarness(t, nil, func(c *config.Config) { c.AdminGroupTakeover = true })
	for _, text := range []string{"/init", "/takeover 5", "elevated", "/last"} {
		sendMsg(b, tr, "g", "group", "admin1", text, text, "")
	}
	if !strings.Contains(tr.latest(), "ok:elevated") {
		t.Fatal(tr.latest())
	}
	if r, err := b.store.LatestReplyInChat("g"); err != nil || r != nil {
		t.Fatal("takeover recovery became public")
	}
}

func TestElevatedDeliveryBlocksOnlyPreviousTextFeedback(t *testing.T) {
	for _, mode := range []string{"exec", "takeover", "replay"} {
		t.Run(mode, func(t *testing.T) {
			b, _, tr := newScenarioHarness(t, nil, func(c *config.Config) { c.AdminGroupTakeover = true })
			send := func(id, text string) { sendMsg(b, tr, "g", "group", "admin1", id, text, "") }
			send("init", "/init")
			send("first", "public")
			if mode == "exec" {
				send("exec", "/exec elevated")
			} else {
				send("on", "/takeover 5")
				if mode == "replay" {
					b.HandleMessage(t.Context(), &faultTransport{reject: true}, &wecom.IncomingMessage{
						BotName: "main", ChatID: "g", ChatType: "group", UserID: "admin1", MsgID: "missed", Text: "elevated",
						ReplyCtx: wecom.ReplyContext{ReqID: "req-missed", ChatID: "g", ChatType: "group", UserID: "admin1"},
					})
					if id, err := b.store.LastPublicStream("g", "admin1", time.Time{}); err != nil || id == "" {
						t.Fatal("unconfirmed delivery blocked an earlier answer", err)
					}
					send("replay", "/last")
				} else {
					send("elevated", "elevated")
				}
			}
			if !strings.Contains(tr.latest(), "ok:elevated") {
				t.Fatal("missing elevated delivery", tr.latest())
			}
			send("vote", "/反馈 有误")
			if entries, err := b.store.ReviewEntries("g", time.Time{}, ""); err != nil || len(entries) != 0 {
				t.Fatal("vote applied to an older public answer", err)
			}
			if mode != "exec" {
				send("off", "/takeover off")
			}
			send("second", "next public")
			send("like", "/反馈 有用")
			if entries, err := b.store.ReviewEntries("g", time.Time{}, ""); err != nil || len(entries) != 1 || entries[0].Question != "next public" || entries[0].Likes != 1 {
				t.Fatal("new public answer not votable", err)
			}
		})
	}
}

type slowReplayTransport struct{ faultTransport }

func (m *slowReplayTransport) ReplyStreamFrame(ctx context.Context, r wecom.ReplyContext, id, text string, final, feedback bool) error {
	if final {
		time.Sleep(5 * time.Millisecond)
		if m.reject {
			return errors.New("ACK lost token=sample-private-value")
		}
	}
	return m.faultTransport.ReplyStreamFrame(ctx, r, id, text, final, feedback)
}

func TestRecoveryDeliveryAudit(t *testing.T) {
	b, _, tr := fixture(t)
	dispatch(b, tr, "init", "owner", "/init")
	dispatch(b, tr, "first", "member", "question")
	db, err := sql.Open("sqlite", filepath.Join(b.cfg.DataDir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	replay := &slowReplayTransport{}
	for _, status := range []string{"delivery_unknown", "command"} {
		replay.reject = status == "delivery_unknown"
		dispatch(b, replay, status, "member", "/last")
		var got, raw, reason string
		var duration int64
		if err := db.QueryRow("SELECT status,details,duration_ms,error_msg FROM audit_logs WHERE msgid=?", status).Scan(&got, &raw, &duration, &reason); err != nil {
			t.Fatal(err)
		}
		var details store.AuditDetails
		if err := json.Unmarshal([]byte(raw), &details); err != nil || got != status || details.DeliveryMS == 0 || duration < details.DeliveryMS {
			t.Errorf("bad %s delivery audit: %s %d/%d ms", status, got, details.DeliveryMS, duration)
		}
		if strings.Contains(reason, "sample-private") || strings.Contains(reason, "ACK lost") != replay.reject {
			t.Errorf("missing or unfiltered %s error", status)
		}
	}
}

func TestLegacyRecoveryDoesNotBindFeedbackToAnotherAnswer(t *testing.T) {
	b, _, tr := fixture(t)
	dispatch(b, tr, "1", "owner", "/init")
	dispatch(b, tr, "2", "member", "earlier")
	r, err := b.store.Recovery("g", "member", "codex")
	if err != nil || r.Scope == "" {
		t.Fatal("missing recovery scope")
	}
	if err = b.store.SaveRecovery("g", "member", "codex", store.Recovery{Scope: r.Scope, Answer: "legacy answer"}); err != nil {
		t.Fatal(err)
	}
	dispatch(b, tr, "3", "member", "/last")
	if !strings.Contains(tr.latest(), "legacy answer") {
		t.Fatal(tr.latest())
	}
	dispatch(b, tr, "4", "member", "/反馈 有误")
	if entries, err := b.store.ReviewEntries("g", time.Time{}, ""); err != nil || len(entries) != 0 {
		t.Fatal("legacy delivery without reply metadata accepted a vote")
	}
	dispatch(b, tr, "5", "member", "next")
	dispatch(b, tr, "6", "member", "/反馈 有误")
	if entries, err := b.store.ReviewEntries("g", time.Time{}, ""); err != nil || len(entries) != 1 || entries[0].Question != "next" {
		t.Fatal("latest new answer blocked by legacy replay")
	}
}
