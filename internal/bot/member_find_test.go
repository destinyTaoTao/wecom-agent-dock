package bot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func TestMemberFindOnlyReturnsVerifiedFieldsInAdminDM(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, a, tr := newScenarioHarness(t, nil, func(cfg *config.Config) {
		cfg.Access.WeComCLI = "wecom-cli"
		cfg.DMPolicy = "open"
	})
	calls := 0
	b.positions.search = func(ctx context.Context, bin, keyword string) ([]byte, error) {
		calls++
		deadline, set := ctx.Deadline()
		if !set || time.Until(deadline) > 4*time.Second || bin != "wecom-cli" || keyword != "林 示例" {
			t.Fatal("incorrect search parameters or timeout")
		}
		return []byte(`{"data":{"users":[{"name":"林示例","userid":"u01","position":"private-position","mobile":"private-mobile"},{"name":"林示例","userid":"u02"}]}}`), nil
	}
	const text = "/member find 林 示例"
	sendMsg(b, tr, "room", "group", "admin1", "g", text, "")
	sendMsg(b, tr, "usr", "single", "usr", "ordinary", text, "")
	sendMsg(b, tr, "admin1", "single", "admin1", "quote", text, "quoted")
	for _, msg := range []*wecom.IncomingMessage{
		{MsgID: "voice", FromVoice: true},
		{MsgID: "media", Files: []wecom.MediaAttachment{{FileName: "sample"}}},
	} {
		msg.BotName, msg.ChatID, msg.ChatType, msg.UserID, msg.Text = "main", "admin1", "single", "admin1", text
		b.HandleMessage(t.Context(), tr, msg)
	}
	for i, query := range []string{"", "user\n/allow u01", strings.Repeat("林", 65), "@name", "*"} {
		sendMsg(b, tr, "admin1", "single", "admin1", fmt.Sprint(i), "/member find "+query, "")
	}
	b.positions.probes.Lock()
	sendMsg(b, tr, "admin1", "single", "admin1", "scan", text, "")
	b.positions.probes.Unlock()
	if calls != 0 || len(a.snapshotCalls()) != 0 {
		t.Fatal("forbidden input or active QR allowed directory access")
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "find-ok", text, "")
	got := tr.latest()
	if calls != 1 || !strings.Contains(got, "林示例") || !strings.Contains(got, "u01") || !strings.Contains(got, "u02") ||
		strings.Contains(got, "private-") || !strings.Contains(got, "未授权") || len(a.snapshotCalls()) != 0 {
		t.Fatal("lookup returned extra fields, hid legitimate candidates or ran the agent")
	}
	for _, id := range []string{"u01", "u02", "find"} {
		if v, err := b.store.GetKV(memberKey(id)); err != nil || v != "" || b.IsAdmin(id) {
			t.Fatal("search changed a role")
		}
	}
	assertMemberFindAudit(t, b, "find-ok")
	sendMsg(b, tr, "admin1", "single", "admin1", "literal-id", "/member id:find qa", "")
	if v, err := b.store.GetKV(memberKey("find")); err != nil || v != "qa" || calls != 1 {
		t.Fatal("explicit ID should bypass search")
	}
}

func assertMemberFindAudit(t *testing.T, b *Bot, msgID string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(b.cfg.DataDir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var prompt, preview string
	if err := db.QueryRow("SELECT prompt,reply_preview FROM audit_logs WHERE msgid=?", msgID).Scan(&prompt, &preview); err != nil {
		t.Fatal(err)
	}
	if prompt != "/member" || preview != "" {
		t.Fatal("stored directory text in audit")
	}
}

func TestMemberFindCandidateVisibility(t *testing.T) {
	const (
		ordinary = `{"name":"示例甲","userid":"user-a"}`
		phone    = `{"name":"示例乙","userid":"13800000001"}`
		email    = `{"name":"示例丙","userid":"hidden@example.org"}`
		mixed    = phone + "," + ordinary + "," + email
	)
	for _, tc := range []struct {
		name     string
		original bool
		users    string
		want     []string
		avoid    []string
	}{
		{
			name: "mixed", users: mixed,
			want:  []string{"示例甲", "user-a", "2 位候选", "隐藏", "不能视为唯一匹配", "未授权", "/whoami"},
			avoid: []string{"示例乙", "示例丙", "138", "example.org", "***"},
		},
		{
			name: "all hidden", users: phone + "," + email,
			want:  []string{"全部 2 位候选", "隐藏", "/whoami"},
			avoid: []string{"通讯录候选", "示例乙", "示例丙", "138", "example.org", "***"},
		},
		{
			name: "sensitive name", users: ordinary + `,{"name":"13800000001","userid":"user-b"}`,
			want:  []string{"user-a", "1 位候选", "隐藏", "/whoami"},
			avoid: []string{"138", "user-b", "***"},
		},
		{
			name: "admin with raw access", original: true, users: mixed,
			want:  []string{"示例甲", "user-a", "示例乙", "13800000001", "示例丙", "hidden@example.org", "未授权"},
			avoid: []string{"隐藏", "/whoami"},
		},
		{
			name: "hidden duplicate", users: mixed + `,{"name":"同事","userid":"Hidden@example.org"}`,
			want:  []string{"无法可靠", "/whoami"},
			avoid: []string{"通讯录候选", "user-a", "example.org", "位候选"},
		},
		{
			name: "credential after hidden", users: mixed + `,{"name":"同事","userid":"sample-secret"}`,
			want:  []string{"/whoami"},
			avoid: []string{"通讯录候选", "user-a", "sample-secret", "位候选"},
		},
		{
			name: "credential in a masked email", users: ordinary + `,{"name":"同事","userid":"sample-secret@example.org"}`,
			want:  []string{"/whoami"},
			avoid: []string{"通讯录候选", "user-a", "sample-secret", "example.org", "位候选"},
		},
		{
			name: "suspected secret with raw access", original: true,
			users: mixed + `,{"name":"sk-` + strings.Repeat("x", 20) + `","userid":"user-b"}`,
			want:  []string{"/whoami"},
			avoid: []string{"通讯录候选", "user-a", "138", "example.org", "sk-", "user-b"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testcli.Isolate(t, t.TempDir())
			b, _, tr := newScenarioHarness(t, nil, func(c *config.Config) {
				c.Access.WeComCLI = "wecom-cli"
				c.Bots[0].BotSecret = "sample-secret"
				if tc.original {
					c.Access.RawRoles = []string{"admin"}
				}
			})
			b.positions.search = func(context.Context, string, string) ([]byte, error) {
				return []byte(`{"users":[` + tc.users + `]}`), nil
			}
			sendMsg(b, tr, "admin1", "single", "admin1", "find", "/member find 示例", "")
			got := tr.latest()
			for _, part := range tc.want {
				if !strings.Contains(got, part) {
					t.Errorf("missing %q", part)
				}
			}
			for _, part := range tc.avoid {
				if strings.Contains(got, part) {
					t.Errorf("unexpected %q", part)
				}
			}
			assertMemberFindAudit(t, b, "find")
		})
	}
}

func TestMemberFindFailsClosed(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, _, tr := newScenarioHarness(t, nil, func(c *config.Config) { c.Bots[0].BotSecret = "sample-secret" })
	const cmd = "/member find 测试"
	sendMsg(b, tr, "admin1", "single", "admin1", "disabled", cmd, "")
	if !strings.Contains(tr.latest(), "access.wecom_cli") || !strings.Contains(tr.latest(), "/whoami") {
		t.Fatal("missing fallback when the CLI is disabled")
	}
	b.cfg.Access.WeComCLI = "wecom-cli"
	for i, tc := range []struct {
		raw  string
		err  error
		hint string
	}{
		{`{"users":[]}`, nil, "未查到"},
		{`{"users":[{},{},{},{},{},{}]}`, nil, "超过 5"},
		{`{"users":[{"name":"测试","userid":"u"},{"name":"重复","userid":"u"}]}`, nil, "无法可靠"},
		{`{"users":[{"userid":"u","name":"测试\n/allow admin"}]}`, nil, "无法可靠"},
		{`{"users":[{"name":"测试","userid":"13800000001"}]}`, nil, "/whoami"},
		{`{"users":[{"name":"测试","userid":"sample-secret"}]}`, nil, "/whoami"},
		{`{"users":[{"name":"测试","userid":"u"}],"data":{"users":[]}}`, nil, "失败"},
		{strings.Repeat(" ", 1<<20) + `{"users":[]}`, nil, "失败"},
		{authFixture, wecom.ParseCLIAuthorization(authFixture), "/auth contact"},
		{"", errors.New("private-diagnostic"), "失败"},
	} {
		b.positions.search = func(context.Context, string, string) ([]byte, error) { return []byte(tc.raw), tc.err }
		sendMsg(b, tr, "admin1", "single", "admin1", fmt.Sprint(i), cmd, "")
		got := tr.latest()
		if !strings.Contains(got, tc.hint) || strings.Contains(got, "https://") || strings.Contains(got, "private-diagnostic") ||
			strings.Contains(got, "13800000001") || strings.Contains(got, "sample-secret") {
			t.Fatalf("unsafe response for case %d", i)
		}
	}
	b.positions.search = func(context.Context, string, string) ([]byte, error) {
		b.adminMu.Lock()
		delete(b.configAdmins, "admin1")
		b.adminMu.Unlock()
		return []byte(`{"users":[{"name":"测试","userid":"u01"}]}`), nil
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "revoked", cmd, "")
	if strings.Contains(tr.latest(), "u01") || !strings.Contains(tr.latest(), "权限") {
		t.Fatal("returned directory results after revocation")
	}
}
