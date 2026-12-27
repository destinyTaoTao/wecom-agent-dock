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
	for _, change := range []string{"grant", "admin", "mcp", "model", "pending"} {
		t.Run(change, func(t *testing.T) {
			const marker = "prior-private-answer"
			b, a, tr := newScenarioHarness(t, func(_ context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
				if change == "grant" && len(r.GrantedSkills) != 1 {
					t.Error("turn did not have the temporary grant")
				}
				return &agent.TurnResult{ThreadID: "original", Answer: marker}, nil
			}, func(c *config.Config) {
				c.DMPolicy = "open"
				c.DelegableSkills = []string{"query-details"}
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
			if change == "admin" {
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
			}
			sendMsg(b, tr, chat, kind, user, "recover", cmd, "")
			if calls := len(a.snapshotCalls()); calls != 1 || strings.Contains(tr.latest(), marker) != (change == "model") {
				t.Fatalf("mismatched replay or CLI invocation count: %d, %s", calls, tr.latest())
			}
		})
	}
}
