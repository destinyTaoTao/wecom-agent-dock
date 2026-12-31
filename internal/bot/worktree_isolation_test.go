package bot

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/scheduler"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func nativeSnapshotHarness(t *testing.T, fn func(context.Context, agent.TurnRequest, agent.EventFunc) (*agent.TurnResult, error)) (*Bot, *scenarioAdapter, string, string) {
	t.Helper()
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("clean"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.aux\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-b", "main"}, {"add", "."}, {"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "initial"}, {"branch", "other"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	b, a, tr := newScenarioHarness(t, fn, func(c *config.Config) {
		c.GroupMode = "native-full"
		c.Repos = map[string]string{"demo": repo}
	})
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init demo main", "")
	g, err := b.store.GetGroup("room")
	if err != nil || g == nil || g.WorktreePath == "" {
		t.Fatalf("initialization failed: %v %s", err, tr.latest())
	}
	return b, a, repo, g.WorktreePath
}

func TestNativeSyncKeepsQuestionEnvironment(t *testing.T) {
	b, a, repo, _ := nativeSnapshotHarness(t, nil)
	tr := &mockTransport{}
	sendMsg(b, tr, "room", "group", "admin1", "default", "/env SIT6", "")
	sendMsg(b, tr, "room", "group", "alice", "first", "只查 SIT3 的订单", "")
	runGitCmd(t, repo, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "update")
	rev := runGitCmd(t, repo, "rev-parse", "--short", "HEAD")
	sendMsg(b, tr, "room", "group", "admin1", "sync", "/sync", "")
	sendMsg(b, tr, "room", "group", "alice", "next", "再看一下", "")
	sendMsg(b, tr, "room", "group", "alice", "later", "还有吗", "")
	calls := a.snapshotCalls()
	if len(calls) != 3 || calls[1].ThreadID == "" || calls[2].ThreadID != calls[1].ThreadID ||
		!strings.Contains(calls[1].UserPrompt, rev) || !strings.Contains(calls[1].UserPrompt, "<updated_group_workspace>") ||
		strings.Contains(calls[2].UserPrompt, "group_workspace") {
		t.Fatal("expected a single refresh on the existing thread after sync")
	}
	if calls[1].PromptInput.ActiveEnvNote != calls[0].PromptInput.ActiveEnvNote {
		t.Fatal("new code on the same branch should not redirect an ongoing query to the group default")
	}
}

func TestNativeCheckoutIsExclusiveAndWaitCanBeStopped(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	b, a, _, dir := nativeSnapshotHarness(t, func(ctx context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		file := filepath.Join(r.WorkDir, "file.txt")
		ignored := filepath.Join(r.WorkDir, "ignored.aux")
		if raw, err := os.ReadFile(file); err != nil || string(raw) != "clean" {
			t.Errorf("agent saw a previous turn's edits: %q %v", raw, err)
		}
		if _, err := os.Stat(ignored); !os.IsNotExist(err) {
			t.Errorf("ignored residue exposed to next turn: %v", err)
		}
		if r.PromptInput.Question == "first query" {
			for _, path := range []string{file, ignored} {
				if err := os.WriteFile(path, []byte("one-turn only"), 0600); err != nil {
					return nil, err
				}
			}
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &agent.TurnResult{Answer: "done"}, nil
	})
	// Simulate an interrupted prior native turn with only ignored residue.
	if err := os.WriteFile(filepath.Join(dir, "ignored.aux"), []byte("from crash"), 0600); err != nil {
		t.Fatal(err)
	}
	send := func(user, id, text string) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			sendMsg(b, &mockTransport{}, "room", "group", user, id, text, "")
		}()
		return done
	}
	wait := func(done <-chan struct{}, label string) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("timeout: %s", label)
		}
	}
	waitSecond := func() {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			if s := b.sched.Stats("room"); s.ActiveInChat == 1 && s.QueuedInChat == 1 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("second turn not waiting on checkout")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	first := send("alice", "1", "first query")
	wait(started, "first native call")
	second := send("bob", "2", "second query")
	waitSecond()
	sendMsg(b, &mockTransport{}, "room", "group", "bob", "stop", "/stop", "")
	wait(second, "/stop while waiting")
	if len(a.snapshotCalls()) != 1 {
		t.Fatal("cancelled waiter invoked the model")
	}

	third := send("carol", "3", "third query")
	waitSecond()
	select {
	case <-third:
		t.Fatal("another turn ran before the first turn released the checkout")
	case <-time.After(100 * time.Millisecond):
	}
	unblock()
	wait(first, "first native turn completion")
	wait(third, "third native turn completion")
	if calls := a.snapshotCalls(); len(calls) != 2 || calls[1].PromptInput.Question != "third query" {
		t.Fatalf("unexpected model calls: %d", len(calls))
	}
	if !b.room("room").code.TryLock() {
		t.Fatal("worktree lock leaked")
	}
	b.room("room").code.Unlock()
}

func TestNativeCheckoutRejectsLockedAndFailedDirDoesNotPrune(t *testing.T) {
	b, a, repo, dir := nativeSnapshotHarness(t, nil)
	tr := &mockTransport{}
	other, _, err := b.ws.EnsureWorktree(t.Context(), "room", repo, "other")
	if err != nil {
		t.Fatal(err)
	}
	sendMsg(b, tr, "room", "group", "admin1", "bad-dir", "/dir does-not-exist", "")
	if !strings.Contains(tr.latest(), "未找到") {
		t.Fatalf("expected invalid /dir: %q", tr.latest())
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("unsuccessful /dir removed checkout: %v", err)
	}

	cmd := exec.Command("git", "worktree", "lock", dir)
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("lock failed: %v %s", err, out)
	}
	sendMsg(b, tr, "room", "group", "alice", "1", "check file", "")
	if len(a.snapshotCalls()) != 0 || !strings.Contains(tr.latest(), "工作树") {
		t.Fatalf("unexpected locked tree response: %s", tr.latest())
	}
	sendMsg(b, tr, "room", "group", "admin1", "2", "/sync", "")
	if !strings.Contains(tr.latest(), "同步失败") {
		t.Fatalf("sync did not surface lock error: %s", tr.latest())
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}

func TestNativeCheckoutOnlyPlainLastSkipsSerialization(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	b, a, _, _ := nativeSnapshotHarness(t, func(ctx context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		if r.PromptInput.Question == "slow" {
			close(started)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
			}
		}
		return &agent.TurnResult{Answer: "saved-" + r.PromptInput.Question}, nil
	})
	sendMsg(b, &mockTransport{}, "room", "group", "bob", "seed", "earlier", "")
	var running sync.WaitGroup
	unblock := sync.OnceFunc(func() { close(release) })
	defer func() {
		b.sched.CancelChat("room")
		unblock()
		running.Wait()
	}()
	send := func(user, id string, msg wecom.IncomingMessage) <-chan string {
		msg.BotName, msg.ChatID, msg.ChatType, msg.UserID, msg.MsgID = "main", "room", "group", user, id
		msg.ReplyCtx = wecom.ReplyContext{ReqID: id, ChatID: "room", ChatType: "group", UserID: user}
		done := make(chan string, 1)
		running.Add(1)
		go func() {
			defer running.Done()
			tr := &mockTransport{}
			b.HandleMessage(t.Context(), tr, &msg)
			done <- tr.latest()
		}()
		return done
	}
	expect := func(done <-chan string, want string) {
		t.Helper()
		select {
		case reply := <-done:
			if !strings.Contains(reply, want) {
				t.Fatalf("expected %q in %q", want, reply)
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("timeout waiting for %q, scheduler: %+v", want, b.sched.Stats("room"))
		}
	}
	waitQueued := func(count int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			stats := b.sched.Stats("room")
			if stats.ActiveInChat == 1 && stats.QueuedInChat == count {
				return
			}
			if stats.ActiveInChat > 1 || time.Now().After(deadline) {
				t.Fatalf("expected one active and %d queued: %+v", count, stats)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	first := send("alice", "active", wecom.IncomingMessage{Text: "slow"})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("native turn did not start")
	}
	last := wecom.IncomingMessage{Text: " /last\n"}
	own := send("alice", "own", last)
	waitQueued(1)
	// The same user's /last must wait. Another user's /last still needs
	// capacity, but can proceed as soon as a normal group slot opens.
	opts := scheduler.Options{MaxGlobal: 3, MaxPerGroup: 1, MaxQueuePerUser: 3, RateLimitPerMin: 2}
	b.sched.UpdateOptions(opts)
	other := send("bob", "other", last)
	waitQueued(2)
	opts.MaxPerGroup = 3
	b.sched.UpdateOptions(opts)
	expect(other, "saved-earlier")
	expect(send("bob", "limited", last), "频繁")
	for name, msg := range map[string]wecom.IncomingMessage{
		"continue": {Text: "/continue"},
		"resume":   {Text: "／continue"},
		"fresh":    {Text: "/new /last"},
	} {
		done := send(name, name, msg)
		waitQueued(2)
		b.sched.CancelUser("room", name)
		expect(done, "取消")
	}
	// Invalid recovery requests must neither replay a cached response
	// nor start or queue a new turn, even during exclusive checkout use.
	for name, msg := range map[string]wecom.IncomingMessage{
		"quote":    {Text: "/last", HasQuote: true, QuoteText: "quoted"},
		"voice":    {Text: "/last", FromVoice: true},
		"file":     {Text: "/last", Files: []wecom.MediaAttachment{{FileName: "test.txt"}}},
		"image":    {Text: "/last", Images: []wecom.MediaAttachment{{FileName: "test.png"}}},
		"argument": {Text: "/last please"},
	} {
		expect(send(name, name, msg), "文字")
		waitQueued(1)
	}
	unblock()
	expect(first, "saved-slow")
	expect(own, "saved-slow")
	sendMsg(b, &mockTransport{}, "room", "group", "admin1", "deny", "/deny bob", "")
	expect(send("bob", "revoked", last), "未向你开放")
	if len(a.snapshotCalls()) != 2 {
		t.Fatal("cache replay or cancelled waiter started a model")
	}
}
