package wecom

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// 只构造用于脱敏测试的 PEM 边界，正文使用占位字符。
const (
	fixturePEMStart      = "-----BEGIN "
	fixturePKCS8Header   = fixturePEMStart + "PRIVATE KEY-----"
	fixtureRSAHeader     = fixturePEMStart + "RSA PRIVATE KEY-----"
	fixtureECHeader      = fixturePEMStart + "EC PRIVATE KEY-----"
	fixtureOpenSSHHeader = fixturePEMStart + "OPENSSH PRIVATE KEY-----"
)

func TestDecryptMediaAES256CBC(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef") // 32 bytes
	plain := []byte("hello wecom encrypted image payload!")

	// PKCS#7 pad to 32-byte block size
	padLen := 32 - (len(plain) % 32)
	padded := append(append([]byte{}, plain...), make([]byte, padLen)...)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(padLen)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, key[:16]).CryptBlocks(ciphertext, padded)

	// Unpadded URL-safe base64 key
	keyStr := strings.TrimRight(base64.URLEncoding.EncodeToString(key), "=")
	got, err := DecryptMedia(ciphertext, keyStr)
	if err != nil {
		t.Fatalf("DecryptMedia failed: %v", err)
	}
	if string(got) != string(plain) {
		t.Fatalf("plaintext mismatch: got %q want %q", got, plain)
	}
}

func TestFormatHelpers(t *testing.T) {
	if got := RepairBoldFlanking("**标题：**内容和 `**保留：**不改`"); got != "**标题**：内容和 `**保留：**不改`" {
		t.Fatalf("unexpected RepairBoldFlanking: %q", got)
	}
	if got := StripLeadingMention("@研发助手 /init orders feat/v1", "bot123", ""); got != "/init orders feat/v1" {
		t.Fatalf("unexpected StripLeadingMention: %q", got)
	}
	if got := StripLeadingMention("@bot123/on", "bot123", ""); got != "/on" {
		t.Fatalf("unexpected tight mention strip: %q", got)
	}
	redacted := RedactSecrets("Bearer abcdefghijklmnopqrstuvwx pwd: C:\\samples\\orders token: 1200 api_key=secret123456")
	if strings.Contains(redacted, "abcdefghijklmnop") || strings.Contains(redacted, "secret123456") {
		t.Fatalf("secrets were not redacted: %q", redacted)
	}
	if !strings.Contains(redacted, `pwd: C:\samples\orders`) || !strings.Contains(redacted, "token: 1200") {
		t.Fatalf("non-secret text was wrongly redacted: %q", redacted)
	}
	parts := SplitByBytes(strings.Repeat("中文段落测试。", 500), 200)
	if len(parts) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(parts))
	}
	for i, p := range parts {
		if len(p) > 200 {
			t.Fatalf("chunk %d exceeded 200 bytes: %d", i, len(p))
		}
	}
}

func TestQuoteBlockStreamVariant(t *testing.T) {
	raw := `{"msgtype":"stream","stream":{"content":"previous bot answer"}}`
	var q QuoteBlock
	if err := json.Unmarshal([]byte(raw), &q); err != nil {
		t.Fatal(err)
	}
	if q.MsgType != "text" || q.Text == nil || q.Text.Content != "previous bot answer" {
		t.Fatalf("unexpected quote block: %+v", q)
	}
}

type fakeTransport struct {
	mu       sync.Mutex
	frames   []fakeFrame
	sentMsgs []string
}

type fakeFrame struct {
	id       string
	content  string
	finish   bool
	feedback bool
}

func (f *fakeTransport) ReplyStreamFrame(_ context.Context, _ ReplyContext, streamID, content string, finish, attachFeedback bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frames = append(f.frames, fakeFrame{id: streamID, content: content, finish: finish, feedback: attachFeedback})
	return nil
}

func (f *fakeTransport) SendMarkdownConfirmed(_ context.Context, _ ReplyContext, content, _ string) (int, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sentMsgs = append(f.sentMsgs, content)
	return 1, 1, nil
}

func TestStreamResponderDetachAndSeal(t *testing.T) {
	tr := &fakeTransport{}
	cfg := StreamConfig{
		StreamWindow:      60 * time.Millisecond,
		StreamGraceWindow: 90 * time.Millisecond,
		StreamDetachGuard: 10 * time.Millisecond,
		ProgressInterval:  20 * time.Millisecond,
		MinUpdateSpacing:  10 * time.Millisecond,
		MaxStreamBytes:    100,
		EnableFeedback:    true,
	}
	sr := NewStreamResponderWithConfig(context.Background(), tr, ReplyContext{ReqID: "r1", ChatID: "c1"}, cfg)
	sr.Start("正在排查")
	time.Sleep(100 * time.Millisecond)

	inline, err := sr.Finish(context.Background(), "最终排查结论")
	if err != nil {
		t.Fatalf("Finish failed: %v", err)
	}
	if inline {
		t.Fatal("expected detached proactive delivery after StreamWindow")
	}

	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.frames) < 2 {
		t.Fatalf("expected initial + detach seal frame, got %d", len(tr.frames))
	}
	if !tr.frames[0].feedback {
		t.Fatal("expected feedback attached on first frame")
	}
	if !tr.frames[len(tr.frames)-1].finish {
		t.Fatal("expected detach frame to close stream with finish=true")
	}
	if len(tr.sentMsgs) != 1 || !strings.Contains(tr.sentMsgs[0], "最终排查结论") {
		t.Fatalf("expected proactive final answer, got %+v", tr.sentMsgs)
	}
}

func TestClientLoopbackSubscribeAndCallback(t *testing.T) {
	upgrader := websocket.Upgrader{}
	receivedReply := make(chan map[string]any, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		var sub Frame
		if err := conn.ReadJSON(&sub); err != nil {
			return
		}
		if sub.Cmd != "aibot_subscribe" {
			return
		}
		zero := 0
		_ = conn.WriteJSON(Frame{Headers: sub.Headers, ErrCode: &zero, ErrMsg: "ok"})

		// Push an inbound message callback
		cbBody, _ := json.Marshal(map[string]any{
			"msgid":       "m-100",
			"aibotid":     "bot-1",
			"chatid":      "chat-1",
			"chattype":    "group",
			"create_time": time.Now().Unix(),
			"from":        map[string]string{"userid": "alice"},
			"msgtype":     "text",
			"text":        map[string]string{"content": "@bot-1 你好"},
		})
		_ = conn.WriteJSON(Frame{
			Cmd:     "aibot_msg_callback",
			Headers: FrameHeaders{ReqID: "req-100"},
			Body:    cbBody,
		})

		// Wait for reply frame
		var reply map[string]any
		if err := conn.ReadJSON(&reply); err == nil {
			receivedReply <- reply
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	gotMsg := make(chan *IncomingMessage, 1)
	client := NewClient(ClientOptions{
		Name:      "test-bot",
		BotID:     "bot-1",
		BotSecret: "sec-1",
		WSURL:     wsURL,
		OnMessage: func(c *Client, m *IncomingMessage) {
			gotMsg <- m
			_ = c.ReplyText(context.Background(), m.ReplyCtx, "收到！")
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer client.Stop()

	select {
	case m := <-gotMsg:
		if m.Text != "你好" || m.UserID != "alice" || m.ChatID != "chat-1" {
			t.Fatalf("unexpected incoming message: %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for inbound message")
	}

	select {
	case reply := <-receivedReply:
		if reply["cmd"] != "aibot_respond_msg" {
			t.Fatalf("unexpected reply cmd: %+v", reply)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reply frame")
	}
}

func TestWaitConnectedBlocksUntilOnline(t *testing.T) {
	c := NewClient(ClientOptions{Name: "test", BotID: "aib1234567890", BotSecret: "sec"})
	if maskBotID("aib1234567890") != "aib123...7890" {
		t.Fatalf("unexpected maskBotID: %q", maskBotID("aib1234567890"))
	}
	done := make(chan error, 1)
	go func() {
		done <- c.WaitConnected(context.Background(), 2*time.Second)
	}()
	time.Sleep(40 * time.Millisecond)
	c.setOnline(true)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected nil after setOnline(true), got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitConnected did not unblock when client came online")
	}
}

func TestStreamResponderGraceWindowInline(t *testing.T) {
	tr := &fakeTransport{}
	cfg := StreamConfig{
		StreamWindow:      2 * time.Second,
		StreamGraceWindow: 4 * time.Second,
		StreamDetachGuard: 100 * time.Millisecond,
		ProgressInterval:  10 * time.Second,
		MinUpdateSpacing:  10 * time.Millisecond,
		MaxStreamBytes:    200,
		EnableFeedback:    true,
		MentionPrefix:     "<@u1> ",
		MentionInline:     true,
	}
	sr := NewStreamResponderWithConfig(context.Background(), tr, ReplyContext{ReqID: "r2", ChatID: "c2"}, cfg)
	sr.Start("正在排查")
	// Simulate timer scheduling jitter right past StreamWindow (2.2s elapsed, still inside 4s GraceWindow)
	sr.mu.Lock()
	sr.started = time.Now().Add(-2200 * time.Millisecond)
	sr.mu.Unlock()

	inline, err := sr.Finish(context.Background(), "短答复结果")
	if err != nil || !inline {
		t.Fatalf("expected inline grace delivery, got inline=%v err=%v", inline, err)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.sentMsgs) != 0 {
		t.Fatalf("expected no duplicate proactive send, got %+v", tr.sentMsgs)
	}
	last := tr.frames[len(tr.frames)-1]
	if !last.finish || !strings.Contains(last.content, "<@u1> 短答复结果") {
		t.Fatalf("unexpected final frame: %+v", last)
	}
}

func TestSplitByBytesPreservesCodeFences(t *testing.T) {
	code := "前导说明文字。\n```java\n" + strings.Repeat("System.out.println(\"line of code here\");\n", 15) + "```\n结束总结。"
	chunks := SplitByBytes(code, 220)
	if len(chunks) < 3 {
		t.Fatalf("expected at least 3 chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if len(c) > 220 {
			t.Fatalf("chunk %d exceeded maxBytes 220: %d\n%s", i, len(c), c)
		}
		if strings.Count(c, "```")%2 != 0 {
			t.Fatalf("chunk %d has unbalanced code fence:\n%s", i, c)
		}
	}
}

func TestPrependMentionAndLivePreview(t *testing.T) {
	if got := prependMention("<@u1> ", "普通回复"); got != "<@u1> 普通回复" {
		t.Fatalf("prose mention changed: %q", got)
	}
	for _, md := range []string{"### 排查结论\n内容", "- 条目1\n- 条目2", "1. 第一步\n2. 第二步", "| a | b |\n|---|---|\n| 1 | 2 |", "```sql\nSELECT 1\n```", "> 引用说明"} {
		got := prependMention("<@u1> ", md)
		if !strings.HasPrefix(got, "<@u1>\n") {
			t.Fatalf("markdown block should put newline after mention, got %q", got)
		}
	}

	tr := &fakeTransport{}
	cfg := StreamConfig{
		StreamWindow:      5 * time.Second,
		StreamGraceWindow: 7 * time.Second,
		StreamDetachGuard: 100 * time.Millisecond,
		ProgressInterval:  1 * time.Second,
		MinUpdateSpacing:  15 * time.Millisecond,
		MaxStreamBytes:    2000,
		EnableFeedback:    true,
		MentionPrefix:     "<@u1> ",
		MentionInline:     true,
	}
	sr := NewStreamResponderWithConfig(context.Background(), tr, ReplyContext{ReqID: "r3", ChatID: "c3"}, cfg)
	sr.Start("正在排查")
	sr.UpdatePreview("初步发现根因在订单状态机")
	time.Sleep(45 * time.Millisecond)
	sr.UpdateStage("🗄️ 正在查询 SIT6 数据库")
	time.Sleep(45 * time.Millisecond)
	inline, err := sr.Finish(context.Background(), "### 最终结论\n已完成排查")
	if err != nil || !inline {
		t.Fatalf("Finish failed: inline=%v err=%v", inline, err)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	sawPreview := false
	for _, f := range tr.frames {
		if !f.finish && strings.Contains(f.content, "初步发现根因") && strings.Contains(f.content, "正在生成回答") {
			sawPreview = true
		}
	}
	if !sawPreview {
		t.Fatalf("expected live preview frame before Finish, got %+v", tr.frames)
	}
	last := tr.frames[len(tr.frames)-1]
	if !strings.HasPrefix(last.content, "<@u1>\n### 最终结论") {
		t.Fatalf("expected newline before markdown heading in final frame, got %q", last.content)
	}

	// P1-03: Unclosed PEM private keys and >12KB truncated previews must never leak body content.
	const marker = "dummy-body-in-review"
	closedControl := "前缀\n" + fixtureRSAHeader + "\n" + marker + "\n-----END RSA PRIVATE KEY-----\n安全后缀"
	if got := RedactSecrets(closedControl); strings.Contains(got, marker) || !strings.Contains(got, "安全后缀") {
		t.Fatalf("closed PEM control failed: %q", got)
	}

	// Scenario A: unclosed PEM streamed first, then closed with safe suffix.
	trA := &fakeTransport{}
	srA := NewStreamResponderWithConfig(context.Background(), trA, ReplyContext{ReqID: "r-pem-a", ChatID: "c-pem"}, cfg)
	srA.Start("正在排查")
	srA.UpdatePreview("排查到片段：\n" + fixtureRSAHeader + "\n" + marker + "\nline2")
	time.Sleep(45 * time.Millisecond)
	srA.UpdatePreview("排查到片段：\n" + fixtureRSAHeader + "\n" + marker + "\nline2\n-----END RSA PRIVATE KEY-----\n最终安全结论可见")
	time.Sleep(45 * time.Millisecond)
	if _, err := srA.Finish(context.Background(), "排查完成：已处理"); err != nil {
		t.Fatalf("Scenario A Finish failed: %v", err)
	}
	trA.mu.Lock()
	sawSafeSuffix := false
	for i, f := range trA.frames {
		wire := RepairBoldFlanking(RedactSecrets(f.content))
		if strings.Contains(f.content, marker) || strings.Contains(wire, marker) {
			trA.mu.Unlock()
			t.Fatalf("P1-03 Scenario A reproduced on frame %d: preview leaked unclosed PEM body", i)
		}
		if !f.finish && strings.Contains(wire, "最终安全结论可见") {
			sawSafeSuffix = true
		}
	}
	trA.mu.Unlock()
	if !sawSafeSuffix {
		t.Fatal("Scenario A: expected safe suffix after closing PEM marker to become visible")
	}

	// Scenario B: closed PEM whose END marker falls beyond the 12,000-byte preview truncation cutoff.
	trB := &fakeTransport{}
	srB := NewStreamResponderWithConfig(context.Background(), trB, ReplyContext{ReqID: "r-pem-b", ChatID: "c-pem"}, cfg)
	srB.Start("正在排查")
	hugePEM := "前缀说明\n" + fixturePKCS8Header + "\n" + marker + "\n" + strings.Repeat("a", 13000) + "\n-----END PRIVATE KEY-----\n截断后安全结论"
	srB.UpdatePreview(hugePEM)
	time.Sleep(45 * time.Millisecond)
	if _, err := srB.Finish(context.Background(), "完成"); err != nil {
		t.Fatalf("Scenario B Finish failed: %v", err)
	}
	trB.mu.Lock()
	sawPostHuge := false
	for i, f := range trB.frames {
		wire := RepairBoldFlanking(RedactSecrets(f.content))
		if strings.Contains(f.content, marker) || strings.Contains(wire, marker) {
			trB.mu.Unlock()
			t.Fatalf("P1-03 Scenario B reproduced on frame %d: truncated preview leaked PEM body", i)
		}
		if !f.finish && strings.Contains(wire, "截断后安全结论") {
			sawPostHuge = true
		}
	}
	trB.mu.Unlock()
	if !sawPostHuge {
		t.Fatal("Scenario B: expected safe suffix after redacted >12KB PEM block to be preserved")
	}

	// Scenario C: multiple blocks (first closed + safe middle + second unclosed) and mid-stream cancel.
	multi := "头\n" + fixtureECHeader + "\n" + marker + "1\n-----END EC PRIVATE KEY-----\n中间安全内容\n" + fixtureOpenSSHHeader + "\n" + marker + "2"
	gotMulti := RedactSecrets(multi)
	if strings.Contains(gotMulti, marker) || !strings.Contains(gotMulti, "中间安全内容") {
		t.Fatalf("Scenario C multi-block redaction failed: %q", gotMulti)
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	trC := &fakeTransport{}
	srC := NewStreamResponderWithConfig(cancelCtx, trC, ReplyContext{ReqID: "r-pem-c", ChatID: "c-pem"}, cfg)
	srC.Start("正在排查")
	srC.UpdatePreview(fixturePKCS8Header + "\n" + marker + "\npartial-without-end")
	time.Sleep(45 * time.Millisecond)
	cancel()
	if _, err := srC.Finish(context.Background(), "⏹️ 本次排查已停止。"); err != nil {
		t.Fatalf("Scenario C Finish failed: %v", err)
	}
	trC.mu.Lock()
	for i, f := range trC.frames {
		if strings.Contains(f.content, marker) {
			trC.mu.Unlock()
			t.Fatalf("Scenario C frame %d leaked PEM body before cancel", i)
		}
	}
	trC.mu.Unlock()
}

func TestClientEnterChatAndReplyWelcomeText(t *testing.T) {
	var _ WelcomeTransport = (*Client)(nil)

	offlineClient := NewClient(ClientOptions{BotID: "bot-1", BotSecret: "sec-1"})
	if err := offlineClient.ReplyWelcomeText(context.Background(), ReplyContext{ReqID: "r1", ChatID: "bob", ChatType: "single", UserID: "bob"}, "hi"); !errors.Is(err, errOffline) {
		t.Fatalf("expected errOffline when disconnected, got %v", err)
	}
	if err := offlineClient.ReplyWelcomeText(context.Background(), ReplyContext{ReqID: "r1", ChatID: "bob", ChatType: "single", UserID: "bob", subscription: 1}, "hi"); !errors.Is(err, ErrReconnected) {
		t.Fatalf("expected ErrReconnected on stale subscription, got %v", err)
	}

	upgrader := websocket.Upgrader{}
	welcomeFrames := make(chan Frame, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		var sub Frame
		if err := conn.ReadJSON(&sub); err != nil || sub.Cmd != "aibot_subscribe" {
			return
		}
		zero := 0
		_ = conn.WriteJSON(Frame{Headers: sub.Headers, ErrCode: &zero, ErrMsg: "ok"})

		// 1. Stale enter_chat (>10m old) should be dropped silently.
		staleBody, _ := json.Marshal(map[string]any{
			"msgid":       "ev-stale",
			"aibotid":     "bot-1",
			"chattype":    "single",
			"create_time": time.Now().Add(-20 * time.Minute).Unix(),
			"from":        map[string]string{"userid": "stale-user"},
			"msgtype":     "event",
			"event":       map[string]string{"eventtype": "enter_chat"},
		})
		_ = conn.WriteJSON(Frame{Cmd: "aibot_event_callback", Headers: FrameHeaders{ReqID: "req-stale"}, Body: staleBody})

		// 2. First valid enter_chat triggers an intentional panic in handler to verify recovery.
		panicBody, _ := json.Marshal(map[string]any{
			"msgid":       "ev-panic",
			"aibotid":     "bot-1",
			"chattype":    "single",
			"create_time": time.Now().Unix(),
			"from":        map[string]string{"userid": "panic-user"},
			"msgtype":     "event",
			"event":       map[string]string{"eventtype": "enter_chat"},
		})
		_ = conn.WriteJSON(Frame{Cmd: "aibot_event_callback", Headers: FrameHeaders{ReqID: "req-panic"}, Body: panicBody})

		// 3. Second valid enter_chat sends a welcome reply containing a secret to verify wire format + redaction.
		validBody, _ := json.Marshal(map[string]any{
			"msgid":       "ev-welcome",
			"aibotid":     "bot-1",
			"chattype":    "single",
			"create_time": time.Now().Unix(),
			"from":        map[string]string{"userid": "bob"},
			"msgtype":     "event",
			"event":       map[string]string{"eventtype": "enter_chat"},
		})
		_ = conn.WriteJSON(Frame{Cmd: "aibot_event_callback", Headers: FrameHeaders{ReqID: "req-welcome-1"}, Body: validBody})

		var reply Frame
		if err := conn.ReadJSON(&reply); err != nil {
			return
		}
		welcomeFrames <- reply
		_ = conn.WriteJSON(Frame{Headers: reply.Headers, ErrCode: &zero, ErrMsg: "ok"})
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	gotEvent := make(chan *EnterChatEvent, 2)
	replyErrCh := make(chan error, 1)

	client := NewClient(ClientOptions{
		Name:      "welcome-bot",
		BotID:     "bot-1",
		BotSecret: "sec-1",
		WSURL:     wsURL,
		OnEnterChat: func(c *Client, ev *EnterChatEvent) {
			if ev.UserID == "panic-user" {
				panic("simulated enter_chat panic")
			}
			gotEvent <- ev
			replyErrCh <- c.ReplyWelcomeText(context.Background(), ev.ReplyCtx, "你好 bob！测试脱敏 Bearer secret_welcome_token_123456")
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer client.Stop()

	select {
	case ev := <-gotEvent:
		if ev.UserID != "bob" || ev.ChatType != "single" || ev.ChatID != "~dm~bob" || ev.BotName != "welcome-bot" || ev.ReplyCtx.ReqID != "req-welcome-1" {
			t.Fatalf("unexpected EnterChatEvent: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for EnterChatEvent after panic recovery")
	}

	select {
	case err := <-replyErrCh:
		if err != nil {
			t.Fatalf("ReplyWelcomeText failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ReplyWelcomeText ACK")
	}

	select {
	case wf := <-welcomeFrames:
		if wf.Cmd != "aibot_respond_welcome_msg" || wf.Headers.ReqID != "req-welcome-1" {
			t.Fatalf("unexpected welcome frame envelope: %+v", wf)
		}
		var body struct {
			MsgType string      `json:"msgtype"`
			Text    TextPayload `json:"text"`
		}
		if err := json.Unmarshal(wf.Body, &body); err != nil {
			t.Fatal(err)
		}
		if body.MsgType != "text" || !strings.Contains(body.Text.Content, "你好 bob！") || strings.Contains(body.Text.Content, "secret_welcome_token_123456") || !strings.Contains(body.Text.Content, "[REDACTED]") {
			t.Fatalf("unexpected welcome body (or secret leaked): %+v", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server welcome frame")
	}
}
