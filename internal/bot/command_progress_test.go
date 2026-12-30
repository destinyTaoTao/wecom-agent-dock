package bot

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type commandWire struct {
	mu                    sync.Mutex
	progress              chan string
	finalErr, progressErr error
	ids                   []string
	proactive             []string
}

func (w *commandWire) ReplyStreamFrame(ctx context.Context, r wecom.ReplyContext, id, body string, finish, feedback bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if feedback {
		return errors.New("unexpected feedback")
	}
	w.ids = append(w.ids, id)
	if finish {
		return w.finalErr
	}
	w.progress <- body
	return w.progressErr
}
func (w *commandWire) SendMarkdownConfirmed(ctx context.Context, r wecom.ReplyContext, body, feedback string) (int, int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.proactive = append(w.proactive, body)
	return 1, 1, nil
}

func TestCommandProgress(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		progressErr, finalErr error
		want                  int
	}{
		{"ok", nil, nil, 0}, {"rejected", nil, wecom.ErrAckRejected, 1}, {"timeout", nil, wecom.ErrAckTimeout, 0}, {"early-reject", wecom.ErrAckRejected, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wire := &commandWire{progress: make(chan string, 2), progressErr: tc.progressErr, finalErr: tc.finalErr}
			ctx := context.Background()
			p := beginCommandProgress(ctx, wire, &wecom.IncomingMessage{}, parsedCmd{name: "/sync"}, true)
			defer p.close()
			select {
			case s := <-wire.progress:
				if !strings.Contains(s, "/stop") {
					t.Fatal(s)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("no progress")
			}
			if !p.finish(ctx, "同步完成") {
				t.Fatal("not streamed")
			}
			wire.mu.Lock()
			defer wire.mu.Unlock()
			if len(wire.proactive) != tc.want || tc.want > 0 && !strings.Contains(wire.proactive[0], "同步完成") {
				t.Fatal(wire.proactive)
			}
			if tc.progressErr == nil && (len(wire.ids) != 2 || wire.ids[0] != wire.ids[1]) {
				t.Fatal(wire.ids)
			}
		})
	}
}
func TestQuickReplyDefinite(t *testing.T) {
	b, _, _ := newScenarioHarness(t, nil)
	for _, tc := range []struct {
		err  error
		want int
	}{{wecom.ErrAckRejected, 1}, {wecom.ErrReconnected, 1}, {wecom.ErrAckTimeout, 0}, {errors.New("missing ACK"), 0}} {
		wire := &commandWire{finalErr: tc.err}
		b.quickReply(context.Background(), wire, wecom.ReplyContext{}, "已修改")
		if len(wire.proactive) != tc.want {
			t.Fatalf("%v: %v", tc.err, wire.proactive)
		}
	}
	p := beginCommandProgress(context.Background(), &commandWire{}, &wecom.IncomingMessage{}, parsedCmd{name: "/init"}, true)
	defer p.close()
	if p.finish(context.Background(), "ok") {
		t.Fatal("unnecessary progress for fast command")
	}
}
