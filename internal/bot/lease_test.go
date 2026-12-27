package bot

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestColdTurnCannotOutliveAuthorization(t *testing.T) {
	for _, kind := range []string{"takeover", "skill"} {
		t.Run(kind, func(t *testing.T) {
			started := make(chan struct{})
			b, _, tr := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
				close(started)
				<-ctx.Done()
				return &agent.TurnResult{Answer: "forbidden-result", ThreadID: "stale"}, ctx.Err()
			}, func(c *config.Config) { c.AdminGroupTakeover = true; c.DelegableSkills = []string{"query-details"} })
			sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
			who := "admin1"
			if kind == "takeover" {
				b.activateTakeover("room", who, 300*time.Millisecond)
			} else {
				who = "alice"
				raw, _ := json.Marshal([]skillGrant{{Skill: "query-details", UserID: who, ExpiresAt: time.Now().Add(1500 * time.Millisecond).Unix()}})
				if err := b.store.SetKV(skillGrantKey("room"), string(raw)); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan struct{})
			go func() { defer close(done); sendMsg(b, tr, "room", "group", who, "slow", "看看订单", "") }()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("no call")
			}
			select {
			case <-done:
				if got := tr.latest(); strings.Contains(got, "forbidden-result") || strings.Contains(got, "/continue") {
					t.Fatalf("expired answer leaked: %s", got)
				}
			case <-time.After(2300 * time.Millisecond):
				b.sched.CancelUser("room", who)
				<-done
				t.Fatal("CLI still running after authorization expired")
			}
		})
	}
}

func TestRevokeOneDoesNotDiscardOthersAnswer(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	b, _, tr := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &agent.TurnResult{Answer: "unaffected-answer", ThreadID: "independent"}, nil
	}, func(c *config.Config) { c.DelegableSkills = []string{"query-details"} })
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	if err := b.store.SetKV(skillGrantKey("room"), "[{\"skill\":\"query-details\",\"user_id\":\"alice\"}]"); err != nil {
		t.Fatal(err)
	}
	other := &mockTransport{}
	done := make(chan struct{})
	go func() { defer close(done); sendMsg(b, other, "room", "group", "bob", "bob", "看看订单", "") }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("no call")
	}
	sendMsg(b, tr, "room", "group", "admin1", "revoke", "/revoke query-details @alice", "")
	close(release)
	<-done
	if !strings.Contains(tr.latest(), "已撤销") || !strings.Contains(other.latest(), "unaffected-answer") {
		t.Fatalf("unexpected revoke side effect %s %s", tr.latest(), other.latest())
	}
}

func TestElevationDoesNotResumeOtherWindowOrOneShot(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) { c.AdminGroupTakeover = true })
	for i, q := range []string{"/init", "/exec 读取项目一", "/exec 读取项目二", "/takeover 1", "读取项目三", "继续这个查询", "/takeover off", "/takeover 1", "/last", "读取项目四"} {
		sendMsg(b, tr, "room", "group", "admin1", string(rune('a'+i)), q, "")
		if q == "/last" && strings.Contains(tr.latest(), "继续这个查询") {
			t.Error("replayed previous window")
		}
	}
	calls := a.snapshotCalls()
	if len(calls) != 5 {
		t.Fatalf("got %d calls", len(calls))
	}
	for i, c := range calls {
		if (i == 3) != (c.ThreadID != "") {
			t.Errorf("unexpected thread reuse at turn %d", i)
		}
	}
}

func TestOverlappingGrantsAndRenewal(t *testing.T) {
	b, _, tr := newScenarioHarness(t, nil, func(c *config.Config) { c.DelegableSkills = []string{"lookup"} })
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	writeGrants := func(rows ...skillGrant) {
		t.Helper()
		raw, err := json.Marshal(rows)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.store.SetKV(skillGrantKey("room"), string(raw)); err != nil {
			t.Fatal(err)
		}
		if _, err := b.loadActiveSkillGrants("room"); err != nil {
			t.Fatal(err)
		}
	}
	personal := skillGrant{Skill: "lookup", UserID: "alice", ExpiresAt: time.Now().Add(time.Minute).Unix()}
	writeGrants(personal, skillGrant{Skill: "lookup"})
	ctx, names, end, err := b.bindGrantedSkills(context.Background(), b.config(), "room", "alice")
	if err != nil || len(names) != 1 {
		t.Fatalf("missing grant %v %v", names, err)
	}
	defer end()
	personal.ExpiresAt += 30
	writeGrants(personal)
	if ctx.Err() != nil {
		t.Fatal("renewal or overlapping grant interrupted the request")
	}
	sendMsg(b, tr, "room", "group", "admin1", "rev", "/revoke lookup @alice", "")
	if !errors.Is(context.Cause(ctx), errExpiredGrant) {
		t.Fatal("revocation did not stop the grant holder")
	}
}

func TestReloadTerminatesOnlyWhenScopedPolicyChanges(t *testing.T) {
	started, done := make(chan struct{}), make(chan struct{})
	b, _, tr := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	path := filepath.Join(t.TempDir(), "conf.yaml")
	b.SetConfigPath(path)
	cfg := *b.config()
	reload := func() {
		t.Helper()
		raw, err := yaml.Marshal(&cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := b.ReloadConfig(); err != nil {
			t.Fatal(err)
		}
	}
	reload()
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	go func() { defer close(done); sendMsg(b, tr, "room", "group", "alice", "go", "排查订单", "") }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("no call")
	}
	cfg.Agents.Claude.Model = "next"
	reload()
	select {
	case <-done:
		t.Fatal("model-only reload killed an active turn")
	case <-time.After(80 * time.Millisecond):
	}
	cfg.ReadOnlyMCP = nil
	reload()
	select {
	case <-done:
	case <-time.After(time.Second):
		b.sched.CancelUser("room", "alice")
		<-done
		t.Fatal("removed MCP still available to running turn")
	}
}

func TestOneShotDuringTakeoverPreservesWindowConversation(t *testing.T) {
	b, a, tr := newScenarioHarness(t, func(_ context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		return &agent.TurnResult{ThreadID: "thread-" + r.PromptInput.Question, Answer: r.PromptInput.Question}, nil
	}, func(c *config.Config) { c.AdminGroupTakeover = true })
	for i, q := range []string{"/init", "/takeover 1", "window-task", "/exec independent-task", "/last", "window-next"} {
		sendMsg(b, tr, "room", "group", "admin1", string(rune('a'+i)), q, "")
		if q == "/last" && (!strings.Contains(tr.latest(), "window-task") || strings.Contains(tr.latest(), "independent-task")) {
			t.Fatal("one-shot replaced the active window answer")
		}
	}
	calls := a.snapshotCalls()
	if len(calls) != 3 || calls[0].ThreadID != "" || calls[1].ThreadID != "" || calls[2].ThreadID != "thread-window-task" {
		t.Fatal("one-shot overwrote or inherited the ongoing takeover thread")
	}
	if calls[0].SessionKey == calls[1].SessionKey || calls[0].SessionKey != calls[2].SessionKey {
		t.Fatal("single command and timed window share a process key")
	}
}
