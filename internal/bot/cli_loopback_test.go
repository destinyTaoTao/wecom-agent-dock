package bot

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// Run the entire message path, including the installed CLIs. Both upstreams
// are local fixtures. Never use real WeCom or model credentials in this test.
func TestGatewayInstalledCLIs(t *testing.T) {
	if os.Getenv("WECOM_AGENT_DOCK_LOOPBACK_SMOKE") != "1" {
		t.Skip("requires installed Codex and Claude CLIs")
	}
	var mu sync.Mutex
	var requests []string
	models := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claude := strings.HasSuffix(r.URL.Path, "/messages")
		if r.Method != "POST" || !claude && !strings.HasSuffix(r.URL.Path, "/responses") {
			w.WriteHeader(404)
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			w.WriteHeader(400)
			return
		}
		body := string(data)
		tag := "auxiliary"
		for _, magic := range []string{"C3", "C2", "C1", "A2", "A1"} {
			if strings.Contains(body, "fixture-"+magic) {
				tag = magic
				break
			}
		}
		if tag != "auxiliary" {
			mu.Lock()
			requests = append(requests, tag)
			mu.Unlock()
			if claude != strings.HasPrefix(tag, "A") || !strings.Contains(body, "team-orchid") || !strings.Contains(body, "mcp__dock_read") {
				t.Errorf("missing context, wrong agent or no tools for %s", tag)
			}
			prev := map[string]string{"C2": "C1", "A2": "A1", "C3": "C2"}[tag]
			if prev != "" && !strings.Contains(body, "answer-"+prev) {
				t.Errorf("lost previous answer in %s", tag)
			}
			if tag == "A1" && strings.Contains(body, "answer-C1") {
				t.Error("cross-engine thread leak")
			}
		}
		writeFixtureAnswer(w, claude, tag)
	}))
	defer models.Close()
	home := t.TempDir()
	bin := filepath.Join(home, "loopback-codex.exe")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "-ldflags", "-X main.provider="+models.URL, "./testdata/loopback")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	for _, k := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA"} {
		t.Setenv(k, home)
	}
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "loopback-only")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_BASE_URL", models.URL)
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "localhost,127.0.0.1")

	connections := make(chan *websocket.Conn, 1)
	var up websocket.Upgrader
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ws, err := up.Upgrade(w, r, nil); err == nil {
			select {
			case connections <- ws:
			default:
				ws.Close()
			}
		}
	}))
	defer gateway.Close()
	b, _, _ := fixture(t)
	b.cfg.Agents.Codex.Binary = bin
	b.cfg.Agents.Claude.Model = "claude-sonnet-4-5"
	b.cfg.Bots = []config.BotConfig{{Name: "main", BotID: "fixture-bot", BotSecret: "loopback-only", DefaultAgent: "codex", WSURL: "ws" + strings.TrimPrefix(gateway.URL, "http")}}
	b.engine.Register(agent.NewCodexAdapter(b.cfg.Agents.Codex))
	b.engine.Register(agent.NewClaudeAdapter(b.cfg.Agents.Claude))
	b.engine.UpdatePoolOptions(agent.DefaultPoolOptions())
	if err := b.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer b.Stop()
	var ws *websocket.Conn
	select {
	case ws = <-connections:
	case <-time.After(5 * time.Second):
		t.Fatal("subscription timeout")
	}
	defer ws.Close()
	receive := func() wecom.Frame {
		t.Helper()
		ws.SetReadDeadline(time.Now().Add(45 * time.Second))
		var f wecom.Frame
		if err := ws.ReadJSON(&f); err != nil {
			t.Fatal(err)
		}
		zero := 0
		if err := ws.WriteJSON(wecom.Frame{Headers: f.Headers, ErrCode: &zero}); err != nil {
			t.Fatal(err)
		}
		return f
	}
	if f := receive(); f.Cmd != "aibot_subscribe" {
		t.Fatalf("unexpected subscribe %q", f.Cmd)
	}
	send := func(id, user, text string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"msgid": id, "aibotid": "fixture-bot", "chatid": "room", "chattype": "group", "create_time": time.Now().Unix(), "from": map[string]string{"userid": user}, "msgtype": "text", "text": map[string]string{"content": "@fixture-bot " + text}})
		if err := ws.WriteJSON(wecom.Frame{Cmd: "aibot_msg_callback", Headers: wecom.FrameHeaders{ReqID: id}, Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	await := func(id, marker string) {
		t.Helper()
		for {
			f := receive()
			if f.Cmd == "ping" {
				continue
			}
			var msg struct {
				Stream struct {
					Finish  bool
					Content string
				}
			}
			if err := json.Unmarshal(f.Body, &msg); err != nil {
				t.Fatal(err)
			}
			if !msg.Stream.Finish {
				continue
			}
			if f.Headers.ReqID != id || !strings.Contains(msg.Stream.Content, marker) || strings.HasPrefix(marker, "answer-") && !strings.Contains(msg.Stream.Content, "<@reader>") {
				t.Fatalf("unexpected reply to %s, wanted %s: %q", f.Headers.ReqID, id, msg.Stream.Content)
			}
			return
		}
	}
	send("init", "owner", "/init\n背景：team-orchid")
	await("init", "初始化完成")
	send("C1", "reader", "排查 fixture-C1 的问题")
	send("C1", "reader", "排查 fixture-C1 的问题")
	send("C2", "reader", "继续核对 fixture-C2")
	await("C1", "answer-C1")
	await("C2", "answer-C2")
	send("switch", "owner", "/agent claude")
	await("switch", "claude")
	send("A1", "reader", "排查 fixture-A1")
	await("A1", "answer-A1")
	send("A2", "reader", "继续核对 fixture-A2")
	await("A2", "answer-A2")
	send("reset", "owner", "/agent default")
	await("reset", "codex")
	send("C3", "reader", "继续核对 fixture-C3")
	await("C3", "answer-C3")
	send("last", "reader", "/last")
	await("last", "answer-C3")
	deadline := time.Now().Add(3 * time.Second)
	for {
		stats, err := b.store.QueryStats(time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if stats.SuccessCount == 5 && stats.ErrorCount == 0 {
			if stats.InputTokens != 13 || stats.OutputTokens != 10 {
				t.Errorf("expected per-turn token counts 13/10; got %d/%d", stats.InputTokens, stats.OutputTokens)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("unexpected audit counts: %d success, %d errors", stats.SuccessCount, stats.ErrorCount)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if b.engine.PoolStats().Hits < 1 {
		t.Error("no warm Claude turn")
	}
	for k, n := range map[string]int64{"codex": 3, "claude": 2} {
		s, err := b.store.GetSession("room", "reader", k)
		if err != nil || s == nil || s.ThreadID == "" || s.TurnCount != n {
			t.Errorf("unexpected %s session", k)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(requests, ",") != "C1,C2,A1,A2,C3" {
		t.Errorf("unexpected invocations: %v", requests)
	}
}

func writeFixtureAnswer(w http.ResponseWriter, claude bool, tag string) {
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(kind string, obj map[string]any) {
		obj["type"] = kind
		data, _ := json.Marshal(obj)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
	}
	if claude {
		send("message_start", map[string]any{"message": map[string]any{"id": "msg_" + tag, "type": "message", "role": "assistant", "model": "claude-sonnet-4-5", "content": []string{}, "usage": map[string]int{"input_tokens": 2, "output_tokens": 1}}})
		send("content_block_start", map[string]any{"index": 0, "content_block": map[string]string{"type": "text", "text": ""}})
		send("content_block_delta", map[string]any{"index": 0, "delta": map[string]string{"type": "text_delta", "text": "answer-" + tag}})
		send("content_block_stop", map[string]any{"index": 0})
		send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 2}})
		send("message_stop", map[string]any{})
		return
	}
	item := map[string]any{"type": "message", "id": "msg_" + tag, "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "answer-" + tag, "annotations": []string{}}}}
	send("response.created", map[string]any{"response": map[string]any{"id": "resp_" + tag, "object": "response", "status": "in_progress", "output": []string{}}})
	send("response.output_item.done", map[string]any{"output_index": 0, "item": item})
	send("response.completed", map[string]any{"response": map[string]any{"id": "resp_" + tag, "object": "response", "status": "completed", "output": []any{item}, "usage": map[string]int{"input_tokens": 3, "output_tokens": 2, "total_tokens": 5}}})
}
