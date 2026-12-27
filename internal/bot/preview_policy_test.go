package bot

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type previewSink struct {
	mockTransport
	preview chan string
}

func (p *previewSink) ReplyStreamFrame(ctx context.Context, rctx wecom.ReplyContext, id, content string, finish, fb bool) error {
	if !finish && strings.Contains(content, "正在生成回答") {
		select {
		case p.preview <- content:
		default:
		}
	}
	return p.mockTransport.ReplyStreamFrame(ctx, rctx, id, content, finish, fb)
}

func TestIncompleteCredentialsNeverReachProgressFrames(t *testing.T) {
	const stable = "已定位问题。"
	for _, tc := range []struct{ partial, complete string }{
		{"13800000", "13800000001"},
		{"fixture-cred", "fixture-credential"},
		{"person@exam", "person@example.org"},
	} {
		t.Run(tc.partial, func(t *testing.T) {
			tr := &previewSink{preview: make(chan string, 1)}
			b, _, setup := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
				emit(agent.Event{Kind: agent.EventPreview, Text: stable + "下一项 " + tc.partial})
				select {
				case preview := <-tr.preview:
					if !strings.Contains(preview, stable) || strings.Contains(preview, tc.partial) {
						t.Error("missing stable preview or exposed partial value")
					}
				case <-time.After(4 * time.Second):
					t.Error("no usable preview")
				}
				return &agent.TurnResult{ThreadID: "test", Answer: stable + "下一项 " + tc.complete + "，已核实"}, nil
			}, func(c *config.Config) { c.Bots[0].BotSecret = "fixture-credential" })
			sendMsg(b, setup, "test", "group", "admin1", "init", "/init", "")
			b.HandleMessage(t.Context(), tr, &wecom.IncomingMessage{
				ChatType: "group", ChatID: "test", UserID: "member", BotName: "main", MsgID: "sample", Text: "排查订单",
				ReplyCtx: wecom.ReplyContext{ChatType: "group", ChatID: "test", UserID: "member", ReqID: "sample"},
			})
			if out := tr.latest(); !strings.Contains(out, "已核实") || strings.Contains(out, tc.complete) {
				t.Error("wrong final display policy")
			}
		})
	}
}
