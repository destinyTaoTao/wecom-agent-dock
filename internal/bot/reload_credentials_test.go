package bot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func TestReplyFilterTracksProviderHomesAndRotation(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	cfg := config.DefaultConfig()
	cfg.Agents.Codex.Env = map[string]string{"CODEX_HOME": filepath.Join(home, "other-codex")}
	cfg.Agents.Claude.Env = map[string]string{"CLAUDE_CONFIG_DIR": filepath.Join(home, "other-claude")}
	files := []string{
		filepath.Join(home, "other-codex", "auth.json"),
		filepath.Join(home, "other-claude", ".credentials.json"),
		filepath.Join(home, "host-claude", "settings.json"),
		filepath.Join(home, ".codex", "auth.json"),
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Dir(files[2]))
	write := func(path, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"tokens":{"refreshToken":%q}}`, value)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for i, path := range files {
		write(path, fmt.Sprintf("forest-marker-%d", i))
	}
	b := &Bot{credentialFilter: credentialFilter(cfg, nil)}
	const sample = "forest-marker-0 forest-marker-1 forest-marker-2 forest-marker-3"
	if got := b.replyText(sample, true); strings.Contains(got, "forest-") {
		t.Error("bare value from a non-default CLI home reached the reply")
	}
	write(files[3], "autumn-marker-3")
	write(filepath.Join(home, "other-claude", "settings.json"), "newly-created-value")
	for _, raw := range []bool{false, true} {
		if got := b.replyText(sample+" autumn-marker-3 newly-created-value", raw); strings.Count(got, "[REDACTED]") != 6 {
			t.Error("output must filter old, refreshed and newly created provider credentials")
		}
	}
}

func TestCredentialsAreRecheckedOnCompletion(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	path := filepath.Join(home, ".credentials.json")
	stamp := time.Unix(1700000000, 0)
	write := func(value string) error {
		if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"refreshToken":%q}`, value)), 0600); err != nil {
			return err
		}
		return os.Chtimes(path, stamp, stamp)
	}
	if err := write("opaque-value-old"); err != nil {
		t.Fatal(err)
	}
	b, _, tr := newScenarioHarness(t, func(context.Context, agent.TurnRequest, agent.EventFunc) (*agent.TurnResult, error) {
		// In-place rewrite on a volume with coarse timestamp resolution.
		if err := write("opaque-value-new"); err != nil {
			return nil, err
		}
		return &agent.TurnResult{ThreadID: "fresh", Answer: "opaque-value-old opaque-value-new"}, nil
	})
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	for _, question := range []string{"question", "/last"} {
		sendMsg(b, tr, "room", "group", "user", question, question, "")
		answer := tr.latest()
		if strings.Contains(answer, "opaque-value") || strings.Count(answer, "[REDACTED]") != 2 {
			t.Error("final and cached answers must hide both generations of credentials")
		}
	}
}

func TestRevokedAdministratorCannotUseStaleCommandAdmission(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, _, tr := newScenarioHarness(t, nil)
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	msg := &wecom.IncomingMessage{ChatID: "room", ChatType: "group", BotName: "main", UserID: "admin1"}
	admitted := b.IsAdmin(msg.UserID)
	cfg := *b.config()
	cfg.Admins = []string{"admin2"}
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw, err := yaml.Marshal(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	b.SetConfigPath(path)
	if _, err := b.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	if !admitted || b.IsAdmin(msg.UserID) {
		t.Fatal("fixture must revoke the original administrator")
	}
	if _, err := b.reloadConfig(msg.UserID, msg.BotName); err == nil {
		t.Fatal("revoked administrator was allowed to reload after waiting")
	}
	if answer := b.handleCommand(t.Context(), msg, parsedCmd{name: "/off"}, admitted); !strings.Contains(answer, "权限") {
		t.Fatal("stale admission still allowed group changes")
	}
	if g, err := b.store.GetGroup("room"); err != nil || g == nil || !g.Enabled {
		t.Fatal("a revoked administrator disabled the group")
	}
}

type pausedReloadAdapter struct {
	*scenarioAdapter
	entered chan struct{}
	release chan struct{}
	applied atomic.Bool
}

func (a *pausedReloadAdapter) ApplyConfig(config.AgentsConfig) {
	close(a.entered)
	<-a.release
	a.applied.Store(true)
}

func TestNewTurnWaitsForAdapterReload(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	a := &pausedReloadAdapter{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(a.release) })
	b, base, tr := newScenarioHarness(t, func(context.Context, agent.TurnRequest, agent.EventFunc) (*agent.TurnResult, error) {
		if !a.applied.Load() {
			t.Error("new policy dispatched to an old adapter")
		}
		return &agent.TurnResult{ThreadID: "new-thread", Answer: "reloaded-answer"}, nil
	})
	a.scenarioAdapter = base
	b.engine.Register(a)
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := *b.config()
	cfg.GroupMode = "native-full"
	raw, err := yaml.Marshal(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	b.SetConfigPath(path)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := b.ReloadConfig(); err != nil {
			t.Errorf("reload failed: %v", err)
		}
	}()
	defer func() { release(); <-done }()
	select {
	case <-a.entered:
	case <-done:
		t.Fatal("reload ended before updating the adapter")
	case <-time.After(3 * time.Second):
		t.Fatal("adapter update did not start")
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		sendMsg(b, tr, "room", "group", "alice", "during", "question", "")
	}()
	deadline := time.Now().Add(3 * time.Second)
	for b.sched.Stats("room").ActiveInChat != 1 {
		if time.Now().After(deadline) {
			t.Fatal("turn was never waiting for the adapter update")
		}
		select {
		case <-finished:
			t.Fatal("turn completed before adapter configuration was published")
		case <-time.After(time.Millisecond):
		}
	}
	release()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("turn still blocked after reload")
	}
	calls := base.snapshotCalls()
	if len(calls) != 1 || calls[0].NativeMode != config.NativeFull || !strings.Contains(tr.latest(), "reloaded-answer") {
		t.Fatal("request did not run once under the new configuration")
	}
}
