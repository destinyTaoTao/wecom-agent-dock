package wecom

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type partialSend struct {
	timedTransport
	calls  int
	notice string
}

func (p *partialSend) SendMarkdownConfirmed(_ context.Context, _ ReplyContext, body, _ string) (int, int, error) {
	p.calls++
	if p.calls == 1 {
		return 1, 2, errors.New("missing ACK")
	}
	p.notice = body
	return 1, 1, nil
}
func TestFailedPartDoesNotSuggestMissingRecovery(t *testing.T) {
	tr := &partialSend{}
	s := NewStreamResponder(t.Context(), tr, ReplyContext{ChatID: "room", ChatType: "group"}, time.Second, false)
	s.detached = true
	if _, err := s.Finish(t.Context(), "no cached answer"); err == nil || tr.calls != 2 || strings.Contains(tr.notice, "/last") || !strings.Contains(tr.notice, "已确认 1 段") {
		t.Fatal("incorrect delivery advice", tr.notice)
	}
}

func TestFailedPartSuggestsVerifiedCache(t *testing.T) {
	tr := &partialSend{}
	s := NewStreamResponder(t.Context(), tr, ReplyContext{ChatID: "room", ChatType: "group"}, time.Second, false)
	s.detached = true
	s.cfg.MentionPrefix = "<@reader> "
	s.cfg.MentionDetached = true
	if _, err := s.FinishAnswer(t.Context(), "cached answer", true); err == nil || tr.calls != 2 || !strings.Contains(tr.notice, "/last") || !strings.HasPrefix(tr.notice, "<@reader>") {
		t.Fatal("missing recovery advice", tr.notice)
	}
}

func TestRevokedTurnDropsBufferedPreview(t *testing.T) {
	tr := &timedTransport{}
	s := NewStreamResponder(t.Context(), tr, ReplyContext{ChatID: "room", ChatType: "group"}, time.Second, false)
	ctx, revoke := context.WithCancel(t.Context())
	s.BindProgress(ctx)
	s.UpdatePreview("old preview")
	revoke()
	s.sendProgressNow()
	if _, err := s.Finish(t.Context(), "cancelled"); err != nil {
		t.Fatal(err)
	}
	if len(tr.frames) != 1 || tr.frames[0].content != "cancelled" || !tr.frames[0].finish {
		t.Fatal("stale content emitted or cancellation suppressed")
	}
}
