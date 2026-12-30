package bot

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func TestListChangesPreserveOtherTurns(t *testing.T) {
	for _, revoke := range []string{"/allow alice", "/deny bob", "/allow remove bob"} {
		t.Run(revoke, func(t *testing.T) {
			testcli.Isolate(t, t.TempDir())
			ready := make(chan string, 4)
			release := make(chan struct{})
			b, a, tr := newScenarioHarness(t, func(ctx context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
				q := req.PromptInput.Question
				ready <- q
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-release:
					return &agent.TurnResult{Answer: "answer-" + q, ThreadID: "thread-" + q}, nil
				}
			})
			var wg sync.WaitGroup
			releaseAll := sync.OnceFunc(func() { close(release) })
			defer func() { releaseAll(); wg.Wait() }()
			send := chatCommandSender(t, b, tr)
			admin := func(s string) string { return send("group", "admin1", s) }
			admin("/init")
			if revoke == "/allow remove bob" {
				admin("/allow alice")
				admin("/allow bob")
			}
			admin("/deny carol")
			start := func(who, question string) <-chan string {
				done := make(chan string, 1)
				wg.Go(func() {
					out := &mockTransport{}
					sendMsg(b, out, "room", "group", who, question, question, "")
					done <- out.latest()
				})
				return done
			}
			expect := func(ch <-chan string, part string) {
				t.Helper()
				select {
				case got := <-ch:
					if !strings.Contains(got, part) {
						t.Fatalf("expected %q in %q", part, got)
					}
				case <-time.After(4 * time.Second):
					t.Fatalf("timed out waiting for %q", part)
				}
			}
			alice := start("alice", "first")
			expect(ready, "first")
			bob := start("bob", "second")
			expect(ready, "second")
			aliceNext := start("alice", "follow-up")
			bobNext := start("bob", "must-not-run")
			until := time.Now().Add(4 * time.Second)
			for b.sched.Stats("room").QueuedInChat != 2 {
				if time.Now().After(until) {
					t.Fatal("missing queued turns")
				}
				time.Sleep(time.Millisecond)
			}
			admin("/unblock carol")
			admin(revoke)
			// Quick re-grant must not revive Bob's running or queued request.
			if revoke == "/deny bob" {
				admin("/unblock bob")
			} else {
				admin("/allow bob")
			}
			expect(bob, "停止")
			expect(bobNext, "取消")
			if stats := b.sched.Stats("room"); stats.ActiveInChat != 1 || stats.QueuedInChat != 1 {
				t.Fatalf("other member lost running/queued tasks: %+v", stats)
			}
			if revoke == "/allow alice" {
				admin("/allow carol")
			} else {
				admin("/deny carol")
			}
			admin("/allow all confirm")
			releaseAll()
			expect(alice, "answer-first")
			expect(aliceNext, "answer-follow-up")
			calls := a.snapshotCalls()
			if len(calls) != 3 || calls[2].ThreadID != "thread-first" {
				t.Fatalf("expected 3 calls with preserved follow-up, got %d", len(calls))
			}
			if got := send("group", "alice", "/last"); !strings.Contains(got, "answer-follow-up") {
				t.Fatal(got)
			}
		})
	}
}

func TestMembershipDuringProjectSyncAndStopTargets(t *testing.T) {
	b, _, tr := newScenarioHarness(t, nil)
	send := chatCommandSender(t, b, tr)
	admin := func(s string) string { return send("group", "admin1", s) }
	admin("/init")
	msg := &wecom.IncomingMessage{ChatID: "room", ChatType: "group", BotName: "main", UserID: "admin1"}
	op, err := b.beginProjectSync(t.Context(), msg, b.config())
	if err != nil {
		t.Fatal(err)
	}
	defer op.close()
	for _, s := range []string{"/stop @all", "/stop @", "/stop id:all", "/stop bob alice", "/allow alice", "/deny bob", "/unblock bob", "/allow carol", "/allow all confirm", "/reset all"} {
		reply := admin(s)
		if op.ctx.Err() != nil {
			t.Fatalf("unrelated change %s stopped sync: %s", s, reply)
		}
	}
	admin("/allow alice")
	op.room.mu.Lock()
	err = op.verify(b, msg)
	op.room.mu.Unlock()
	if err != nil {
		t.Fatalf("membership-only edit invalidated manual sync: %v", err)
	}
}

func TestStopLiteralAll(t *testing.T) {
	b, _, tr := newScenarioHarness(t, nil)
	send := chatCommandSender(t, b, tr)
	send("group", "admin1", "/init")
	send("group", "all", "/whoami")
	for _, target := range []string{"@all", "id:all", "all"} {
		ctx, cancel := context.WithCancel(t.Context())
		room := b.room("room")
		seq := room.registerSync("all", cancel)
		reply := send("group", "admin1", "/stop "+target)
		room.unregisterSync(seq)
		if ctx.Err() == nil || strings.Contains(reply, "本群全部") != (target == "all") {
			t.Errorf("wrong target for %s: %s", target, reply)
		}
		cancel()
	}
}

type heldDelivery struct {
	mockTransport
	started chan context.Context
	release chan struct{}
}

func (m *heldDelivery) ReplyStreamFrame(ctx context.Context, r wecom.ReplyContext, id, text string, final, feedback bool) error {
	if final {
		m.started <- ctx
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-m.release:
		}
	}
	return m.mockTransport.ReplyStreamFrame(ctx, r, id, text, final, feedback)
}

func TestRosterRevocationCancelsDelivery(t *testing.T) {
	b, _, tr := fixture(t)
	dispatch(b, tr, "init", "owner", "/init")
	hold := &heldDelivery{started: make(chan context.Context, 1), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		dispatch(b, hold, "ask", "alice", "question")
	}()
	defer func() { close(hold.release); <-done }()
	select {
	case ctx := <-hold.started:
		dispatch(b, tr, "deny", "owner", "/deny bob")
		if ctx.Err() != nil {
			t.Fatal("unrelated list edit cancelled delivery")
		}
		dispatch(b, tr, "allow", "owner", "/allow carol")
	case <-time.After(4 * time.Second):
		t.Fatal("answer delivery not started")
	}
	select {
	case <-done:
		if hold.latest() != "" {
			t.Fatal("answer sent after access was revoked")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("revocation did not cancel delivery")
	}
}
