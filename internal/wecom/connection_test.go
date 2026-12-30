package wecom

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestSubscriptionDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"dial", connectionError("dial", errors.New("synthetic-private-url")), "DNS"},
		{"timeout", connectionError("subscribe read", context.DeadlineExceeded), "超时"},
		{"interrupted", connectionError("subscribe write", errors.New("synthetic-private-frame")), "未完成企微订阅"},
		{"conflict", errDisplaced, "其他设备"},
		{"disconnected", connectionError("read", errors.New("synthetic-private-close")), "已中断"},
		{"unknown", errors.New("synthetic-private-error"), "重连"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hint := ConnectionHint("reconnecting", tc.err)
			if !strings.Contains(hint, tc.want) || strings.Contains(hint, "synthetic-private") || strings.Contains(hint, "Secret") {
				t.Fatalf("unsafe or misleading hint: %s", hint)
			}
		})
	}
}

func TestRejectedSubscriptionNeverReportsOnline(t *testing.T) {
	code := 12345
	for _, tc := range []struct {
		name string
		code *int
		want string
	}{{"rejected", &code, "errcode=12345"}, {"missing", nil, "响应不完整"}} {
		t.Run(tc.name, func(t *testing.T) {
			up := websocket.Upgrader{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := up.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				var sub Frame
				if conn.ReadJSON(&sub) != nil || sub.Cmd != "aibot_subscribe" {
					return
				}
				_ = conn.WriteJSON(Frame{Headers: sub.Headers, ErrCode: tc.code, ErrMsg: "synthetic-private-message"})
			}))
			defer srv.Close()
			status := make(chan string, 2)
			c := NewClient(ClientOptions{Name: "test", BotID: "test-bot", BotSecret: "synthetic-private-secret",
				WSURL: "ws" + strings.TrimPrefix(srv.URL, "http"),
				OnStatus: func(_, state string, err error) {
					if state == "stopped" {
						return
					}
					if err != nil && strings.Contains(err.Error(), "synthetic-private") {
						t.Error("untrusted error text retained")
					}
					status <- state + " " + ConnectionHint(state, err)
				},
			})
			if err := c.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer c.Stop()
			select {
			case got := <-status:
				if c.Connected() || !strings.HasPrefix(got, "reconnecting ") || !strings.Contains(got, tc.want) || strings.Contains(got, "synthetic-private") {
					t.Fatalf("unexpected status: %s", got)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("no rejection received")
			}
		})
	}
}
