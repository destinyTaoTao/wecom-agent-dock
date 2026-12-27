package wecom

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

func TestLongConnectionDeliveryContracts(t *testing.T) {
	var up websocket.Upgrader
	type message struct {
		ChatID   string `json:"chatid"`
		Kind     int    `json:"chat_type"`
		Markdown struct {
			Content  string
			Feedback struct{ ID string }
		}
	}
	delivered := make(chan message, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			var f Frame
			if ws.ReadJSON(&f) != nil {
				return
			}
			if f.Cmd == "aibot_send_msg" {
				var m message
				if json.Unmarshal(f.Body, &m) != nil {
					return
				}
				select {
				case delivered <- m:
				default:
					return
				}
			}
			zero := 0
			if ws.WriteJSON(Frame{Headers: f.Headers, ErrCode: &zero}) != nil {
				return
			}
		}
	}))
	defer server.Close()
	ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	c := NewClient(ClientOptions{BotID: "sample", BotSecret: "fixture", WSURL: "ws" + strings.TrimPrefix(server.URL, "http")})
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Stop()
	if err := c.WaitConnected(ctx, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		target ReplyContext
		dest   string
		kind   int
		text   string
		chunks int
	}{
		{ReplyContext{ChatID: "room", ChatType: "group", UserID: "member"}, "room", 2, strings.Repeat("📗", 5120), 1},
		{ReplyContext{ChatID: "other", ChatType: "single", UserID: "reader"}, "reader", 1, strings.Repeat("文📗", 3700), 2},
	} {
		n, total, err := c.SendMarkdownConfirmed(ctx, tc.target, tc.text, "example-id")
		if err != nil || n != tc.chunks || total != tc.chunks {
			t.Fatalf("unexpected delivery: %d/%d %v", n, total, err)
		}
		var all strings.Builder
		for i := 0; i < n; i++ {
			m := <-delivered
			end := ""
			if i == n-1 {
				end = "example-id"
			}
			body := m.Markdown.Content
			if m.ChatID != tc.dest || m.Kind != tc.kind || m.Markdown.Feedback.ID != end || !utf8.ValidString(body) || len(body) > 20480 {
				t.Fatalf("wrong part metadata: %s %d %s %d", m.ChatID, m.Kind, m.Markdown.Feedback.ID, len(body))
			}
			all.WriteString(body)
		}
		if all.String() != tc.text {
			t.Fatal("lost text while splitting")
		}
	}
	if _, _, err := c.SendMarkdownConfirmed(ctx, ReplyContext{ChatID: "x"}, "unknown", ""); err == nil {
		t.Fatal("ambiguous delivery accepted")
	}
	s := NewStreamResponder(ctx, c, ReplyContext{ReqID: "test", ChatID: "room", ChatType: "group", UserID: "reader"}, time.Second, true)
	s.started = time.Now().Add(-11 * time.Minute)
	s.cfg.MentionDetached = true
	s.cfg.MentionPrefix = "<@reader> "
	if inline, err := s.Finish(ctx, "done"); err != nil || inline {
		t.Fatal("failed detached delivery", err)
	}
	m := <-delivered
	if m.Kind != 2 || m.Markdown.Feedback.ID != s.StreamID() || !strings.HasPrefix(m.Markdown.Content, "<@reader> ") {
		t.Fatal("missing detached feedback or mention")
	}
}

func TestVeryLongFenceHeaderMakesForwardProgress(t *testing.T) {
	input := "~~~" + strings.Repeat("x", 84) + "\n" + strings.Repeat("文📗", 40) + "\n~~~"
	parts := SplitByBytes(input, 100)
	if len(parts) > 8 || strings.Join(parts, "") != input {
		t.Fatal("long header was duplicated or text lost")
	}
	for _, part := range parts {
		if len(part) > 100 || !utf8.ValidString(part) {
			t.Fatal("invalid part")
		}
	}
}

func TestDefaultPerConversationLimits(t *testing.T) {
	p := NewOutboundPacer(0, 0)
	now := time.Now()
	for min := 0; min < 34; min++ {
		for i := 0; i < 30 && min*30+i < 1000; i++ {
			if d := p.reserveOrDelay("target", now, false); d > 0 {
				t.Fatalf("premature throttle at %d", min*30+i)
			}
		}
		if p.reserveOrDelay("target", now, false) == 0 {
			t.Fatal("minute/hour limit ignored")
		}
		if p.reserveOrDelay("other", now, false) > 0 {
			t.Fatal("chat quotas shared")
		}
		now = now.Add(time.Minute + time.Millisecond)
	}
}
