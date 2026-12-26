package wecom

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type timeoutFrames struct {
	fakeTransport
	seals atomic.Int32
}

func (r *timeoutFrames) ReplyStreamFrame(_ context.Context, _ ReplyContext, _ string, _ string, finish, _ bool) error {
	if finish {
		r.seals.Add(1)
		return nil
	}
	return ErrAckTimeout
}

func TestProgressTimeoutStillSeals(t *testing.T) {
	f := &timeoutFrames{}
	c := defaultStreamConfig(time.Second, true)
	c.StreamWindow = 20 * time.Millisecond
	c.StreamGraceWindow = 65 * time.Millisecond
	s := NewStreamResponderWithConfig(context.Background(), f, ReplyContext{ReqID: "a", ChatID: "g"}, c)
	s.Start("test")
	time.Sleep(110 * time.Millisecond)
	before := f.seals.Load()
	_, e := s.Finish(context.Background(), "done")
	t.Logf("seal attempts before finish=%d after=%d pushed=%d err=%v", before, f.seals.Load(), len(f.sentMsgs), e)
	if before != 1 || f.seals.Load() != 1 || e != nil || len(f.sentMsgs) != 1 {
		t.Error("no seal before expiry")
	}
}
