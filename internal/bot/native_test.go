package bot

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"gopkg.in/yaml.v3"
)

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
