package bot

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"gopkg.in/yaml.v3"
)

func TestNativeTargetFollowsTheConversation(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.GroupMode, c.DMPolicy = "native-full", "open"
		s := c.ReadOnlyMCP["toolbox-sit3"]
		s.Scopes = append(s.Scopes, "三套")
		c.ReadOnlyMCP["toolbox-sit3"] = s
	})
	send := func(user, id, text string) { sendMsg(b, tr, "room", "group", user, id, text, "") }
	send("admin1", "init", "/init")
	send("admin1", "default", "/env 六套")
	send("alice", "explicit", "查 SIT-2 的订单")
	if _, err := b.ws.AppendFAQ("room", "常见问题", "历史信息提到了 SIT6", "管理员"); err != nil {
		t.Fatal(err)
	}
	send("alice", "follow", "看看对应的流水")
	send("alice", "no-default", "别用默认环境，继续查这笔订单")
	send("bob", "separate", "查数据库")
	send("bob", "exclude", "不要查 SIT6")
	send("bob", "still-excluded", "再看看流水")
	send("alice", "reset", "切回默认环境")
	send("alice", "change", "查三套日志")
	send("alice", "both", "对比测试2和 SIT6")
	send("admin1", "rebind", "/env 五套")
	send("alice", "after", "再查数据库")
	calls := a.snapshotCalls()
	want := []string{"sit2", "sit2", "sit2", "sit6", "", "", "sit6", "sit3", "sit2,sit6", "sit5"}
	if len(calls) != len(want) {
		t.Fatalf("got %d native turns", len(calls))
	}
	for i, r := range calls {
		if got := strings.Join(r.NativeEnvs, ","); got != want[i] || r.NativeEnvs == nil || len(r.ReadOnlyMCP) > 0 {
			t.Errorf("turn %d targets %q, want %q", i+1, got, want[i])
		}
	}
}

func TestNativeDevelopmentEnvironment(t *testing.T) {
	cfg, err := config.Parse([]byte("group_mode: native-full\nnative_dev_sit: 8\n"))
	if err != nil {
		t.Fatal(err)
	}
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.GroupMode, c.NativeDevSIT, c.ReadOnlyMCP = cfg.GroupMode, cfg.NativeDevSIT, nil
	})
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	sendMsg(b, tr, "room", "group", "admin1", "env", "/env SIT3", "")
	for _, tc := range []struct{ id, text, want string }{
		{"first", "查二套活动", "sit2"},
		{"switch", "查开发环境这条记录", "sit8"},
		{"follow", "还有对应流水吗", "sit8"},
		{"exclude", "排除开发环境，查 SIT2", "sit2"},
		{"branch", "比较 dev 分支的改动", "sit2"},
	} {
		sendMsg(b, tr, "room", "group", "alice", tc.id, tc.text, "")
		calls := a.snapshotCalls()
		if len(calls) == 0 || calls[len(calls)-1].PromptInput.Question != tc.text {
			t.Fatalf("missing or changed question %q", tc.text)
		}
		if got := strings.Join(calls[len(calls)-1].NativeEnvs, ","); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestNativeGroupAdmissionAndResume(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.GroupMode = "native-full"
		c.DMPolicy = "open"
		c.AdminGroupTakeover = true
		c.ReadOnlySkills = map[string]string{"missing": "no mirror"}
		c.ReadOnlySkillTriggers = map[string][]string{"missing": {"订单"}}
		c.Agents.Claude.AdminInjectReadOnlyMCP = true
		c.Access.RawRoles = []string{"qa"}
		c.Access.Users = map[string]string{"alice": "qa"}
	})
	send := func(user, id, body string) { sendMsg(b, tr, "room", "group", user, id, body, "") }
	send("alice", "early", "查订单")
	send("admin1", "init", "/init")
	send("admin1", "env", "/env 五套")
	send("alice", "query", "查订单")
	send("alice", "next", "继续看日志")
	send("bob", "another", "查订单")
	send("admin1", "deny", "/deny bob")
	send("bob", "blocked", "查订单")
	send("alice", "exec", "/exec 查询")
	send("alice", "engine", "/agent codex")
	calls := a.snapshotCalls()
	if len(calls) != 3 {
		t.Fatalf("expected three admitted native turns, got %d", len(calls))
	}
	for _, r := range calls {
		if r.NativeMode != config.NativeFull || r.PromptInput.IsAdmin || r.AdminElevated || len(r.ReadOnlyMCP) > 0 || len(r.SkillDirs) > 0 || strings.Contains(r.UserPrompt, "只读 MCP") || !strings.Contains(r.UserPrompt, "SIT5") || r.WorkDir != b.config().ProjectRoot {
			t.Fatalf("wrong native execution or environment, %s", r.PromptInput.ActiveEnvNote)
		}
	}
	if !calls[0].PromptInput.OriginalBusiness || calls[2].PromptInput.OriginalBusiness {
		t.Fatal("display policy did not follow member identity")
	}
	if calls[0].ThreadID != "" || calls[1].ThreadID == "" || calls[2].ThreadID != "" || calls[1].SessionKey == calls[2].SessionKey {
		t.Fatal("wrong session isolation")
	}
	sendMsg(b, tr, "dm", "single", "alice", "dm", "查接口", "")
	send("admin1", "admin", "/exec 查询")
	calls = a.snapshotCalls()
	if len(calls) != 5 || calls[3].NativeMode != "" || calls[3].PromptInput.NativeGroup || len(calls[3].ReadOnlyMCP) == 0 || calls[4].NativeMode != "" || !calls[4].AdminElevated {
		t.Fatal("native settings leaked into private or admin turn")
	}
	db, err := sql.Open("sqlite", filepath.Join(b.config().DataDir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var raw string
	var details store.AuditDetails
	if err := db.QueryRow("SELECT details FROM audit_logs WHERE msgid='query'").Scan(&raw); err != nil || json.Unmarshal([]byte(raw), &details) != nil || details.NativeMode != "native-full" {
		t.Fatal("audit lost execution mode")
	}
}

func setTestGroupMode(t *testing.T, b *Bot, mode string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := *b.config()
	cfg.GroupMode = mode
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	b.SetConfigPath(path)
	if _, err = b.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
}

func TestNativeModeChangeFencesActiveQueuedAndCachedTurns(t *testing.T) {
	for _, pair := range [][2]string{{"restricted", "native-full"}, {"native-full", "trusted"}, {"native", "native-full"}} {
		t.Run(pair[0]+"-to-"+pair[1], func(t *testing.T) {
			started := make(chan struct{})
			b, a, tr := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
				if r.PromptInput.Question == "slow" {
					close(started)
					<-ctx.Done()
					return &agent.TurnResult{Answer: "discarded"}, ctx.Err()
				}
				return &agent.TurnResult{ThreadID: "old-id", Answer: "previous-answer"}, nil
			}, func(c *config.Config) { c.GroupMode = pair[0] })
			send := func(id string) { sendMsg(b, tr, "room", "group", "alice", id, id, "") }
			sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
			send("cached")
			done := make(chan struct{}, 2)
			go func() { send("slow"); done <- struct{}{} }()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("active request not dispatched")
			}
			go func() { send("queued"); done <- struct{}{} }()
			deadline := time.Now().Add(2 * time.Second)
			for b.sched.Stats("room").QueuedInChat == 0 {
				if time.Now().After(deadline) {
					t.Fatal("second request did not queue")
				}
				time.Sleep(5 * time.Millisecond)
			}
			setTestGroupMode(t, b, pair[1])
			for range 2 {
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					b.sched.CancelChat("room")
					t.Fatal("policy change did not stop the old request")
				}
			}
			send("/last")
			if len(a.snapshotCalls()) != 2 || strings.Contains(tr.latest(), "previous-answer") {
				t.Fatal("old message was elevated or prior response recovered")
			}
			send("fresh")
			calls := a.snapshotCalls()
			if len(calls) != 3 || calls[2].ThreadID != "" || calls[2].NativeMode != b.config().NativeGroupMode() {
				t.Fatal("post-reload request reused previous access")
			}
		})
	}
}

func TestNativeCommandsReportActualPolicy(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.GroupMode = "native-full"
		c.ReadOnlyMCP = nil
		c.DelegableSkills = []string{"demo"}
	})
	b.engine.Register(&scenarioAdapter{name: "codex"})
	b.engine.Register(&scenarioAdapter{name: "scoped-only"})
	for i, tc := range []struct{ who, text, want string }{
		{"admin1", "/init", "native-full"},
		{"admin1", "/env staging-eu", "STAGING-EU"},
		{"admin1", "/env SIT3-SIT5", "请填写一个环境名"},
		{"admin1", "/env", "STAGING-EU"},
		{"alice", "/status", "native-full"},
		{"admin1", "/help", "原生"},
		{"admin1", "/grant demo", "不生效"},
		{"admin1", "/grants", "不生效"},
		{"admin1", "/agent scoped-only", "不支持"},
		{"admin1", "/init 引擎：scoped-only", "不支持"},
		{"admin1", "/agent", "claude"},
		{"admin1", "/off", "关闭"},
		{"admin1", "/on", "native-full"},
	} {
		sendMsg(b, tr, "demo", "group", tc.who, string(rune('a'+i)), tc.text, "")
		got := tr.latest()
		if !strings.Contains(got, tc.want) || strings.Contains(got, "严格只读隔离") || strings.Contains(got, "挂载对应的只读 MCP") || strings.Contains(got, "/grant ") {
			t.Errorf("%s: expected %s, got %.120s", tc.text, tc.want, got)
		}
	}
	if len(a.snapshotCalls()) > 0 {
		t.Fatal("a policy command reached the model")
	}
}

func TestQueuedTurnFencedOnNonNativePolicyReload(t *testing.T) {
	started := make(chan struct{})
	b, a, tr := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		if r.PromptInput.Question == "slow" {
			close(started)
			<-ctx.Done()
			return &agent.TurnResult{Answer: "discarded"}, ctx.Err()
		}
		return &agent.TurnResult{ThreadID: "tid-1", Answer: "ok"}, nil
	}, func(c *config.Config) { c.GroupMode = "restricted" })

	send := func(id string) { sendMsg(b, tr, "room", "group", "alice", id, id, "") }
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")

	done := make(chan struct{}, 2)
	go func() { send("slow"); done <- struct{}{} }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("active request not dispatched")
	}
	go func() { send("queued"); done <- struct{}{} }()
	deadline := time.Now().Add(2 * time.Second)
	for b.sched.Stats("room").QueuedInChat == 0 {
		if time.Now().After(deadline) {
			t.Fatal("second request did not queue")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Reload from restricted -> trusted (both have nativeMode == ""); queued turn must be fenced.
	setTestGroupMode(t, b, "trusted")
	for range 2 {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			b.sched.CancelChat("room")
			t.Fatal("policy change did not stop queued/active turns")
		}
	}
	if len(a.snapshotCalls()) != 1 {
		t.Fatalf("queued turn escaped restricted->trusted policy fence: calls=%d", len(a.snapshotCalls()))
	}
}

func TestNativeStaleSessionClearsDeadThread(t *testing.T) {
	turn := 0
	b, a, tr := newScenarioHarness(t, func(_ context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		turn++
		switch turn {
		case 1:
			return &agent.TurnResult{ThreadID: "dead-thread", Answer: "first ok"}, nil
		case 2:
			return &agent.TurnResult{}, agent.ErrStaleSession
		default:
			return &agent.TurnResult{ThreadID: "fresh-thread", Answer: "recovered ok"}, nil
		}
	}, func(c *config.Config) { c.GroupMode = "native-full" })

	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	sendMsg(b, tr, "room", "group", "alice", "m1", "第一个问题", "")
	sendMsg(b, tr, "room", "group", "alice", "m2", "第二个问题", "")
	if !strings.Contains(tr.latest(), "原生会话已失效") {
		t.Fatalf("expected stale session notice, got %q", tr.latest())
	}
	// Third ordinary message (without "新问题") must start a fresh session instead of retrying dead-thread.
	sendMsg(b, tr, "room", "group", "alice", "m3", "第三个问题", "")
	calls := a.snapshotCalls()
	if len(calls) != 3 {
		t.Fatalf("expected 3 calls (no auto replay on stale), got %d", len(calls))
	}
	if calls[1].ThreadID != "dead-thread" {
		t.Fatalf("call 2 should have attempted dead-thread, got %q", calls[1].ThreadID)
	}
	if calls[2].ThreadID != "" {
		t.Fatalf("call 3 reused dead thread %q instead of fresh session", calls[2].ThreadID)
	}
}

func TestNativeDirtyWorktreeDoesNotBrickGroupAndPrunesOnSwitch(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "orders")
	runGitCmd := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCmd(repo, "init", "-b", "main")
	runGitCmd(repo, "config", "user.email", "test@example.com")
	runGitCmd(repo, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(repo, "add", ".")
	runGitCmd(repo, "commit", "-m", "v1")
	runGitCmd(repo, "checkout", "-b", "feat/v2")
	if err := os.WriteFile(filepath.Join(repo, "v2.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(repo, "add", ".")
	runGitCmd(repo, "commit", "-m", "v2")
	runGitCmd(repo, "checkout", "main")

	b, _, tr := newScenarioHarness(t, func(_ context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		// Simulate native-full tool execution creating scratch files inside the detached worktree.
		if err := os.WriteFile(filepath.Join(r.WorkDir, "scratch.tmp"), []byte("temp"), 0o644); err != nil {
			return nil, err
		}
		return &agent.TurnResult{ThreadID: "t1", Answer: "done"}, nil
	}, func(c *config.Config) {
		c.GroupMode = "native-full"
		c.Repos = map[string]string{"orders": repo}
	})

	sendMsg(b, tr, "room", "group", "admin1", "init", "/init orders main", "")
	g1, _ := b.store.GetGroup("room")
	if g1 == nil || g1.WorktreePath == "" {
		t.Fatalf("init did not create worktree: %q", tr.latest())
	}
	wtMain := g1.WorktreePath

	// Turn 1 dirties the detached worktree; post-turn cleanup must restore it cleanly.
	sendMsg(b, tr, "room", "group", "alice", "q1", "排查问题", "")
	if !strings.Contains(tr.latest(), "done") {
		t.Fatalf("turn 1 failed: %q", tr.latest())
	}
	if _, err := os.Stat(filepath.Join(wtMain, "scratch.tmp")); !os.IsNotExist(err) {
		t.Fatal("post-turn native cleanup did not remove scratch file")
	}

	// Even if a file is left dirty on disk (e.g. after a crash), turn 2 and /sync must not brick.
	if err := os.WriteFile(filepath.Join(wtMain, "leftover.tmp"), []byte("crash"), 0o644); err != nil {
		t.Fatal(err)
	}
	sendMsg(b, tr, "room", "group", "alice", "q2", "再次排查", "")
	if !strings.Contains(tr.latest(), "done") {
		t.Fatalf("turn 2 bricked on dirty worktree: %q", tr.latest())
	}
	if err := os.WriteFile(filepath.Join(wtMain, "leftover2.tmp"), []byte("crash"), 0o644); err != nil {
		t.Fatal(err)
	}
	sendMsg(b, tr, "room", "group", "admin1", "sync", "/sync", "")
	if !strings.Contains(tr.latest(), "同步完成") {
		t.Fatalf("/sync bricked on dirty worktree: %q", tr.latest())
	}

	// Adding another branch must preserve the primary checkout. A replacement
	// via /init still prunes superseded trees and keeps the requested one.
	sendMsg(b, tr, "room", "group", "admin1", "add", "/project add orders feat/v2", "")
	g2, _ := b.store.GetGroup("room")
	if g2 == nil || g2.WorktreePath != wtMain || len(g2.Projects) != 1 ||
		g2.Projects[0].Branch != "feat/v2" || g2.Projects[0].Dir == wtMain {
		t.Fatalf("adding a branch replaced the primary: %q", tr.latest())
	}
	if _, err := os.Stat(wtMain); err != nil {
		t.Fatal("main worktree was pruned by /project add")
	}
	wtV2 := g2.Projects[0].Dir
	sendMsg(b, tr, "room", "group", "admin1", "switch", "/init orders feat/v2", "")
	g3, _ := b.store.GetGroup("room")
	if g3 == nil || g3.WorktreePath != wtV2 || len(g3.Projects) != 0 {
		t.Fatalf("branch switch failed: %q", tr.latest())
	}
	if _, err := os.Stat(wtMain); !os.IsNotExist(err) {
		t.Fatal("superseded main worktree was not pruned after branch switch")
	}

	// /dir reset must prune the remaining detached worktree.
	sendMsg(b, tr, "room", "group", "admin1", "dirreset", "/dir reset", "")
	if _, err := os.Stat(wtV2); !os.IsNotExist(err) {
		t.Fatal("detached worktree was not pruned after /dir reset")
	}
}

func TestFailedResumeNeverReplacesOriginalThread(t *testing.T) {
	r := &agent.TurnResult{ThreadID: "new", ToolCalls: 1}
	if failedTurnHasProgress(r, "original") || !failedTurnHasProgress(r, "") || !failedTurnHasProgress(r, "new") {
		t.Fatal("interrupted turns should recover only a fresh or matching thread")
	}
}

func TestNativeUnsupportedDraftExplainsManualAlternative(t *testing.T) {
	b, _, tr := newScenarioHarness(t, nil, func(c *config.Config) { c.GroupMode = "native" })
	for _, name := range []string{"dsh", "zcode"} {
		if err := b.store.UpsertGroup(&store.Group{ChatID: name, Agent: name, Enabled: true, Epoch: 1}); err != nil {
			t.Fatal(err)
		}
		sendMsg(b, tr, name, "group", "admin1", "draft-"+name, "/init ai 这个群用于查询订单详情", "")
		if reply := tr.latest(); !strings.Contains(reply, "不支持") || !strings.Contains(reply, "/init template") || strings.Contains(reply, "登录") {
			t.Fatalf("%s gave misleading advice: %s", name, reply)
		}
	}
}

func TestNativeOnlyRoomAfterSwitchToControlledMode(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) { c.GroupMode = "restricted" })
	send := func(id, text string) { sendMsg(b, tr, "room", "group", "admin1", id, text, "") }
	send("init", "/init")
	g, err := b.store.GetGroup("room")
	if err != nil || g == nil {
		t.Fatal(err)
	}
	g.Agent = "pi"
	if err := b.store.UpsertGroup(g); err != nil {
		t.Fatal(err)
	}
	for id, body := range []string{"/status", "/agent pi", "/on", "/init"} {
		send(string(rune('a'+id)), body)
		if !strings.Contains(tr.latest(), "不支持受控群模式") {
			t.Fatalf("%s did not explain the incompatible selection: %.140s", body, tr.latest())
		}
	}
	send("no-native", "test question")
	if !strings.Contains(tr.latest(), "无法用于受控会话") || len(a.snapshotCalls()) != 0 {
		t.Fatal("unsafe fallback", tr.latest())
	}
	send("switch", "/agent claude")
	send("recover", "test question")
	if len(a.snapshotCalls()) != 1 {
		t.Fatalf("unable to recover through /agent: %.160s", tr.latest())
	}
}
