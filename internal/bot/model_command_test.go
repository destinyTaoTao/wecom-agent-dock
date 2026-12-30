package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type missingCLI struct{ *scenarioAdapter }

func (m missingCLI) Check(context.Context) agent.CheckStatus {
	return agent.CheckStatus{Name: m.name, Error: "sensitive diagnostic"}
}

func TestModelPreflightRejectsUnavailableBeforeSaving(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, _, tr := newScenarioHarness(t, nil)
	b.engine.Register(missingCLI{&scenarioAdapter{name: "codex"}})
	b.engine.Register(missingCLI{&scenarioAdapter{name: "opencode"}})
	seq := 0
	send := func(cmd string) string {
		seq++
		sendMsg(b, tr, "room", "group", "admin1", fmt.Sprint(seq), cmd, "")
		return tr.latest()
	}
	for _, cmd := range []string{"/agent", "/agent list"} {
		got := send(cmd)
		if !strings.Contains(got, "claude") || strings.Contains(got, "codex") || strings.Contains(got, "opencode") || strings.Contains(got, "sensitive") {
			t.Errorf("wrong local availability: %s", got)
		}
	}
	if g, err := b.store.GetGroup("room"); err != nil || g != nil {
		t.Fatal("listing created a group record")
	}
	send("/init")
	before, _ := b.store.GetGroup("room")
	for _, cmd := range []string{"/agent codex", "/codex", "/init\n背景：不应保存\n引擎：codex"} {
		if got := send(cmd); !strings.Contains(got, "不可用") || strings.Contains(got, "sensitive") {
			t.Errorf("missing safe failure: %s", got)
		}
	}
	if got := send("/agent claude high"); !strings.Contains(got, "default high") {
		t.Errorf("ambiguous effort treated as model: %s", got)
	}
	after, _ := b.store.GetGroup("room")
	if after.Epoch != before.Epoch || after.Agent != before.Agent || after.Model != "" || strings.Contains(b.ws.ReadContext("room"), "不应保存") {
		t.Fatal("failed command changed group")
	}
}

func TestModelAdminDMPreflightAndDraftFailureHints(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, a, tr := newScenarioHarness(t, func(context.Context, agent.TurnRequest, agent.EventFunc) (*agent.TurnResult, error) {
		return nil, errors.New("invalid api key sensitive diagnostic")
	}, func(c *config.Config) { c.GroupMode = "native-full" })
	b.engine.Register(missingCLI{&scenarioAdapter{name: "codex"}})
	sendMsg(b, tr, "dm", "single", "admin1", "dm", "/agent codex", "")
	if got := tr.latest(); !strings.Contains(got, "私聊") || strings.Contains(got, "群配置") || strings.Contains(got, "sensitive") {
		t.Errorf("incorrect DM error: %s", got)
	}
	b.engine.Register(contextAuthor{a})
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	sendMsg(b, tr, "room", "group", "admin1", "edit", "/context 新增验收说明", "")
	got := tr.latest()
	if !strings.Contains(got, "未保存") || !strings.Contains(got, "隔离") || !strings.Contains(got, "登录") || !strings.Contains(got, "/context append") || strings.Contains(got, "sensitive") {
		t.Errorf("unsafe or missing draft guidance: %s", got)
	}
}

func TestModelIndependentOverridesAndDraft(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, a, send := draftHarness(t, nil, func(agent.TurnRequest) string { return `{"background":"排查退款"}` })
	admin := func(cmd string) string { return send("admin1", cmd) }
	admin("/init")
	admin("/model vendor/route")
	admin("/effort high")
	if got := admin("/model"); !strings.Contains(got, "vendor/route") || !strings.Contains(got, "当前会话指定") {
		t.Fatal(got)
	}
	if got := admin("/effort"); !strings.Contains(got, "high") || !strings.Contains(got, "当前会话指定") {
		t.Fatal(got)
	}
	send("member", "/model forbidden")
	send("member", "分析退款代码")
	if got := admin("/context 增加退款排查"); !strings.Contains(got, "已更新") {
		t.Fatal(got)
	}
	calls := a.snapshotCalls()
	if len(calls) != 2 {
		t.Fatalf("expected two calls, got %d", len(calls))
	}
	for _, r := range calls {
		if r.Model != "vendor/route" || r.Effort != "high" {
			t.Fatalf("wrong profile model=%q effort=%q", r.Model, r.Effort)
		}
	}
	if r := calls[1]; r.ThreadID != "" || r.TrustedGroup || r.NativeMode != "" || len(r.ReadOnlyMCP) != 0 || !r.NoReplay {
		t.Fatal("workspace crossed draft isolation")
	}
	for _, tc := range []struct{ cmd, engine, model, effort string }{
		{"/effort default", "claude", "vendor/route", ""},
		{"/effort max", "claude", "vendor/route", "max"},
		{"/model default", "claude", "", "max"},
		{"/agent default", "", "", ""},
		{"/model default", "", "", ""},
	} {
		admin(tc.cmd)
		g, err := b.store.GetGroup("draft")
		if err != nil || g.Agent != tc.engine || g.Model != tc.model || g.Effort != tc.effort {
			t.Fatalf("incorrect override after %s", tc.cmd)
		}
	}
}

func TestModelQueriesAndRepeatedSelectionPreserveOverrides(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, a, send := draftHarness(t, nil, func(agent.TurnRequest) string { return "ok" })
	admin := func(cmd string) string { return send("admin1", cmd) }
	admin("/init")
	admin("/agent claude vendor/route low")
	before, _ := b.store.GetGroup("draft")
	for _, cmd := range []string{"/model list", "/model HELP", "/effort list", "/effort help", "/agent help", "/agent claude", "/claude", "/agent claude help", "/claude LIST", "/agent claude list high"} {
		got := admin(cmd)
		if !strings.Contains(got, "claude") || strings.Contains(got, "切换为") {
			t.Fatalf("%s unexpectedly changed group or failed: %s", cmd, got)
		}
		g, err := b.store.GetGroup("draft")
		if err != nil || g.Epoch != before.Epoch || g.Model != "vendor/route" || g.Effort != "low" {
			t.Fatalf("query modified the selection: %s", cmd)
		}
	}
	send("member", "验证当前模型")
	if calls := a.snapshotCalls(); len(calls) != 1 || calls[0].Model != "vendor/route" || calls[0].Effort != "low" {
		t.Fatal("query changed the dispatched model")
	}
	for _, tc := range []struct{ cmd, model, effort string }{
		{"/model set list", "list", "low"},
		{"/model set help", "help", "low"},
		{"/model set --help", "help", "low"},
		{"/model set default", "default", "low"},
		{"/agent claude other", "other", "low"},
		{"/agent claude default", "", "low"},
		{"/agent claude other default", "other", ""},
	} {
		got := admin(tc.cmd)
		g, err := b.store.GetGroup("draft")
		if err != nil || g.Model != tc.model || g.Effort != tc.effort {
			t.Fatalf("wrong selection after %s: %s", tc.cmd, got)
		}
	}
}

func TestModelSourceOnlyChangePreservesTaskAndThread(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	started, release := make(chan struct{}), make(chan struct{})
	b, a, tr := newScenarioHarness(t, func(ctx context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		if req.PromptInput.Question == "active" {
			close(started)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
			}
		}
		return &agent.TurnResult{ThreadID: "thread-123", Answer: "answer"}, nil
	}, func(c *config.Config) {
		c.GroupMode = "native-full"
		c.Agents.Claude.Model = "vendor/route"
		c.Agents.Claude.Effort = "high"
	})
	send := chatCommandSender(t, b, tr)
	send("group", "admin1", "/init")
	g, _ := b.store.GetGroup("room")
	done := make(chan struct{})
	go func() {
		defer close(done)
		sendMsg(b, tr, "room", "group", "reader", "active", "active", "")
	}()
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(6 * time.Second):
			t.Fatal("turn did not reach expected state")
		}
	}
	wait(started)
	got := send("group", "admin1", "/agent claude")
	close(release)
	wait(done)
	if !strings.Contains(got, "会话未变") {
		t.Error(got)
	}
	for i, cmd := range []string{"/model vendor/route", "/model default", "/agent claude vendor/route high", "/agent default", "/init\nagent: claude"} {
		got := send("group", "admin1", cmd)
		current, err := b.store.GetGroup("room")
		if err != nil || current.Epoch != g.Epoch || !strings.Contains(got, "会话未变") {
			t.Errorf("equivalent selection %s: %v, %q", cmd, err, got)
		}
		send("group", "reader", fmt.Sprintf("follow %d", i))
		calls := a.snapshotCalls()
		if len(calls) != i+2 || calls[i+1].ThreadID != "thread-123" {
			t.Errorf("equivalent selection %s dropped active task or thread", cmd)
		}
	}
	send("group", "admin1", "/effort low")
	send("group", "reader", "after change")
	calls := a.snapshotCalls()
	if calls[len(calls)-1].ThreadID != "" || calls[len(calls)-1].Effort != "low" {
		t.Fatal("different effort must still start a fresh thread")
	}
}

func TestModelFailureHintFollowsActualSource(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	for _, test := range []struct{ err, cmd, id string }{
		{"model not found", "/model", "vendor/demo"},
		{"unsupported effort", "/effort", "high"},
	} {
		for _, source := range []string{"cli", "gateway", "override"} {
			t.Run(test.cmd+"-"+source, func(t *testing.T) {
				b, _, tr := newScenarioHarness(t, func(context.Context, agent.TurnRequest, agent.EventFunc) (*agent.TurnResult, error) {
					return nil, errors.New(test.err + " private-diagnostic")
				}, func(c *config.Config) {
					c.GroupMode = "native-full"
					if source == "gateway" {
						c.Agents.Claude.Model = "vendor/demo"
						c.Agents.Claude.Effort = "high"
					}
				})
				send := chatCommandSender(t, b, tr)
				send("group", "admin1", "/init")
				if source == "override" {
					send("group", "admin1", test.cmd+" "+test.id)
				}
				got := send("group", "reader", "test")
				want := map[string]string{"cli": "CLI", "gateway": "6 → 2", "override": test.cmd + " default"}[source]
				if !strings.Contains(got, want) || !strings.Contains(got, test.cmd) || strings.Contains(got, "private-diagnostic") ||
					(source == "gateway" && !strings.Contains(got, "/reload")) || (source != "override" && strings.Contains(got, test.cmd+" default")) {
					t.Fatal(got)
				}
			})
		}
	}
}

func TestModelFailureSafeGuidance(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	for _, tc := range []struct{ err, want string }{
		{"model not found", "/model"},
		{"invalid api key", "登录"},
		{"insufficient_quota", "额度"},
		{"binary not found", "/agent"},
		{"unsupported effort", "/effort"},
		{"rate_limit_exceeded", "限流"},
	} {
		t.Run(tc.err, func(t *testing.T) {
			b, _, tr := newScenarioHarness(t, func(context.Context, agent.TurnRequest, agent.EventFunc) (*agent.TurnResult, error) {
				return nil, errors.New(tc.err + " sensitive diagnostic")
			}, func(c *config.Config) { c.GroupMode = "native-full" })
			sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
			sendMsg(b, tr, "room", "group", "admin1", "q", "分析退款代码", "")
			if got := tr.latest(); !strings.Contains(got, tc.want) || strings.Contains(got, "sensitive") {
				t.Errorf("unsafe or missing guidance: %s", got)
			}
		})
	}
}

type gatedModelCheck struct {
	*scenarioAdapter
	started chan struct{}
	resume  chan struct{}
}

func (a gatedModelCheck) Check(ctx context.Context) agent.CheckStatus {
	close(a.started)
	select {
	case <-a.resume:
		return agent.CheckStatus{Name: a.name, Available: true}
	case <-ctx.Done():
		return agent.CheckStatus{Name: a.name}
	}
}

func TestModelPreflightDoesNotHoldRoomOrOverwriteConcurrentSelection(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, _, tr := newScenarioHarness(t, nil)
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	probe := gatedModelCheck{&scenarioAdapter{name: "codex"}, make(chan struct{}), make(chan struct{})}
	b.engine.Register(probe)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	msg := &wecom.IncomingMessage{BotName: "main", ChatType: "group", ChatID: "room", UserID: "admin1"}
	done := make(chan string, 1)
	go func() { done <- b.handleModelCommand(ctx, msg, "/agent", "codex") }()
	select {
	case <-probe.started:
	case <-ctx.Done():
		t.Fatal("probe did not start")
	}
	room := b.room("room")
	if !room.mu.TryLock() {
		t.Fatal("CLI probe held the room lock")
	}
	room.mu.Unlock()
	b.handleModelCommand(ctx, msg, "/model", "vendor/active")
	close(probe.resume)
	select {
	case got := <-done:
		if !strings.Contains(got, "变化") {
			t.Fatal(got)
		}
	case <-ctx.Done():
		t.Fatal("probe did not return")
	}
	g, err := b.store.GetGroup("room")
	if err != nil || g.Agent != "claude" || g.Model != "vendor/active" {
		t.Fatal("stale result changed model")
	}
}
