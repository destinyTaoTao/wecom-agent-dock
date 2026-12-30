package wecom

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ErrAckRejected is an explicit negative server response, never a timeout
// or a missing ACK. Only a definite refusal permits a second delivery path.
var ErrAckRejected = errors.New("wecom ack rejected")

func CanSendProactively(err error) bool {
	return errors.Is(err, ErrReconnected) || errors.Is(err, ErrReconnectTimeout) || errors.Is(err, ErrAckRejected)
}

// Transport is the minimal interface StreamResponder needs, making it trivially testable.
type Transport interface {
	ReplyStreamFrame(ctx context.Context, rctx ReplyContext, streamID, content string, finish, attachFeedback bool) error
	SendMarkdownConfirmed(ctx context.Context, target ReplyContext, content, feedbackID string) (confirmed, total int, err error)
}

// WelcomeTransport is implemented by transports that support WeCom's zero-token
// enter_chat welcome response (aibot_respond_welcome_msg).
type WelcomeTransport interface {
	ReplyWelcomeText(ctx context.Context, rctx ReplyContext, content string) error
}

const (
	DefaultStreamWindow       = 5 * time.Minute
	DefaultStreamGraceWindow  = 5*time.Minute + 30*time.Second
	DefaultStreamDetachGuard  = 3 * time.Second
	DefaultProgressMinSpacing = 2500 * time.Millisecond
	DefaultFirstStageSpacing  = 1 * time.Second
	DefaultMaxStreamBytes     = wsChunkMaxBytes
	DefaultReplyTimeout       = 90 * time.Second
)

// AdaptiveUpdateSpacing returns the recommended MinUpdateSpacing for a WeCom
// chat given its current number of concurrently active turns, staying well
// inside the per-chat outbound limit. The pacer reserves room for final answers.
func AdaptiveUpdateSpacing(activeInChat int) time.Duration {
	switch {
	case activeInChat <= 1:
		return 1500 * time.Millisecond
	case activeInChat == 2:
		return 2500 * time.Millisecond
	default:
		return 4 * time.Second
	}
}

type StreamConfig struct {
	StreamWindow      time.Duration
	StreamGraceWindow time.Duration
	StreamDetachGuard time.Duration
	ProgressInterval  time.Duration
	MinUpdateSpacing  time.Duration
	FirstStageSpacing time.Duration // optional shorter spacing for the first stage/preview refresh after frame #1; <=0 falls back to MinUpdateSpacing
	MaxStreamBytes    int
	EnableFeedback    bool
	MentionPrefix     string // optional "<@userid> " prefix for group replies
	MentionDetached   bool   // prepend MentionPrefix on detached proactive messages
	MentionInline     bool   // prepend MentionPrefix on inline stream final answers
}

func defaultStreamConfig(progressInterval time.Duration, enableFeedback bool) StreamConfig {
	if progressInterval <= 0 {
		progressInterval = 12 * time.Second
	}
	return StreamConfig{
		StreamWindow:      DefaultStreamWindow,
		StreamGraceWindow: DefaultStreamGraceWindow,
		StreamDetachGuard: DefaultStreamDetachGuard,
		ProgressInterval:  progressInterval,
		MinUpdateSpacing:  DefaultProgressMinSpacing,
		FirstStageSpacing: DefaultFirstStageSpacing,
		MaxStreamBytes:    DefaultMaxStreamBytes,
		EnableFeedback:    enableFeedback,
	}
}

// StreamResponder manages one WeCom callback stream lifecycle:
//   - Emits immediate progress placeholder with feedback_id on frame #1
//   - Throttles live stage updates within WeCom's outbound quota
//   - Seals the stream bubble at the configured cutoff (within WeCom's 10-minute window)
//     and delivers late or oversized answers via ACK-confirmed proactive messages
type StreamResponder struct {
	wire                sync.Mutex // serialize progress, timed detach and final ACK on one req_id
	mu                  sync.Mutex
	transport           Transport
	rctx                ReplyContext
	cfg                 StreamConfig
	streamID            string
	started             time.Time
	lastSent            time.Time
	stage               string
	preview             string
	timer               *time.Timer
	rev                 uint64
	sentRev             uint64
	sending             bool
	firstUpdatePending  bool
	firstUpdateConsumed bool
	sent                bool
	detached            bool
	streamClosed        bool
	done                bool
	runCtx              context.Context
}

func NewStreamResponder(runCtx context.Context, tr Transport, rctx ReplyContext, progressInterval time.Duration, enableFeedback bool) *StreamResponder {
	return NewStreamResponderWithConfig(runCtx, tr, rctx, defaultStreamConfig(progressInterval, enableFeedback))
}

func NewStreamResponderWithConfig(runCtx context.Context, tr Transport, rctx ReplyContext, cfg StreamConfig) *StreamResponder {
	return &StreamResponder{
		transport: tr,
		rctx:      rctx,
		cfg:       cfg,
		streamID:  newStreamID(),
		started:   time.Now(),
		runCtx:    runCtx,
	}
}

func (s *StreamResponder) StreamID() string { return s.streamID }
func (s *StreamResponder) Tag() string      { return "📌 " + s.streamID[:6] + " · " }

func (s *StreamResponder) Detached() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.detached
}

// Start sends the initial progress frame immediately (within <1s) and schedules periodic updates.
func (s *StreamResponder) Start(initialStage string) {
	s.mu.Lock()
	if s.done || s.detached {
		s.mu.Unlock()
		return
	}
	s.stage = initialStage
	s.started = time.Now()
	s.rev++
	s.mu.Unlock()

	s.sendProgressNow()
}

// BindProgress changes queued progress to the admitted turn's lifetime.
// Revocation and timeout must also suppress already buffered previews. The
// final cancellation notice uses its own context.
func (s *StreamResponder) BindProgress(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runCtx = ctx
}

// UpdateStage updates the live status label; pushes immediately if spacing allows,
// otherwise schedules the timer right at the next allowed slot.
func (s *StreamResponder) UpdateStage(stage string) {
	if stage == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done || s.detached || s.runCtx.Err() != nil {
		return
	}
	if s.stage == stage && s.preview == "" {
		return
	}
	s.stage = stage
	s.preview = ""
	s.rev++
	if s.sent && !s.firstUpdateConsumed {
		s.firstUpdatePending = true
	}
	if s.timer != nil && s.sent && !s.sending {
		delay := s.clampToWindowLocked(time.Until(s.lastSent.Add(s.updateSpacingLocked())))
		s.timer.Reset(delay)
	}
}

// UpdatePreview streams partial answer text into the active WeCom bubble so
// users start reading long answers immediately while generation continues.
// Redact the full accumulated text BEFORE truncating so sensitive blocks whose
// closing delimiter lies beyond the preview cutoff can never leak.
func (s *StreamResponder) UpdatePreview(text string) {
	text = strings.TrimSpace(RedactSecrets(text))
	if text == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done || s.detached || s.runCtx.Err() != nil {
		return
	}
	const maxPreviewBytes = 12000
	if len(text) > maxPreviewBytes {
		text = SplitByBytes(text, maxPreviewBytes)[0] + "\n…"
	}
	if s.preview == text {
		return
	}
	s.preview = text
	s.rev++
	if s.sent && !s.firstUpdateConsumed {
		s.firstUpdatePending = true
	}
	if s.timer != nil && s.sent && !s.sending {
		delay := s.clampToWindowLocked(time.Until(s.lastSent.Add(s.updateSpacingLocked())))
		s.timer.Reset(delay)
	}
}

func (s *StreamResponder) updateSpacingLocked() time.Duration {
	spacing := s.cfg.MinUpdateSpacing
	if spacing <= 0 {
		return 0
	}
	if !s.firstUpdateConsumed && s.cfg.FirstStageSpacing > 0 && s.cfg.FirstStageSpacing < spacing {
		return s.cfg.FirstStageSpacing
	}
	return spacing
}

func progressLabel(stage, preview string, elapsed time.Duration) string {
	if preview != "" {
		return preview + "\n\n⏳ 正在生成回答…"
	}
	label := strings.TrimSpace(stage)
	first, _ := utf8.DecodeRuneInString(label)
	if first < 0x1f000 && !(first >= 0x2300 && first <= 0x27ff) {
		label = "⏳ " + label
	}
	if elapsed >= time.Second {
		label += fmt.Sprintf(" · %s", elapsed.Truncate(time.Second))
	}
	if elapsed >= 45*time.Second {
		label += "\n还在处理，结果会发到这里，无需重复提问。"
	}
	return label
}

func (s *StreamResponder) sendProgressNow() {
	s.wire.Lock()
	defer s.wire.Unlock()
	s.mu.Lock()
	if s.done || s.streamClosed || s.runCtx.Err() != nil {
		s.mu.Unlock()
		return
	}
	progressCtx := s.runCtx
	untilDetach := time.Until(s.started.Add(s.cfg.StreamWindow))
	if untilDetach <= 0 {
		s.detached = true
		s.mu.Unlock()
		c, cancel := context.WithTimeout(progressCtx, 25*time.Second)
		defer cancel()
		notice := s.Tag() + "已转后台继续处理，完成后会在这里通知你。发送 `/stop` 可取消。"
		if err := s.seal(c, notice); err != nil {
			slog.Warn("wecom stream detach frame failed", "stream", s.streamID, "err", err)
			// Retry only the status seal while the callback is still valid. Never
			// automatically replay a final answer with unknown delivery status.
			s.mu.Lock()
			if errors.Is(err, ErrReconnected) {
				s.streamClosed = true
			} else if !s.done && time.Since(s.started)+2*time.Second < s.cfg.StreamGraceWindow {
				s.resetTimerLocked(2 * time.Second)
			}
			s.mu.Unlock()
		} else {
			s.mu.Lock()
			s.streamClosed = true
			s.mu.Unlock()
		}
		return
	}
	if s.detached || (s.sent && untilDetach <= s.cfg.StreamDetachGuard) {
		s.resetTimerLocked(untilDetach)
		s.mu.Unlock()
		return
	}
	if s.sent {
		wait := s.cfg.ProgressInterval
		if s.rev != s.sentRev {
			wait = s.updateSpacingLocked()
		}
		if rem := time.Until(s.lastSent.Add(wait)); rem > 0 {
			s.resetTimerLocked(s.clampToWindowLocked(rem))
			s.mu.Unlock()
			return
		}
	}
	label := progressLabel(s.stage, s.preview, time.Since(s.started))
	attachFB := s.cfg.EnableFeedback && !s.sent
	sendingRev := s.rev
	consumingFirstUpdate := s.sent && s.firstUpdatePending
	s.sending = true
	s.mu.Unlock()

	c, cancel := context.WithTimeout(progressCtx, 8*time.Second)
	err := s.transport.ReplyStreamFrame(c, s.rctx, s.streamID, label, false, attachFB)
	cancel()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.sending = false
	if s.done || s.detached {
		return
	}
	if errors.Is(err, ErrReconnected) || errors.Is(err, ErrAckRejected) {
		s.detached = true
		s.streamClosed = true
		return
	}
	// After an uncertain write assume the bubble may have opened and seal it.
	if errors.Is(err, errThrottled) || errors.Is(err, errOffline) {
		slog.Debug("wecom progress frame skipped", "stream", s.streamID, "err", err)
	} else {
		s.sent = true
		s.lastSent = time.Now()
		s.sentRev = sendingRev
		if consumingFirstUpdate {
			s.firstUpdateConsumed = true
			s.firstUpdatePending = false
		}
		if errors.Is(err, ErrAckTimeout) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			// A late ACK for this progress frame could collide with a later
			// inline final frame on the same req_id. Switch this turn's final
			// delivery to proactive aibot_send_msg (fresh unique req_id)
			// without tearing down the shared WebSocket for other chats.
			slog.Warn("wecom progress ACK timed out; switching this turn to proactive final delivery",
				"stream", s.streamID, "err", err)
			s.detached = true
			// Keep the cutoff alive even when there will be no more progress frames.
			s.resetTimerLocked(s.clampToWindowLocked(s.cfg.StreamWindow))
			return
		}
		if err != nil {
			slog.Debug("wecom progress frame failed", "stream", s.streamID, "err", err)
		}
		if s.rev != s.sentRev {
			if !s.firstUpdateConsumed {
				s.firstUpdatePending = true
			}
			s.resetTimerLocked(s.clampToWindowLocked(time.Until(s.lastSent.Add(s.updateSpacingLocked()))))
			return
		}
	}
	s.resetTimerLocked(s.clampToWindowLocked(s.cfg.ProgressInterval))
}

// A status seal is never proof of answer delivery. Its ACK may even belong
// to a previous progress frame with the same callback ID.
func (s *StreamResponder) seal(ctx context.Context, notice string) error {
	rctx := s.rctx
	rctx.statusOnly = true
	return s.transport.ReplyStreamFrame(ctx, rctx, s.streamID, notice, true, false)
}

func (s *StreamResponder) clampToWindowLocked(want time.Duration) time.Duration {
	delay := max(0, want)
	until := time.Until(s.started.Add(s.cfg.StreamWindow))
	if until < delay {
		delay = max(0, until)
	}
	return delay
}

func (s *StreamResponder) resetTimerLocked(delay time.Duration) {
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timer = time.AfterFunc(delay, s.sendProgressNow)
}

// Finish delivers the final answer, sealing the stream bubble or switching cleanly
// to ACK-confirmed proactive markdown chunks if detached or over the stream size limit.
func (s *StreamResponder) Finish(parent context.Context, content string) (deliveredInline bool, err error) {
	return s.FinishAnswer(parent, content, false)
}

// FinishAnswer only advertises /last when the caller has verified an actual
// cached answer. One-shot operations and failed cache writes cannot be replayed.
func (s *StreamResponder) FinishAnswer(parent context.Context, content string, recoverable bool) (deliveredInline bool, err error) {
	s.wire.Lock()
	defer s.wire.Unlock()
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return false, nil
	}
	s.done = true
	if s.timer != nil {
		s.timer.Stop()
	}
	sent := s.sent
	detached := s.detached
	streamClosed := s.streamClosed
	elapsed := time.Since(s.started)
	inlineBody := content
	if s.cfg.MentionInline {
		inlineBody = prependMention(s.cfg.MentionPrefix, content)
	}
	size := len(RepairBoldFlanking(RedactSecrets(inlineBody)))

	if content == "" {
		if !sent || streamClosed {
			s.mu.Unlock()
			return false, nil
		}
		content = "本次处理已停止。"
	}

	if !detached && elapsed >= s.cfg.StreamWindow {
		canInline := sent && !streamClosed && size <= s.cfg.MaxStreamBytes && elapsed < s.cfg.StreamGraceWindow
		if !canInline {
			s.detached = true
			detached = true
		}
	}
	s.mu.Unlock()

	if detached || size > s.cfg.MaxStreamBytes {
		if sent && !streamClosed {
			notice := s.Tag() + "回复内容较长，正在分段发送…"
			if detached {
				notice = s.Tag() + "排查已完成，结果另发如下。"
			}
			// Best-effort seal: if the callback req_id already expired
			// or ACK times out, still deliver the completed answer via aibot_send_msg.
			sealTimeout := min(DefaultReplyTimeout, 5*time.Second)
			if elapsed >= s.cfg.StreamGraceWindow {
				// Try once more to close a dangling bubble, without delaying
				// proactive delivery on an already stale callback.
				sealTimeout = time.Second
			}
			ctx, cancel := context.WithTimeout(parent, sealTimeout)
			if closeErr := s.seal(ctx, notice); closeErr != nil {
				slog.Warn("wecom stream seal failed before proactive delivery, continuing",
					"stream", s.streamID, "err", closeErr)
			} else {
				s.mu.Lock()
				s.streamClosed = true
				s.mu.Unlock()
			}
			cancel()
		}
		return false, s.sendFinalMarkdown(parent, content, detached, recoverable)
	}

	ctx, cancel := context.WithTimeout(parent, DefaultReplyTimeout)
	defer cancel()
	attachFB := s.cfg.EnableFeedback && !sent
	out := content
	if s.cfg.MentionInline && s.cfg.MentionPrefix != "" {
		out = prependMention(s.cfg.MentionPrefix, out)
	}
	if err := s.transport.ReplyStreamFrame(ctx, s.rctx, s.streamID, out, true, attachFB); err != nil {
		if CanSendProactively(err) && parent.Err() == nil {
			s.mu.Lock()
			s.detached = true
			s.streamClosed = true
			s.mu.Unlock()
			return false, s.sendFinalMarkdown(parent, content, true, recoverable)
		}
		return false, err
	}
	return true, nil
}

func (s *StreamResponder) sendFinalMarkdown(parent context.Context, out string, detached, recoverable bool) error {
	if detached {
		prefix := s.Tag()
		if s.cfg.MentionDetached && s.cfg.MentionPrefix != "" {
			prefix = s.cfg.MentionPrefix + prefix
		}
		out = prependMention(prefix, out)
	} else if s.cfg.MentionInline && s.cfg.MentionPrefix != "" {
		out = prependMention(s.cfg.MentionPrefix, out)
	}
	return s.sendProactive(parent, out, recoverable)
}

func (s *StreamResponder) sendProactive(parent context.Context, out string, recoverable bool) error {
	ctxAll, stop := context.WithTimeout(parent, 3*time.Minute)
	defer stop()
	feedbackID := ""
	if s.cfg.EnableFeedback {
		feedbackID = s.streamID
	}
	confirmed, total, err := s.transport.SendMarkdownConfirmed(ctxAll, s.rctx, out, feedbackID)
	if err == nil {
		return nil
	}
	wrapped := fmt.Errorf("wecom confirmed %d/%d parts: %w", confirmed, total, err)
	if parent.Err() != nil || errors.Is(err, context.Canceled) || total == 0 {
		return wrapped
	}
	notice := s.Tag() + fmt.Sprintf("回复共 %d 段，已确认 %d 段，第 %d 段发送未确认。", total, confirmed, confirmed+1)
	if recoverable {
		notice += "可在 30 分钟内发 /last 重发完整答案。"
	} else {
		notice += "请先核实处理结果，避免重复执行。"
	}
	if s.cfg.MentionDetached {
		notice = prependMention(s.cfg.MentionPrefix, notice)
	}
	ctx, cancel := context.WithTimeout(context.Background(), DefaultReplyTimeout)
	defer cancel()
	_, _, _ = s.transport.SendMarkdownConfirmed(ctx, s.rctx, notice, "")
	return wrapped
}

func newStreamID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// prependMention inserts a newline instead of a single space when content starts
// with a Markdown block leader (# heading, > quote, - list, | table, ``` fence,
// or numbered list) so WeCom renders both the @mention and Markdown cleanly.
func prependMention(prefix, content string) string {
	if prefix == "" || content == "" {
		return prefix + content
	}
	trimmed := strings.TrimLeft(content, " \t")
	blockStart := strings.HasPrefix(trimmed, "#") ||
		strings.HasPrefix(trimmed, ">") ||
		strings.HasPrefix(trimmed, "- ") ||
		strings.HasPrefix(trimmed, "* ") ||
		strings.HasPrefix(trimmed, "|") ||
		strings.HasPrefix(trimmed, "```") ||
		strings.HasPrefix(trimmed, "~~~")
	if !blockStart && len(trimmed) >= 3 && trimmed[0] >= '0' && trimmed[0] <= '9' {
		i := 0
		for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
			i++
		}
		if i < len(trimmed)-1 && trimmed[i] == '.' && trimmed[i+1] == ' ' {
			blockStart = true
		}
	}
	if blockStart {
		return strings.TrimRight(prefix, " ") + "\n" + content
	}
	return prefix + content
}
