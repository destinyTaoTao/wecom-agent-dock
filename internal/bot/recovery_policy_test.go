package bot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func TestRecoveryRechecksDataAccess(t *testing.T) {
	for _, change := range []string{"grant", "admin", "mcp", "model", "pending", "codex_home", "codex_model", "codex_home_dm"} {
		t.Run(change, func(t *testing.T) {
			const marker = "prior-private-answer"
			homeA := filepath.Join(t.TempDir(), "codex-a")
			homeB := filepath.Join(t.TempDir(), "codex-b")
			b, a, tr := newScenarioHarness(t, func(_ context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
				if change == "grant" && len(r.GrantedSkills) != 1 {
					t.Error("turn did not have the temporary grant")
				}
				return &agent.TurnResult{ThreadID: "original", Answer: marker}, nil
			}, func(c *config.Config) {
				c.DMPolicy = "open"
				c.DelegableSkills = []string{"query-details"}
				if change == "codex_home" || change == "codex_model" || change == "codex_home_dm" {
					c.GroupMode = "trusted"
					c.Agents.Codex.CodexHome = homeA
				}
			})
			path := filepath.Join(t.TempDir(), "test.yaml")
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
			chat, kind, user := "g", "group", "alice"
			if change == "admin" || change == "codex_home_dm" {
				chat, kind, user = "admin1", "single", "admin1"
			} else {
				sendMsg(b, tr, chat, kind, "admin1", "init", "/init", "")
			}
			if change == "grant" {
				if err := b.store.SetKV(skillGrantKey(chat), "[{\"skill\":\"query-details\"}]"); err != nil {
					t.Fatal(err)
				}
			}
			cmd := "/last"
			if change == "pending" {
				b.HandleMessage(context.Background(), &faultTransport{reject: true}, &wecom.IncomingMessage{
					BotName: "main", ChatID: chat, ChatType: kind, UserID: user, MsgID: "ask", Text: "查订单",
					ReplyCtx: wecom.ReplyContext{ReqID: "ask", ChatID: chat, ChatType: kind, UserID: user},
				})
				cmd = "/continue"
			} else {
				sendMsg(b, tr, chat, kind, user, "ask", "查订单", "")
				if !strings.Contains(tr.latest(), marker) {
					t.Fatal(tr.latest())
				}
			}
			switch change {
			case "admin":
				cfg.Admins = []string{"another"}
				reload()
			case "grant":
				sendMsg(b, tr, chat, kind, "admin1", "revoke", "/revoke query-details", "")
				if !strings.Contains(tr.latest(), "已撤销") {
					t.Fatal(tr.latest())
				}
			case "mcp", "pending":
				cfg.ReadOnlyMCP = nil
				reload()
			case "model":
				cfg.Agents.Claude.Model = "next"
				reload()
			case "codex_home", "codex_home_dm":
				cfg.Agents.Codex.CodexHome = homeB
				reload()
			case "codex_model":
				cfg.Agents.Codex.Model = "gpt-next"
				reload()
			}
			sendMsg(b, tr, chat, kind, user, "recover", cmd, "")
			wantReplay := change == "model" || change == "codex_model" || change == "codex_home_dm"
			if calls := len(a.snapshotCalls()); calls != 1 || strings.Contains(tr.latest(), marker) != wantReplay {
				t.Fatalf("mismatched replay or CLI invocation count for %s: %d, %s", change, calls, tr.latest())
			}
			if change == "codex_home" || change == "codex_model" || change == "codex_home_dm" {
				sendMsg(b, tr, chat, kind, user, "followup", "继续排查订单", "")
				calls := a.snapshotCalls()
				if len(calls) != 2 {
					t.Fatalf("expected follow-up call, got %d", len(calls))
				}
				if change == "codex_home" && calls[1].ThreadID != "" {
					t.Fatalf("expected old Claude ThreadID to be invalidated after codex_home change, got %q", calls[1].ThreadID)
				}
				if (change == "codex_model" || change == "codex_home_dm") && calls[1].ThreadID != "original" {
					t.Fatalf("expected Claude ThreadID preserved after %s, got %q", change, calls[1].ThreadID)
				}
			}
		})
	}
}

func TestClaudeTrustedGroupCodexHomeReloadCancelsInFlightTurn(t *testing.T) {
	homeA := filepath.Join(t.TempDir(), "codex-home-a")
	homeB := filepath.Join(t.TempDir(), "codex-home-b")
	entered := make(chan struct{})
	b, _, tr := newScenarioHarness(t, func(ctx context.Context, _ agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		close(entered)
		<-ctx.Done()
		return &agent.TurnResult{ThreadID: "t-stale", Answer: "stale-skill-source-answer"}, ctx.Err()
	}, func(c *config.Config) {
		c.GroupMode = "trusted"
		c.Agents.Codex.CodexHome = homeA
	})
	path := filepath.Join(t.TempDir(), "test.yaml")
	b.SetConfigPath(path)
	cfg := *b.config()
	writeReload := func() {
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
	writeReload()
	sendMsg(b, tr, "g-th", "group", "admin1", "init", "/init", "")

	done := make(chan struct{})
	go func() {
		defer close(done)
		sendMsg(b, tr, "g-th", "group", "alice", "ask-1", "查一下技能数据", "")
	}()
	<-entered
	cfg.Agents.Codex.CodexHome = homeB
	writeReload()
	<-done

	if strings.Contains(tr.latest(), "stale-skill-source-answer") {
		t.Fatalf("in-flight turn delivered stale answer across codex_home reload: %q", tr.latest())
	}
}
