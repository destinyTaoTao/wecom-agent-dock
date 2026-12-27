package wecom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCallbackOrderBeforeDownload(t *testing.T) {
	first := make(chan struct{})
	release := make(chan struct{})
	out := make(chan string, 2)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(first); <-release; fmt.Fprint(w, "data") }))
	defer h.Close()
	c := NewClient(ClientOptions{OnMessage: func(_ *Client, m *IncomingMessage) { out <- m.MsgID }})
	c.ctx = context.Background()
	c.handleMsgCallback(Frame{Body: json.RawMessage(fmt.Sprintf(`{"msgid":"1","chatid":"g","chattype":"group","from":{"userid":"u"},"msgtype":"image","image":{"url":"%s"}}`, h.URL))})

	c.handleMsgCallback(Frame{Body: json.RawMessage(`{"msgid":"2","chatid":"g","chattype":"group","from":{"userid":"u"},"msgtype":"text","text":{"content":"followup"}}`)})
	close(release)
	c.wg.Wait()
	select {
	case <-first:
		t.Error("unauthorized attachment downloaded before admission")
	default:
	}
	if len(out) != 2 || <-out != "1" || <-out != "2" {
		t.Fatal("callback order lost")
	}
}

type broken struct {
	fakeTransport
	attempts atomic.Int32
	failed   chan struct{}
}

func (f *broken) ReplyStreamFrame(_ context.Context, _ ReplyContext, _ string, _ string, finish, _ bool) error {
	if finish && f.attempts.Add(1) == 1 {
		close(f.failed)
		return errors.New("test disconnect")
	}
	return nil
}

func TestRetryFailedSeal(t *testing.T) {
	tr := &broken{failed: make(chan struct{})}
	cfg := defaultStreamConfig(time.Second, true)
	cfg.StreamWindow = 30 * time.Millisecond
	cfg.StreamGraceWindow = 60 * time.Millisecond
	s := NewStreamResponderWithConfig(context.Background(), tr, ReplyContext{ChatID: "g"}, cfg)
	s.Start("hello")
	select {
	case <-tr.failed:
	case <-time.After(time.Second):
		t.Fatal("no seal attempt")
	}
	_, e := s.Finish(context.Background(), "ok")
	if e != nil || tr.attempts.Load() != 2 || len(tr.sentMsgs) != 1 {
		t.Error("seal failed but reported success without seal retry")
	}
}

func TestFinalACKAndReconnect(t *testing.T) {
	var connections atomic.Int32
	var up websocket.Upgrader
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		connections.Add(1)
		for {
			var f Frame
			if conn.ReadJSON(&f) != nil {
				return
			}
			status := 0
			ack := Frame{Headers: f.Headers, ErrCode: &status}
			switch f.Headers.ReqID {
			case "reject":
				status = 99
			case "malformed":
				ack.ErrCode = nil
			case "timeout":
				continue
			}
			if conn.WriteJSON(ack) != nil {
				return
			}
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	c := NewClient(ClientOptions{BotID: "test", BotSecret: "fixture", WSURL: "ws" + strings.TrimPrefix(srv.URL, "http")})
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Stop()
	for _, id := range []string{"reject", "malformed", "timeout", "ok"} {
		budget := 3 * time.Second
		if id == "timeout" {
			budget = 100 * time.Millisecond
		}
		call, stop := context.WithTimeout(ctx, budget)
		err := c.ReplyText(call, ReplyContext{ReqID: id, ChatID: "room"}, "answer")
		stop()
		if (id == "ok") != (err == nil) {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if connections.Load() < 2 {
		t.Fatal("ambiguous ACK did not reset connection")
	}
	confirmed, total, err := c.SendMarkdownConfirmed(ctx, ReplyContext{ChatID: "room", ChatType: "group"}, strings.Repeat("答", 7900), "stream")
	if err != nil || confirmed != total || total < 2 {
		t.Fatalf("%d/%d %v", confirmed, total, err)
	}
}

func TestReservedFinalCapacity(t *testing.T) {
	p := NewOutboundPacer(20, 900)
	for i := 0; i < 15; i++ {
		if !p.TryProgress("chat") {
			t.Fatal(i)
		}
	}
	if p.TryProgress("chat") {
		t.Fatal("no headroom")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for i := 0; i < 5; i++ {
		if err := p.Wait(ctx, "chat"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRedactNumericAndStructuredSecrets(t *testing.T) {
	for _, sample := range []string{"password=12345678", "bot_id=12345678", "\"token\":\"12345678\"", fixturePKCS8Header + "\n12345678\n-----END PRIVATE KEY-----"} {
		if strings.Contains(RedactSecrets(sample), "12345678") {
			t.Error("unredacted sensitive field")
		}
	}
}

type alwaysFailSealTransport struct {
	fakeTransport
	sealAttempts atomic.Int32
}

func (f *alwaysFailSealTransport) ReplyStreamFrame(_ context.Context, _ ReplyContext, _ string, _ string, finish, _ bool) error {
	if finish {
		f.sealAttempts.Add(1)
		return errors.New("req_id expired")
	}
	return nil
}

func TestSealFailureStillDeliversProactive(t *testing.T) {
	tr := &alwaysFailSealTransport{}
	cfg := defaultStreamConfig(time.Second, true)
	cfg.StreamWindow = 20 * time.Millisecond
	cfg.StreamGraceWindow = 40 * time.Millisecond
	s := NewStreamResponderWithConfig(context.Background(), tr, ReplyContext{ReqID: "expired", ChatID: "g"}, cfg)
	s.Start("working")
	time.Sleep(55 * time.Millisecond)

	inline, err := s.Finish(context.Background(), "completed answer after 6m")
	if err != nil || inline {
		t.Fatalf("expected proactive delivery despite seal failure, got inline=%v err=%v", inline, err)
	}
	if tr.sealAttempts.Load() < 2 {
		t.Fatalf("expected best-effort seal attempt, got %d", tr.sealAttempts.Load())
	}
	if len(tr.sentMsgs) != 1 || !strings.Contains(tr.sentMsgs[0], "completed answer after 6m") {
		t.Fatalf("proactive message missing: %+v", tr.sentMsgs)
	}
}

type progressTimeoutTransport struct {
	fakeTransport
}

func (f *progressTimeoutTransport) ReplyStreamFrame(_ context.Context, _ ReplyContext, _ string, _ string, finish, _ bool) error {
	if !finish {
		return ErrAckTimeout
	}
	return nil
}

func TestProgressAckTimeoutPreservesSharedConnection(t *testing.T) {
	// 1. Client-level: progress ACK timeout must NOT tear down the shared WS.
	var connections atomic.Int32
	var up websocket.Upgrader
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		connections.Add(1)
		for {
			var f Frame
			if conn.ReadJSON(&f) != nil {
				return
			}
			if f.Headers.ReqID == "progress-hang" {
				// Simulate a slow/dropped ACK on a non-critical progress frame.
				continue
			}
			status := 0
			if conn.WriteJSON(Frame{Headers: f.Headers, ErrCode: &status}) != nil {
				return
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	c := NewClient(ClientOptions{BotID: "test", BotSecret: "fixture", WSURL: "ws" + strings.TrimPrefix(srv.URL, "http")})
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Stop()
	if err := c.WaitConnected(ctx, 2*time.Second); err != nil {
		t.Fatal(err)
	}

	pctx, pcancel := context.WithTimeout(ctx, 80*time.Millisecond)
	err := c.ReplyStreamFrame(pctx, ReplyContext{ReqID: "progress-hang", ChatID: "room-a"}, "s1", "thinking", false, false)
	pcancel()
	if err == nil {
		t.Fatal("expected progress frame timeout")
	}
	// Another group's reply on the same shared connection succeeds without reconnect.
	if err := c.ReplyText(ctx, ReplyContext{ReqID: "room-b-ok", ChatID: "room-b"}, "still online"); err != nil {
		t.Fatalf("unrelated group reply failed after progress timeout: %v", err)
	}
	if connections.Load() != 1 {
		t.Fatalf("progress timeout dropped shared WS: connections=%d", connections.Load())
	}

	// 2. StreamResponder-level: progress ErrAckTimeout detaches only that turn to proactive send.
	tr := &progressTimeoutTransport{}
	sr := NewStreamResponderWithConfig(context.Background(), tr, ReplyContext{ReqID: "r1", ChatID: "room-a"}, defaultStreamConfig(time.Second, true))
	sr.Start("working")
	if !sr.Detached() {
		t.Fatal("expected stream to detach after progress ErrAckTimeout")
	}
	inline, err := sr.Finish(context.Background(), "safe proactive final")
	if err != nil || inline || len(tr.sentMsgs) != 1 || !strings.Contains(tr.sentMsgs[0], "safe proactive final") {
		t.Fatalf("expected proactive final delivery after progress timeout: inline=%v err=%v sent=%+v", inline, err, tr.sentMsgs)
	}
}

func TestQuotedVoiceRecognizesEitherTranscriptionField(t *testing.T) {
	for _, field := range []string{"text", "content"} {
		var body MsgCallbackBody
		raw := fmt.Sprintf(`{"msgtype":"text","text":{"content":"核对规则"},"quote":{"msgtype":"voice","voice":{"%s":"引用的语音"}}}`, field)
		if err := json.Unmarshal([]byte(raw), &body); err != nil {
			t.Fatal(err)
		}
		msg := NewClient(ClientOptions{}).buildIncomingMessage(&body, ReplyContext{})
		if msg == nil || msg.QuoteText != "引用的语音" || msg.FromVoice {
			t.Fatal("voice quote missing or interpreted as command")
		}
	}
}
