package wecom

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestStatusTimeoutPreservesConnection(t *testing.T) {
	var connections, submitted, dropped atomic.Int32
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
			if f.Headers.ReqID == "only-lost-ack" {
				dropped.Add(1)
				continue
			}
			if f.Cmd == "aibot_send_msg" {
				submitted.Add(1)
			}
			zero := 0
			if conn.WriteJSON(Frame{Headers: f.Headers, ErrCode: &zero}) != nil {
				return
			}
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	c := NewClient(ClientOptions{BotID: "fake", BotSecret: "fixture", WSURL: "ws" + strings.TrimPrefix(srv.URL, "http")})
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Stop()
	if e := c.WaitConnected(ctx, 3*time.Second); e != nil {
		t.Fatal(e)
	}
	sr := NewStreamResponder(ctx, c, ReplyContext{ReqID: "only-lost-ack", ChatID: "a", ChatType: "group"}, time.Second, true)
	sr.Start("working")
	if e := c.ReplyText(ctx, ReplyContext{ReqID: "other-room", ChatID: "b"}, "ok"); e != nil {
		t.Fatal(e)
	}
	_, err := sr.Finish(ctx, "complete")
	t.Logf("dropped=%d proactive=%d connections=%d finishErr=%v", dropped.Load(), submitted.Load(), connections.Load(), err)
	if err != nil || submitted.Load() != 1 || dropped.Load() != 2 || connections.Load() != 1 {
		t.Error("status seal reset shared socket")
	}
}
