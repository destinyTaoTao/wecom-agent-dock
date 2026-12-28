package wecom

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Model a connection replacement where old callback IDs are not accepted by
// the replacement connection. No attempt has been made to send the final yet.
func TestCompletedAnswerOnNewSubscription(t *testing.T) {
	var up websocket.Upgrader
	var connections atomic.Int32
	var staleWrites atomic.Int32
	frames := make(chan Frame, 5)
	msgs := make(chan ReplyContext, 1)
	online := make(chan struct{}, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		first := connections.Add(1) == 1
		for {
			var f Frame
			if ws.ReadJSON(&f) != nil {
				return
			}
			code := 0
			if !first && f.Cmd == "aibot_respond_msg" {
				staleWrites.Add(1)
				code = 99
			}
			if f.Cmd == "aibot_send_msg" {
				frames <- f
			}
			if ws.WriteJSON(Frame{Headers: f.Headers, ErrCode: &code}) != nil {
				return
			}
			if first && f.Cmd == "aibot_subscribe" {
				payload := json.RawMessage(`{"msgid":"demo","chatid":"room","chattype":"group","from":{"userid":"alice"},"msgtype":"text","text":{"content":"Which branch?"}}`)
				if ws.WriteJSON(Frame{Cmd: "aibot_msg_callback", Headers: FrameHeaders{ReqID: "callback-before-drop"}, Body: payload}) != nil {
					return
				}
			}
			if first && f.Cmd == "aibot_respond_msg" {
				return
			}
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	c := NewClient(ClientOptions{BotID: "fixture", BotSecret: "fixture", WSURL: "ws" + strings.TrimPrefix(server.URL, "http"),
		OnMessage: func(_ *Client, m *IncomingMessage) { msgs <- m.ReplyCtx },
		OnStatus: func(_, status string, _ error) {
			if status == "connected" {
				select {
				case online <- struct{}{}:
				default:
				}
			}
		}})
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Stop()
	var rc ReplyContext
	select {
	case rc = <-msgs:
	case <-ctx.Done():
		t.Fatal("no callback")
	}
	cfg := defaultStreamConfig(time.Minute, true)
	cfg.MentionDetached = true
	cfg.MentionPrefix = "<@alice> "
	s := NewStreamResponderWithConfig(ctx, c, rc, cfg)
	s.Start("reviewing")
	for range 2 {
		select {
		case <-online:
		case <-ctx.Done():
			t.Fatal("no reconnection")
		}
	}
	inline, err := s.Finish(ctx, "verified answer")
	if err != nil || inline || staleWrites.Load() != 0 || len(frames) != 1 {
		t.Fatalf("inline=%v err=%v stale=%d sent=%d", inline, err, staleWrites.Load(), len(frames))
	}
	var body struct {
		ChatID   string
		Markdown struct {
			Content  string
			Feedback struct{ ID string }
		}
	}
	if err := json.Unmarshal((<-frames).Body, &body); err != nil {
		t.Fatal(err)
	}
	if body.ChatID != "room" || !strings.HasPrefix(body.Markdown.Content, "<@alice>") || !strings.Contains(body.Markdown.Content, "verified answer") || body.Markdown.Feedback.ID != s.StreamID() {
		t.Fatal("lost original target, answer or feedback")
	}
}

type uncertainAnswerTransport struct{ fakeTransport }

func (tr *uncertainAnswerTransport) ReplyStreamFrame(ctx context.Context, r ReplyContext, id, text string, finish, feedback bool) error {
	if finish {
		return ErrAckTimeout
	}
	return tr.fakeTransport.ReplyStreamFrame(ctx, r, id, text, finish, feedback)
}

func TestNeverReplayUnconfirmedInlineAnswer(t *testing.T) {
	tr := new(uncertainAnswerTransport)
	s := NewStreamResponder(t.Context(), tr, ReplyContext{ChatID: "room", ChatType: "group"}, time.Minute, true)
	s.Start("working")
	if _, err := s.Finish(t.Context(), "do not replay"); !errors.Is(err, ErrAckTimeout) || len(tr.sentMsgs) != 0 {
		t.Fatalf("ambiguous delivery: %v, %d", err, len(tr.sentMsgs))
	}
}

func TestReconnectWaitStopsWithClient(t *testing.T) {
	c := NewClient(ClientOptions{})
	ctx, cancel := context.WithCancel(t.Context())
	c.ctx = ctx
	cancel()
	if err := c.WaitConnected(t.Context(), 100*time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait ignored client shutdown: %v", err)
	}
}

type reconnectTimeoutTransport struct{ fakeTransport }

func (tr *reconnectTimeoutTransport) ReplyStreamFrame(ctx context.Context, r ReplyContext, id, text string, finish, feedback bool) error {
	if finish {
		return ErrReconnectTimeout
	}
	return tr.fakeTransport.ReplyStreamFrame(ctx, r, id, text, finish, feedback)
}

func TestFinishFallsBackOnPreWriteReconnectTimeout(t *testing.T) {
	tr := new(reconnectTimeoutTransport)
	s := NewStreamResponder(t.Context(), tr, ReplyContext{ChatID: "room", ChatType: "group"}, time.Minute, true)
	s.Start("working")
	inline, err := s.Finish(t.Context(), "deliver proactively")
	if err != nil || inline || len(tr.sentMsgs) != 1 || !strings.Contains(tr.sentMsgs[0], "deliver proactively") {
		t.Fatalf("expected proactive fallback on pre-write reconnect timeout: inline=%v err=%v sent=%+v", inline, err, tr.sentMsgs)
	}
}

type reconnectedSealTransport struct {
	fakeTransport
	seals atomic.Int32
}

func (tr *reconnectedSealTransport) ReplyStreamFrame(_ context.Context, _ ReplyContext, _, _ string, finish, _ bool) error {
	if finish {
		tr.seals.Add(1)
		return ErrReconnected
	}
	return nil
}

func TestDetachSealStopsRetryingOnReconnected(t *testing.T) {
	tr := &reconnectedSealTransport{}
	cfg := defaultStreamConfig(time.Second, true)
	cfg.StreamWindow = 20 * time.Millisecond
	cfg.StreamGraceWindow = 5 * time.Second
	s := NewStreamResponderWithConfig(t.Context(), tr, ReplyContext{ReqID: "r1", ChatID: "room", ChatType: "group"}, cfg)
	s.Start("working")
	time.Sleep(60 * time.Millisecond)
	inline, err := s.Finish(t.Context(), "final answer")
	if err != nil || inline || tr.seals.Load() != 1 || len(tr.sentMsgs) != 1 {
		t.Fatalf("expected single detach seal attempt and no retry on ErrReconnected: inline=%v err=%v seals=%d sent=%d", inline, err, tr.seals.Load(), len(tr.sentMsgs))
	}
}

func TestOfflineProgressFrameDoesNotBlock(t *testing.T) {
	c := NewClient(ClientOptions{BotID: "fixture", BotSecret: "fixture"})
	start := time.Now()
	err := c.ReplyStreamFrame(t.Context(), ReplyContext{ReqID: "r1", ChatID: "room"}, "s1", "working", false, false)
	if !errors.Is(err, errOffline) || time.Since(start) > 200*time.Millisecond {
		t.Fatalf("offline progress frame blocked or wrong err: err=%v elapsed=%v", err, time.Since(start))
	}
	err = c.ReplyStreamFrame(t.Context(), ReplyContext{ReqID: "r2", ChatID: "room", subscription: 1}, "s2", "working", true, false)
	if !errors.Is(err, ErrReconnected) || time.Since(start) > 400*time.Millisecond {
		t.Fatalf("dead subscription final frame should return ErrReconnected immediately: err=%v elapsed=%v", err, time.Since(start))
	}
}
