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

func TestProbeSubscription(t *testing.T) {
	if err := ProbeSubscription(t.Context(), "ws://127.0.0.1:1", "", "sec"); err == nil {
		t.Fatal("expected empty botID to fail")
	}
	if err := ProbeSubscription(t.Context(), "ws://127.0.0.1:1", "bot", " "); err == nil {
		t.Fatal("expected empty botSecret to fail")
	}

	t.Run("success_closes_immediately", func(t *testing.T) {
		up := websocket.Upgrader{}
		closedByClient := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			var sub struct {
				Cmd     string       `json:"cmd"`
				Headers FrameHeaders `json:"headers"`
				Body    struct {
					BotID  string `json:"bot_id"`
					Secret string `json:"secret"`
				} `json:"body"`
			}
			if err := conn.ReadJSON(&sub); err != nil {
				return
			}
			if sub.Cmd != "aibot_subscribe" || sub.Body.BotID != "bot-ok" || sub.Body.Secret != "sec-ok" {
				return
			}
			zero := 0
			if err := conn.WriteJSON(Frame{Headers: sub.Headers, ErrCode: &zero, ErrMsg: "ok"}); err != nil {
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, _, err := conn.ReadMessage(); err != nil {
				closedByClient <- struct{}{}
			}
		}))
		defer srv.Close()

		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		if err := ProbeSubscription(t.Context(), wsURL, "bot-ok", "sec-ok"); err != nil {
			t.Fatalf("ProbeSubscription failed: %v", err)
		}
		select {
		case <-closedByClient:
		case <-time.After(2 * time.Second):
			t.Fatal("ProbeSubscription did not close WebSocket promptly after ACK")
		}
	})

	t.Run("rejected_and_invalid_responses_map_to_connection_hint", func(t *testing.T) {
		badCode := 40001
		zero := 0
		for _, tc := range []struct {
			name        string
			overrideReq string
			code        *int
			wantHint    string
		}{
			{"rejected", "", &badCode, "errcode=40001"},
			{"missing_errcode", "", nil, "响应不完整"},
			{"mismatched_req_id", "wrong-req", &zero, "请求编号不匹配"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				up := websocket.Upgrader{}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					conn, err := up.Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer conn.Close()
					var sub Frame
					if conn.ReadJSON(&sub) != nil {
						return
					}
					headers := sub.Headers
					if tc.overrideReq != "" {
						headers.ReqID = tc.overrideReq
					}
					_ = conn.WriteJSON(Frame{Headers: headers, ErrCode: tc.code, ErrMsg: "synthetic-private-errmsg"})
				}))
				defer srv.Close()

				wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
				err := ProbeSubscription(t.Context(), wsURL, "bot-x", "synthetic-private-secret")
				if err == nil {
					t.Fatal("expected probe error")
				}
				hint := ConnectionHint("reconnecting", err)
				if !strings.Contains(hint, tc.wantHint) {
					t.Fatalf("ConnectionHint=%q, want substring %q (err=%v)", hint, tc.wantHint, err)
				}
				if strings.Contains(err.Error(), "synthetic-private") || strings.Contains(hint, "synthetic-private") {
					t.Fatalf("probe leaked sensitive or untrusted text: err=%v hint=%s", err, hint)
				}
			})
		}
	})

	t.Run("timeout_and_dial_errors_map_to_connection_hint", func(t *testing.T) {
		// 1. Server hangs after upgrade -> context timeout -> ConnectionHint timeout branch.
		up := websocket.Upgrader{}
		hangDone := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			<-hangDone
		}))
		defer func() {
			close(hangDone)
			srv.Close()
		}()

		ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
		defer cancel()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		err := ProbeSubscription(ctx, wsURL, "bot-x", "synthetic-private-secret")
		if err == nil {
			t.Fatal("expected timeout error")
		}
		if hint := ConnectionHint("reconnecting", err); !strings.Contains(hint, "超时") || strings.Contains(err.Error(), "synthetic-private") {
			t.Fatalf("unexpected timeout hint=%q err=%v", hint, err)
		}

		// 2. Closed server -> dial failure -> ConnectionHint dial branch without leaking URL.
		closedSrv := httptest.NewServer(http.NotFoundHandler())
		closedWS := "ws" + strings.TrimPrefix(closedSrv.URL, "http")
		closedSrv.Close()
		dialErr := ProbeSubscription(t.Context(), closedWS, "bot-x", "synthetic-private-secret")
		if dialErr == nil {
			t.Fatal("expected dial error")
		}
		if hint := ConnectionHint("reconnecting", dialErr); !strings.Contains(hint, "无法建立企微长连接") || strings.Contains(dialErr.Error(), closedWS) {
			t.Fatalf("unexpected dial hint=%q err=%v", hint, dialErr)
		}
	})
}
