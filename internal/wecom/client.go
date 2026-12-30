package wecom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	wsPingInterval    = 30 * time.Second
	wsMaxMissedPong   = 2
	wsMaxBackoff      = 30 * time.Second
	wsAckTimeout      = 6 * time.Second
	wsPartWaitBudget  = 90 * time.Second
	wsReconnectWait   = 40 * time.Second
	wsChunkMaxBytes   = 20480 // UTF-8 bytes per Markdown or stream content field
	wsWelcomeMaxBytes = 2048  // UTF-8 bytes per enter_chat text welcome reply
	wsMaxMessageAge   = 10 * time.Minute
	wsMaxInboundFrame = 2 << 20 // Message metadata; media is downloaded separately.
)

var (
	ErrAckTimeout = errors.New("wecom: ack timeout")
	// ErrReconnected means a callback was replaced BEFORE writing. An
	// ambiguous write or a missing ACK must never return this sentinel.
	ErrReconnected = errors.New("wecom: callback belongs to an earlier subscription")
	// ErrReconnectTimeout means WaitConnected timed out BEFORE writing any frame.
	ErrReconnectTimeout = errors.New("wecom: timed out waiting for websocket reconnect")
	errOffline          = errors.New("wecom: offline")
)

type MessageHandler func(*Client, *IncomingMessage)
type FeedbackHandler func(*Client, *FeedbackEvent)
type EnterChatHandler func(*Client, *EnterChatEvent)
type StatusHandler func(botName, status string, err error)

type ClientOptions struct {
	Name        string
	BotID       string
	BotSecret   string
	WSURL       string
	OnMessage   MessageHandler
	OnFeedback  FeedbackHandler
	OnEnterChat EnterChatHandler
	OnStatus    StatusHandler
}

type ackResult struct {
	frame Frame
	err   error
}

type Client struct {
	orderMu       sync.Mutex
	tails         map[[2]string]chan struct{}
	opts          ClientOptions
	writeMu       sync.Mutex
	conn          *websocket.Conn
	onlineMu      sync.Mutex
	onlineCh      chan struct{} // closed while subscribed & connected; open while disconnected
	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup
	reqSeq        atomic.Int64
	subscription  atomic.Uint64
	missedPong    atomic.Int32
	connected     atomic.Bool
	kickedByOther atomic.Bool
	pendingAcks   sync.Map // req_id -> chan ackResult
	pacer         *OutboundPacer
	stopOnce      sync.Once
}

func NewClient(opts ClientOptions) *Client {
	if strings.TrimSpace(opts.WSURL) == "" {
		opts.WSURL = DefaultWSEndpoint
	}
	return &Client{
		opts:     opts,
		tails:    make(map[[2]string]chan struct{}),
		onlineCh: make(chan struct{}),
		pacer:    NewOutboundPacer(0, 0),
	}
}

func (c *Client) setOnline(on bool) {
	c.onlineMu.Lock()
	defer c.onlineMu.Unlock()
	was := c.connected.Swap(on)
	if on && !was {
		close(c.onlineCh)
	} else if !on && was {
		c.onlineCh = make(chan struct{})
	}
}

// WaitConnected blocks until the WebSocket is subscribed or maxWait/ctx expires,
// preventing final replies from being dropped during brief network/VPN reconnects.
func (c *Client) WaitConnected(ctx context.Context, maxWait time.Duration) error {
	var stopped <-chan struct{}
	if c.ctx != nil {
		stopped = c.ctx.Done()
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.ctx != nil && c.ctx.Err() != nil {
			return c.ctx.Err()
		}
		c.onlineMu.Lock()
		ch, connected := c.onlineCh, c.connected.Load()
		c.onlineMu.Unlock()
		if connected {
			return nil
		}
		select {
		case <-ch:
			// Recheck in case a short-lived subscription already closed.
		case <-ctx.Done():
			return ctx.Err()
		case <-stopped:
			return c.ctx.Err()
		case <-timer.C:
			return ErrReconnectTimeout
		}
	}
}

func (c *Client) Name() string  { return c.opts.Name }
func (c *Client) BotID() string { return c.opts.BotID }
func (c *Client) Connected() bool {
	return c.connected.Load()
}

func (c *Client) Start(parent context.Context) error {
	if strings.TrimSpace(c.opts.BotID) == "" || strings.TrimSpace(c.opts.BotSecret) == "" {
		return errors.New("wecom: bot_id and bot_secret are required")
	}
	c.ctx, c.cancel = context.WithCancel(parent)
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.connectLoop()
	}()
	return nil
}

func (c *Client) Stop() error {
	c.stopOnce.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
		c.writeMu.Lock()
		conn := c.conn
		c.writeMu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
		c.wg.Wait()
	})
	return nil
}

func (c *Client) nextReqID(prefix string) string {
	return fmt.Sprintf("%s_%d_%d", prefix, time.Now().UnixMilli(), c.reqSeq.Add(1))
}

func (c *Client) emitStatus(status string, err error) {
	if c.opts.OnStatus != nil {
		c.opts.OnStatus(c.opts.Name, status, err)
	}
}

func (c *Client) connectLoop() {
	backoff := time.Second
	for {
		if c.ctx.Err() != nil {
			return
		}
		started := time.Now()
		err := c.runOnce()
		c.setOnline(false)
		if c.ctx.Err() != nil {
			c.emitStatus("stopped", nil)
			return
		}
		if time.Since(started) > 2*wsPingInterval {
			backoff = time.Second
		}
		if c.kickedByOther.Swap(false) {
			err = errDisplaced
			backoff = max(backoff, 10*time.Second)
		}
		c.emitStatus("reconnecting", err)
		slog.Warn("wecom ws disconnected, retrying", "bot", c.opts.Name, "backoff", backoff, "err", err)
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-c.ctx.Done():
			timer.Stop()
			return
		}
		backoff *= 2
		if backoff > wsMaxBackoff {
			backoff = wsMaxBackoff
		}
	}
}

func (c *Client) runOnce() error {
	slog.Info("wecom ws dialing", "bot", c.opts.Name)
	conn, _, err := websocket.DefaultDialer.DialContext(c.ctx, c.opts.WSURL, nil)
	if err != nil {
		return connectionError("dial", err)
	}

	c.writeMu.Lock()
	conn.SetReadLimit(wsMaxInboundFrame)
	c.conn = conn
	c.writeMu.Unlock()

	defer func() {
		c.writeMu.Lock()
		c.setOnline(false)
		c.conn = nil
		c.drainPendingAcks(errors.New("wecom: connection closed"))
		c.writeMu.Unlock()
		_ = conn.Close()
	}()

	subReqID := c.nextReqID("aibot_subscribe")
	subFrame := map[string]any{
		"cmd":     "aibot_subscribe",
		"headers": map[string]string{"req_id": subReqID},
		"body": map[string]string{
			"bot_id": c.opts.BotID,
			"secret": c.opts.BotSecret,
		},
	}
	if err := c.writeJSON(c.ctx, subFrame); err != nil {
		return connectionError("subscribe write", err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	var subResp Frame
	if err := conn.ReadJSON(&subResp); err != nil {
		return connectionError("subscribe read", err)
	}
	_ = conn.SetReadDeadline(time.Time{})

	if subResp.Headers.ReqID != subReqID || subResp.ErrCode == nil {
		return errInvalidSubscription
	}
	if *subResp.ErrCode != 0 {
		return subscriptionRejected(*subResp.ErrCode)
	}

	c.missedPong.Store(0)
	c.subscription.Add(1)
	c.setOnline(true)
	c.emitStatus("connected", nil)
	slog.Info("wecom ws subscribed", "bot", c.opts.Name, "bot_id", maskBotID(c.opts.BotID))

	hbCtx, hbCancel := context.WithCancel(c.ctx)
	defer hbCancel()
	go c.heartbeat(hbCtx, conn)

	for {
		if c.ctx.Err() != nil {
			return c.ctx.Err()
		}
		_ = conn.SetReadDeadline(time.Now().Add((wsMaxMissedPong + 2) * wsPingInterval))
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return connectionError("read", err)
		}
		var frame Frame
		if err := json.Unmarshal(raw, &frame); err != nil {
			slog.Warn("wecom ws invalid json frame", "bot", c.opts.Name, "err", err)
			continue
		}
		c.handleFrame(frame)
	}
}

func (c *Client) heartbeat(ctx context.Context, conn *websocket.Conn) {
	ticker := time.NewTicker(wsPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if c.missedPong.Load() >= wsMaxMissedPong {
				slog.Warn("wecom ws heartbeat missed threshold, closing", "bot", c.opts.Name)
				_ = conn.Close()
				return
			}
			c.missedPong.Add(1)
			ping := map[string]any{
				"cmd":     "ping",
				"headers": map[string]string{"req_id": c.nextReqID("ping")},
			}
			if err := c.writeJSON(ctx, ping); err != nil {
				slog.Warn("wecom ws ping failed", "bot", c.opts.Name, "err", err)
				_ = conn.Close()
				return
			}
		}
	}
}

func (c *Client) drainPendingAcks(err error) {
	var keys []any
	c.pendingAcks.Range(func(k, v any) bool {
		if ch, ok := v.(chan ackResult); ok {
			select {
			case ch <- ackResult{err: err}:
			default:
			}
		}
		keys = append(keys, k)
		return true
	})
	for _, k := range keys {
		c.pendingAcks.Delete(k)
	}
}

func (c *Client) handleFrame(frame Frame) {
	switch frame.Cmd {
	case "aibot_msg_callback":
		c.handleMsgCallback(frame)
	case "aibot_event_callback":
		c.handleEventCallback(frame)
	case "":
		reqID := frame.Headers.ReqID
		if strings.HasPrefix(reqID, "ping_") {
			if frame.ErrCode != nil && *frame.ErrCode != 0 {
				c.closeCurrent()
				return
			}
			c.missedPong.Store(0)
			return
		}
		var ackErr error
		if frame.ErrCode == nil {
			ackErr = errors.New("wecom: missing ACK status")
		} else if *frame.ErrCode != 0 {
			ackErr = fmt.Errorf("%w errcode=%d", ErrAckRejected, *frame.ErrCode)
		}
		if chVal, ok := c.pendingAcks.LoadAndDelete(reqID); ok {
			if ch, ok := chVal.(chan ackResult); ok {
				select {
				case ch <- ackResult{frame: frame, err: ackErr}:
				default:
				}
			}
		}
	default:
		slog.Debug("wecom ws ignoring cmd", "bot", c.opts.Name, "cmd", frame.Cmd)
	}
}

func (c *Client) handleMsgCallback(frame Frame) {
	var body MsgCallbackBody
	if err := json.Unmarshal(frame.Body, &body); err != nil {
		slog.Warn("wecom ws parse msg callback failed", "bot", c.opts.Name, "err", err)
		return
	}
	if body.CreateTime > 0 {
		ts := body.CreateTime
		if ts > 1e12 {
			ts /= 1000
		}
		if time.Since(time.Unix(ts, 0)) > wsMaxMessageAge {
			slog.Debug("wecom ws dropping stale message", "bot", c.opts.Name, "msgid", body.MsgID)
			return
		}
	}
	chatID := strings.TrimSpace(body.ChatID)
	if body.ChatType != "single" && body.ChatType != "group" || strings.TrimSpace(body.From.UserID) == "" || strings.TrimSpace(body.MsgID) == "" {
		return
	}
	if body.ChatType == "group" && chatID == "" {
		return
	}
	if body.ChatType == "single" {
		chatID = body.From.UserID
	}
	rctx := ReplyContext{
		subscription: c.subscription.Load(),
		ReqID:        frame.Headers.ReqID,
		ChatID:       chatID,
		ChatType:     body.ChatType,
		UserID:       body.From.UserID,
	}

	key := [2]string{rctx.conversationID(), body.From.UserID}
	c.orderMu.Lock()
	prev := c.tails[key]
	next := make(chan struct{})
	c.tails[key] = next
	c.orderMu.Unlock()
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		release := sync.OnceFunc(func() {
			c.orderMu.Lock()
			if c.tails[key] == next {
				delete(c.tails, key)
			}
			close(next)
			c.orderMu.Unlock()
		})
		defer release()
		if prev != nil {
			select {
			case <-prev:
			case <-c.ctx.Done():
				return
			}
		}
		defer func() {
			if r := recover(); r != nil {
				slog.Error("wecom message handler panic recovered",
					"bot", c.opts.Name, "msgid", body.MsgID, "panic", r, "stack", string(debug.Stack()))
			}
		}()
		msg := c.buildIncomingMessage(&body, rctx)
		if msg == nil {
			return
		}
		msg.release = release
		if c.opts.OnMessage != nil {
			c.opts.OnMessage(c, msg)
		}
	}()
}

func (c *Client) handleEventCallback(frame Frame) {
	var body EventCallbackBody
	if err := json.Unmarshal(frame.Body, &body); err != nil {
		slog.Warn("wecom ws parse event callback failed", "bot", c.opts.Name, "err", err)
		return
	}
	switch body.Event.EventType {
	case "feedback_event":
		fb := body.Event.FeedbackEvent
		if fb == nil || fb.ID == "" || c.opts.OnFeedback == nil {
			return
		}
		target := ReplyContext{ChatID: strings.TrimSpace(body.ChatID), ChatType: body.ChatType, UserID: body.From.UserID}
		ev := &FeedbackEvent{
			BotName:    c.opts.Name,
			MsgID:      body.MsgID,
			ChatID:     target.conversationID(),
			ChatType:   body.ChatType,
			Voter:      body.From.UserID,
			StreamID:   fb.ID,
			Rating:     fb.Type,
			Reasons:    fb.InaccurateReasonList,
			Comment:    CleanText(fb.Content),
			CreateTime: body.CreateTime,
		}
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("wecom feedback handler panic recovered",
						"bot", c.opts.Name, "panic", r, "stack", string(debug.Stack()))
				}
			}()
			c.opts.OnFeedback(c, ev)
		}()
	case "enter_chat":
		if c.opts.OnEnterChat == nil || strings.TrimSpace(frame.Headers.ReqID) == "" {
			return
		}
		if body.CreateTime > 0 {
			ts := body.CreateTime
			if ts > 1e12 {
				ts /= 1000
			}
			if time.Since(time.Unix(ts, 0)) > wsMaxMessageAge {
				slog.Debug("wecom ws dropping stale enter_chat", "bot", c.opts.Name, "msgid", body.MsgID)
				return
			}
		}
		userID := strings.TrimSpace(body.From.UserID)
		if userID == "" {
			return
		}
		chatType := strings.TrimSpace(body.ChatType)
		chatID := strings.TrimSpace(body.ChatID)
		if chatType == "" && chatID == "" {
			chatType = "single"
		}
		if chatType == "single" {
			chatID = userID
		} else if chatType != "group" || chatID == "" {
			return
		}
		rctx := ReplyContext{
			subscription: c.subscription.Load(),
			ReqID:        frame.Headers.ReqID,
			ChatID:       chatID,
			ChatType:     chatType,
			UserID:       userID,
		}
		ev := &EnterChatEvent{
			BotName:    c.opts.Name,
			BotID:      c.opts.BotID,
			MsgID:      body.MsgID,
			ChatID:     rctx.conversationID(),
			ChatType:   chatType,
			UserID:     userID,
			CreateTime: body.CreateTime,
			ReplyCtx:   rctx,
		}
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("wecom enter_chat handler panic recovered",
						"bot", c.opts.Name, "panic", r, "stack", string(debug.Stack()))
				}
			}()
			c.opts.OnEnterChat(c, ev)
		}()
	case "disconnected_event":
		c.kickedByOther.Store(true)
		c.closeCurrent()
		slog.Warn("wecom ws server sent disconnected_event (another instance may be using the same bot_id; backing off 10s)", "bot", c.opts.Name)
	default:
		slog.Debug("wecom ws ignoring event", "bot", c.opts.Name, "event", body.Event.EventType)
	}
}

type mediaRef struct {
	payload   MediaPayload
	kind      string
	fromQuote bool
}

func (c *Client) buildIncomingMessage(body *MsgCallbackBody, rctx ReplyContext) *IncomingMessage {
	var curTexts, quoteTexts []string
	var refs []mediaRef
	fromVoice := body.MsgType == "voice"

	addText := func(dst *[]string, s string) {
		if t := CleanText(s); t != "" {
			*dst = append(*dst, t)
		}
	}
	// CleanText trims U+2005, including the delimiter of a standalone
	// mention in the first mixed item. Keep that item intact for parsing.
	var firstText string
	addCurrentText := func(s string) {
		if len(curTexts) == 0 {
			firstText = s
		}
		addText(&curTexts, s)
	}
	addMedia := func(p *MediaPayload, kind string, fromQuote bool) {
		if p != nil && strings.TrimSpace(p.URL) != "" {
			refs = append(refs, mediaRef{payload: *p, kind: kind, fromQuote: fromQuote})
		}
	}

	if body.Mixed != nil && len(body.Mixed.MsgItem) > 0 {
		for _, item := range body.Mixed.MsgItem {
			switch item.MsgType {
			case "text":
				if item.Text != nil {
					addCurrentText(item.Text.Content)
				}
			case "image":
				addMedia(item.Image, "image", false)
			case "file":
				addMedia(item.File, "file", false)
			}
		}
		// Some callbacks carry top-level file/image alongside mixed items.
		if body.MsgType == "file" {
			addMedia(body.File, "file", false)
		}
		if body.MsgType == "image" {
			addMedia(body.Image, "image", false)
		}
	} else {
		switch body.MsgType {
		case "voice":
			addCurrentText(body.Voice.EffectiveText())
		default:
			addCurrentText(body.Text.Content)
		}
		addMedia(body.Image, "image", false)
		if body.MsgType == "file" {
			addMedia(body.File, "file", false)
		}
	}

	hasQuote := body.Quote != nil
	if q := body.Quote; q != nil {
		switch q.MsgType {
		case "text":
			if q.Text != nil {
				addText(&quoteTexts, q.Text.Content)
			}
		case "voice":
			if q.Voice != nil {
				addText(&quoteTexts, q.Voice.EffectiveText())
			}
		case "image":
			addMedia(q.Image, "image", true)
			quoteTexts = append(quoteTexts, "[引用图片]")
		case "file":
			addMedia(q.File, "file", true)
			quoteTexts = append(quoteTexts, "[引用文件]")
		case "mixed":
			if q.Mixed != nil {
				for _, item := range q.Mixed.MsgItem {
					switch item.MsgType {
					case "text":
						if item.Text != nil {
							addText(&quoteTexts, item.Text.Content)
						}
					case "image":
						addMedia(item.Image, "image", true)
						quoteTexts = append(quoteTexts, "[引用图片]")
					case "file":
						addMedia(item.File, "file", true)
						quoteTexts = append(quoteTexts, "[引用文件]")
					}
				}
			}
		}
	}

	rawText := strings.Join(curTexts, "\n")
	text := rawText
	if body.ChatType == "group" && len(curTexts) > 0 {
		curTexts[0] = firstText
		text = stripLeadingMention(strings.Join(curTexts, "\n"), c.opts.BotID, body.AibotID, c.opts.Name)
	}
	quoteText := strings.Join(quoteTexts, "\n")

	empty := text == "" && quoteText == "" && len(refs) == 0
	mentionOnly := empty && body.ChatType == "group" && rawText != "" && !hasQuote && !fromVoice
	if empty && !mentionOnly {
		return nil
	}
	return &IncomingMessage{
		MentionOnly: mentionOnly,
		BotName:     c.opts.Name,
		BotID:       c.opts.BotID,
		MsgID:       body.MsgID,
		ChatID:      rctx.conversationID(),
		ChatType:    body.ChatType,
		UserID:      body.From.UserID,
		Text:        text,
		RawText:     rawText,
		QuoteText:   quoteText,
		HasQuote:    hasQuote,
		FromVoice:   fromVoice,
		CreateTime:  body.CreateTime,
		media:       refs,
		ReplyCtx:    rctx,
	}
}

func (c *Client) writeJSON(ctx context.Context, frame any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.writeJSONLocked(ctx, frame)
}

func (c *Client) writeJSONLocked(ctx context.Context, frame any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.conn == nil {
		return errors.New("wecom: not connected")
	}
	deadline := time.Now().Add(10 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = c.conn.SetWriteDeadline(deadline)
	defer c.conn.SetWriteDeadline(time.Time{})
	err := c.conn.WriteJSON(frame)
	if err != nil {
		_ = c.conn.Close()
	}
	return err
}

// ReplyStreamFrame sends one aibot_respond_msg stream frame.
// Final frames wait briefly for a transient WS reconnect so completed answers are not lost.
func (c *Client) ReplyStreamFrame(ctx context.Context, rctx ReplyContext, streamID, content string, finish, attachFeedback bool) error {
	if rctx.ReqID == "" || streamID == "" || content == "" {
		return errors.New("wecom: invalid stream reply parameters")
	}
	if rctx.subscription != 0 && (!c.Connected() || rctx.subscription != c.subscription.Load()) {
		return ErrReconnected
	}
	waitReconnect := finish && !rctx.statusOnly
	if waitReconnect {
		if err := c.WaitConnected(ctx, wsReconnectWait); err != nil {
			return err
		}
		if rctx.subscription != 0 && rctx.subscription != c.subscription.Load() {
			return ErrReconnected
		}
	}
	if !finish || rctx.statusOnly {
		if !c.Connected() {
			if rctx.subscription != 0 {
				return ErrReconnected
			}
			return errOffline
		}
		if !c.pacer.TryProgress(rctx.conversationID()) {
			return errThrottled
		}
	} else if err := c.pacer.Wait(ctx, rctx.conversationID()); err != nil {
		return err
	}
	streamBody := map[string]any{
		"id":      streamID,
		"finish":  finish,
		"content": RepairBoldFlanking(RedactSecrets(content)),
	}
	if attachFeedback {
		streamBody["feedback"] = map[string]string{"id": streamID}
	}
	frame := map[string]any{
		"cmd":     "aibot_respond_msg",
		"headers": map[string]string{"req_id": rctx.ReqID},
		"body": map[string]any{
			"msgtype": "stream",
			"stream":  streamBody,
		},
	}
	// Only reset the shared WS on an ambiguous final-frame ACK; a timed-out
	// progress frame is isolated to its own StreamResponder instead of dropping
	// every active group on this connection.
	return c.writeAndWaitAck(ctx, frame, rctx.ReqID, rctx.subscription, waitReconnect, waitReconnect)
}

// ReplyText sends a quick single-frame final stream reply.
func (c *Client) ReplyText(ctx context.Context, rctx ReplyContext, content string) error {
	return c.ReplyStreamFrame(ctx, rctx, c.nextReqID("reply"), content, true, false)
}

// ReplyWelcomeText responds to a single-chat enter_chat event via
// aibot_respond_welcome_msg. It never waits across reconnects or resets the
// shared WebSocket on timeout because welcome req_ids expire quickly.
func (c *Client) ReplyWelcomeText(ctx context.Context, rctx ReplyContext, content string) error {
	redacted := RedactSecrets(content)
	if rctx.ReqID == "" || strings.TrimSpace(redacted) == "" {
		return errors.New("wecom: invalid welcome reply parameters")
	}
	if len(redacted) > wsWelcomeMaxBytes {
		redacted = SplitByBytes(redacted, wsWelcomeMaxBytes)[0]
	}
	if rctx.subscription != 0 && (!c.Connected() || rctx.subscription != c.subscription.Load()) {
		return ErrReconnected
	}
	if !c.Connected() {
		return errOffline
	}
	if !c.pacer.TryProgress(rctx.conversationID()) {
		return errThrottled
	}
	frame := map[string]any{
		"cmd":     "aibot_respond_welcome_msg",
		"headers": map[string]string{"req_id": rctx.ReqID},
		"body": map[string]any{
			"msgtype": "text",
			"text": map[string]string{
				"content": redacted,
			},
		},
	}
	return c.writeAndWaitAck(ctx, frame, rctx.ReqID, rctx.subscription, false, false)
}

// SendMarkdownConfirmed explicitly addresses the callback's conversation.
// The last part carries the original feedback ID after a stream detaches.
func (c *Client) SendMarkdownConfirmed(ctx context.Context, target ReplyContext, content, feedbackID string) (int, int, error) {
	chatID, kind := target.ChatID, 2
	switch target.ChatType {
	case "single":
		chatID, kind = target.UserID, 1
	case "group":
	default:
		return 0, 0, errors.New("wecom: missing proactive recipient type")
	}
	if chatID == "" || content == "" {
		return 0, 0, errors.New("wecom: invalid proactive send parameters")
	}
	parts := SplitByBytes(RepairBoldFlanking(RedactSecrets(content)), wsChunkMaxBytes)
	for i, part := range parts {
		if err := c.WaitConnected(ctx, wsReconnectWait); err != nil {
			return i, len(parts), err
		}
		if err := c.pacer.Wait(ctx, target.conversationID()); err != nil {
			return i, len(parts), err
		}
		reqID := c.nextReqID("aibot_send_msg")
		markdown := map[string]any{"content": part}
		if i == len(parts)-1 && feedbackID != "" {
			markdown["feedback"] = map[string]string{"id": feedbackID}
		}
		frame := map[string]any{
			"cmd":     "aibot_send_msg",
			"headers": map[string]string{"req_id": reqID},
			"body": map[string]any{
				"chatid":    chatID,
				"chat_type": kind,
				"msgtype":   "markdown",
				"markdown":  markdown,
			},
		}
		partCtx, cancel := context.WithTimeout(ctx, wsPartWaitBudget)
		err := c.writeAndWaitAck(partCtx, frame, reqID, 0, true, false)
		cancel()
		if err != nil {
			return i, len(parts), err
		}
	}
	return len(parts), len(parts), nil
}

// Register the ACK and write under one lock. A reconnect cannot drain
// the registration for one connection and send its frame on another.
func (c *Client) writePending(ctx context.Context, frame any, reqID string, subscription uint64, ch chan ackResult) (*websocket.Conn, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.conn == nil || !c.Connected() {
		if subscription != 0 {
			return nil, ErrReconnected
		}
		return nil, errOffline
	}
	if subscription != 0 && subscription != c.subscription.Load() {
		return nil, ErrReconnected
	}
	if _, busy := c.pendingAcks.LoadOrStore(reqID, ch); busy {
		return nil, errors.New("wecom: duplicate pending ACK")
	}
	if err := c.writeJSONLocked(ctx, frame); err != nil {
		c.pendingAcks.CompareAndDelete(reqID, ch)
		return nil, err
	}
	return c.conn, nil
}

func (c *Client) writeAndWaitAck(ctx context.Context, frame any, reqID string, subscription uint64, waitReconnect, resetOnExpire bool) error {
	ch := make(chan ackResult, 1)
	var original *websocket.Conn
	for {
		if waitReconnect {
			if err := c.WaitConnected(ctx, wsReconnectWait); err != nil {
				return err
			}
		}
		var err error
		original, err = c.writePending(ctx, frame, reqID, subscription, ch)
		if errors.Is(err, errOffline) && waitReconnect {
			continue
		}
		if err != nil {
			return err
		}
		break
	}
	timer := time.NewTimer(wsAckTimeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.err
	case <-ctx.Done():
		c.expireAck(reqID, ch, original, resetOnExpire)
		return ctx.Err()
	case <-timer.C:
		c.expireAck(reqID, ch, original, resetOnExpire)
		return ErrAckTimeout
	}
}

func maskBotID(id string) string {
	r := []rune(strings.TrimSpace(id))
	if len(r) <= 10 {
		return "***"
	}
	return string(r[:6]) + "..." + string(r[len(r)-4:])
}

// LoadMedia runs only after deduplication, authorization and scheduler admission.
func (m *IncomingMessage) LoadMedia(ctx context.Context) error {
	if len(m.media) > 8 {
		return errors.New("每次最多接收 8 个附件")
	}
	refs := m.media
	if len(refs) > 0 {
		dlCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		for i, ref := range refs {
			data, name, mime, err := DownloadMedia(dlCtx, ref.payload.URL, ref.payload.Aeskey, ref.payload.FileName)
			if err != nil {
				return errors.New("附件下载或解密失败，请重新发送")
			}
			if name == "" {
				if ref.kind == "image" {
					name = fmt.Sprintf("image_%d%s", i+1, ImageExtForMime(mime))
				} else {
					name = fmt.Sprintf("attachment_%d.bin", i+1)
				}
			}
			att := MediaAttachment{
				Kind:      ref.kind,
				FileName:  name,
				MimeType:  mime,
				Data:      data,
				FromQuote: ref.fromQuote,
			}
			if ref.kind == "image" {
				m.Images = append(m.Images, att)
			} else {
				m.Files = append(m.Files, att)
			}
		}
	}

	m.media = nil
	return nil
}

// Progress and final frames share the callback req_id. Reset the connection
// only when requested (e.g., an ambiguous final-frame ACK); non-critical
// progress timeouts detach only their own StreamResponder to proactive send.
func (c *Client) expireAck(id string, ch chan ackResult, original *websocket.Conn, resetConn bool) {
	if !c.pendingAcks.CompareAndDelete(id, ch) {
		return
	}
	if !resetConn || strings.HasPrefix(id, "aibot_send_msg_") {
		return
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.conn != nil && c.conn == original {
		c.setOnline(false)
		_ = original.Close()
	}
}
func (c *Client) closeCurrent() {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.conn != nil {
		_ = c.conn.Close()
	}
}
