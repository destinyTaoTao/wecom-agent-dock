package bot

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestLongTurnUsesOneDeadlineAndOrdinarySession(t *testing.T) {
	var budgets []time.Duration
	b, adp, tr := newScenarioHarness(t, func(ctx context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		deadline, _ := ctx.Deadline()
		budgets = append(budgets, time.Until(deadline))
		return &agent.TurnResult{ThreadID: "ordinary", Answer: "已经完成"}, nil
	})
	sendMsg(b, tr, "group", "group", "admin1", "init", "/init SIT6", "")
	for i, q := range []string{"排查订单", "/long 根据刚才的线索排查日志", "继续看结果"} {
		sendMsg(b, tr, "group", "group", "alice", fmt.Sprint(i), q, "")
	}
	calls := adp.snapshotCalls()
	if len(calls) != 3 || calls[1].PromptInput.Question != "根据刚才的线索排查日志" ||
		calls[1].ThreadID != "ordinary" || calls[2].ThreadID != "ordinary" {
		t.Fatalf("expected three questions in one session, got %d", len(calls))
	}
	for i, want := range []time.Duration{30 * time.Second, time.Hour, 30 * time.Second} {
		if budgets[i] > want || budgets[i] < want-5*time.Second {
			t.Fatalf("turn %d has wrong execution budget: %s", i, budgets[i])
		}
	}
}

func TestLongTurnRejectsNestedCommandsAndHonorsAccess(t *testing.T) {
	b, adp, tr := newScenarioHarness(t, func(context.Context, agent.TurnRequest, agent.EventFunc) (*agent.TurnResult, error) {
		return &agent.TurnResult{Answer: "unexpected"}, nil
	}, func(cfg *config.Config) { cfg.AdminGroupTakeover = true })
	sendMsg(b, tr, "group", "group", "admin1", "init", "/init", "")
	for i, q := range []string{"/long", "/long /exec foo", "/long ／takeover 5", "/long /new hello", "/long /新问题：查订单", "/long /long foo", "/long /last", "/long /continue", "/long /off"} {
		sendMsg(b, tr, "group", "group", "admin1", fmt.Sprint(i), q, "")
		if !strings.Contains(tr.latest(), "/long <question>") {
			t.Fatalf("%q was not rejected: %s", q, tr.latest())
		}
	}
	sendMsg(b, tr, "group", "group", "admin1", "takeover", "/takeover 5", "")
	sendMsg(b, tr, "group", "group", "admin1", "reject", "/long 查订单", "")
	if !strings.Contains(tr.latest(), "/takeover off") {
		t.Fatalf("takeover unexpectedly allowed /long: %s", tr.latest())
	}
	sendMsg(b, tr, "alice", "single", "alice", "dm", "/long 查订单", "")
	sendMsg(b, tr, "other", "group", "alice", "group", "/long 查订单", "")
	if len(adp.snapshotCalls()) != 0 {
		t.Fatal("unauthorized or nested /long invoked the model")
	}
}
