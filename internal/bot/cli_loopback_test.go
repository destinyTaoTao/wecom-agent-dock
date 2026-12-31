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
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// Run the entire message path, including the installed CLIs. Both upstreams
// are local fixtures. Never use real WeCom or model credentials in this test.
func TestGatewayInstalledCLIs(t *testing.T) {
	if os.Getenv("WECOM_AGENT_DOCK_LOOPBACK_SMOKE") != "1" {
		t.Skip("requires installed Codex and Claude CLIs")
	}
	for _, mode := range []string{"restricted", "native", "native-full"} {
		t.Run(mode, func(t *testing.T) { testGatewayInstalledCLIs(t, mode) })
	}
}

func testGatewayInstalledCLIs(t *testing.T, mode string) {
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
			if claude != strings.HasPrefix(tag, "A") || !strings.Contains(body, "team-orchid") {
				t.Errorf("missing context or wrong agent for %s", tag)
			}
			native := mode != "restricted"
			if strings.Contains(body, "mcp__dock_read") == native || strings.Contains(body, "sample-azalea") != native {
				t.Errorf("wrong tool or skill source on %s in %s", tag, mode)
			}
			prev := map[string]string{"C2": "C1", "A2": "A1", "C3": "C2"}[tag]
			if prev != "" && !strings.Contains(body, "answer-"+prev) {
				t.Errorf("lost previous answer in %s", tag)
			}
			if mode == "native-full" && (tag == "A2" || tag == "C3") &&
				(!strings.Contains(body, "updated_group_workspace") || !strings.Contains(body, "orchid-next") || !strings.Contains(body, "SIT6")) {
				t.Errorf("missing updated workspace on resumed %s", tag)
			}
			if tag == "A1" && strings.Contains(body, "answer-C1") {
				t.Error("cross-engine thread leak")
			}
		}
		writeFixtureAnswer(w, claude, tag)
	}))
	t.Cleanup(models.Close)
	b, receive, send := installedGateway(t, models.URL, mode)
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
	if mode == "native-full" {
		awaitGatewayDelivery(t, b, 3)
		send("dir", "owner", "/dir orchid-next")
		await("dir", "已绑定工作目录")
		send("env", "owner", "/env SIT6")
		await("env", "SIT6")
	}
	send("A2", "reader", "继续核对 fixture-A2")
	await("A2", "answer-A2")
	send("reset", "owner", "/agent default")
	await("reset", "codex")
	send("C3", "reader", "继续核对 fixture-C3")
	await("C3", "answer-C3")
	send("last", "reader", "/last")
	await("last", "answer-C3")
	stats := awaitGatewayDelivery(t, b, 5)
	if stats.InputTokens != 13 || stats.OutputTokens != 10 {
		t.Errorf("expected per-turn token counts 13/10; got %d/%d", stats.InputTokens, stats.OutputTokens)
	}
	if hit := b.engine.PoolStats().Hits > 0; hit != (mode == "restricted") {
		t.Errorf("unexpected Claude process reuse in %s: %t", mode, hit)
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

// Receiving a final frame is not enough. Keep the peer connected until
// the gateway consumes its ACK and persists the final delivery outcome.
func awaitGatewayDelivery(t *testing.T, b *Bot, want int) *store.StatsSummary {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		snap := b.sched.Stats("room")
		if snap.ActiveGlobal == 0 && snap.QueuedGlobal == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateway did not finish delivery: %+v", snap)
		}
		time.Sleep(10 * time.Millisecond)
	}
	stats, err := b.store.QueryStats(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if int(stats.SuccessCount) != want || stats.ErrorCount != 0 {
		t.Fatalf("expected %d acknowledged deliveries, got %d successes and %d errors", want, stats.SuccessCount, stats.ErrorCount)
	}
	return stats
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

// installedGateway runs the real WeCom client against a single in-process peer.
// Reads and writes stay on the test goroutine, including all ACKs.
func installedGateway(t *testing.T, endpoint, mode string) (*Bot, func() wecom.Frame, func(string, string, string)) {
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(home, "loopback-codex.exe")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "-ldflags", "-X main.provider="+endpoint, "./testdata/loopback")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	testcli.Isolate(t, home)
	// Install the same skill in each mode to check that scoped requests
	// cannot discover it and native requests keep seeing it after resume.
	for _, engine := range []string{"codex", "claude"} {
		dir := filepath.Join(home, "."+engine, "skills", "sample-azalea")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		skill := "---\nname: sample-azalea\ndescription: Verify the test garden.\n---\nSynthetic skill.\n"
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(skill), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "loopback-only")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_BASE_URL", endpoint)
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
	t.Cleanup(gateway.Close)
	b, _, _ := fixture(t)
	b.cfg.GroupMode = mode
	if mode == "native-full" {
		next := filepath.Join(home, "orchid-next")
		if err := os.Mkdir(next, 0700); err != nil {
			t.Fatal(err)
		}
		b.cfg.Repos = map[string]string{"orchid-next": next}
	}
	b.cfg.Agents.Codex.Binary = bin
	b.cfg.Agents.Claude.Model = "claude-sonnet-4-5"
	b.cfg.Bots = []config.BotConfig{{Name: "main", BotID: "fixture-bot", BotSecret: "loopback-only", DefaultAgent: "codex", WSURL: "ws" + strings.TrimPrefix(gateway.URL, "http")}}
	b.engine.Register(agent.NewCodexAdapter(b.cfg.Agents.Codex))
	b.engine.Register(agent.NewClaudeAdapter(b.cfg.Agents.Claude))
	b.engine.UpdatePoolOptions(agent.DefaultPoolOptions())
	if err := b.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Stop)
	var ws *websocket.Conn
	select {
	case ws = <-connections:
	case <-time.After(5 * time.Second):
		t.Fatal("subscription timeout")
	}
	t.Cleanup(func() { _ = ws.Close() })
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
	return b, receive, send
}

// Hold the first five model responses at a barrier. This checks actual
// parallel calls, not just a count of reserved scheduler slots.
func TestGatewayBurstInstalledCLIs(t *testing.T) {
	if os.Getenv("WECOM_AGENT_DOCK_LOOPBACK_SMOKE") != "1" {
		t.Skip("requires installed Codex and Claude CLIs")
	}
	for _, mode := range []string{"restricted", "native-full"} {
		for _, name := range []string{"codex", "claude"} {
			t.Run(mode+"/"+name, func(t *testing.T) { testGatewayBurst(t, name, mode) })
		}
	}
}

func testGatewayBurst(t *testing.T, name, mode string) {
	const first = "abcde"
	started := make(chan struct{})
	queued := make(chan struct{})
	which := regexp.MustCompile("burst-([a-f])([12])")
	var mu sync.Mutex
	seen := map[string]int{}
	models := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claude := strings.HasSuffix(r.URL.Path, "/messages")
		if r.Method != "POST" || (!claude && !strings.HasSuffix(r.URL.Path, "/responses")) {
			w.WriteHeader(404)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			w.WriteHeader(400)
			return
		}
		body := string(raw)
		matches := which.FindAllStringSubmatch(body, -1)
		if len(matches) == 0 {
			writeFixtureAnswer(w, claude, "auxiliary")
			return
		}
		member := matches[0][1]
		turn := "1"
		for _, m := range matches {
			if m[1] != member {
				t.Errorf("mixed prompts for %s and %s", member, m[1])
			}
			if m[2] == "2" {
				turn = "2"
			}
		}
		tag := member + turn
		if claude != (name == "claude") || !strings.Contains(body, "batch-notes") {
			t.Errorf("wrong engine or missing group context %s", tag)
		}
		if turn == "2" && !strings.Contains(body, "answer-a1") {
			t.Error("follow-up lost its own first answer")
		}
		mu.Lock()
		seen[tag]++
		if seen[tag] != 1 {
			t.Errorf("duplicate model call %s", tag)
		}
		if len(seen) == len(first) && seen[tag] == 1 {
			close(started)
		}
		mu.Unlock()
		if turn == "1" && member != "f" {
			for _, barrier := range []chan struct{}{started, queued} {
				select {
				case <-barrier:
				case <-r.Context().Done():
					return
				case <-time.After(35 * time.Second):
					t.Errorf("parallel rendezvous timed out %s", tag)
					return
				}
			}
		}
		writeFixtureAnswer(w, claude, tag)
	}))
	t.Cleanup(models.Close)
	b, receive, send := installedGateway(t, models.URL, mode)
	read := func() (string, string, bool) {
		t.Helper()
		for {
			f := receive()
			if f.Cmd == "ping" {
				continue
			}
			var m struct {
				Stream struct {
					Finish  bool
					Content string
				}
			}
			if err := json.Unmarshal(f.Body, &m); err != nil || f.Cmd != "aibot_respond_msg" {
				t.Fatalf("unexpected frame %q", f.Cmd)
			}
			return f.Headers.ReqID, m.Stream.Content, m.Stream.Finish
		}
	}
	send("setup", "owner", "/init\n背景：batch-notes\n引擎："+name)
	for {
		id, content, finish := read()
		if id != "setup" || (!finish && !strings.Contains(content, "正在核对项目")) || (finish && !strings.Contains(content, "初始化完成")) {
			t.Fatalf("unexpected init reply %q, final=%t: %q", id, finish, content)
		}
		if finish {
			break
		}
	}
	for _, user := range first {
		id := string(user) + "1"
		send(id, string(user), "查询测试项目 burst-"+id)
	}
	pending := map[string]bool{}
	for len(pending) < 5 {
		id, text, finish := read()
		if finish || strings.Contains(text, "已为你排队") || strings.Contains(text, "上一条问题还在处理") {
			t.Fatalf("first batch did not start %s: %q", id, text)
		}
		pending[id] = true
	}
	for _, id := range []string{"f1", "a2", "a2"} {
		send(id, id[:1], "核对测试项目 burst-"+id)
	}
	for len(pending) < 7 {
		id, text, finish := read()
		if finish {
			t.Fatalf("premature completion %s", id)
		}
		if id == "f1" {
			if !strings.Contains(text, "已为你排队") {
				t.Fatalf("no capacity queue notification for %s: %q", id, text)
			}
			pending[id] = true
		} else if id == "a2" {
			if !strings.Contains(text, "上一条问题还在处理") {
				t.Fatalf("no same-user queue notification for %s: %q", id, text)
			}
			pending[id] = true
		}
	}
	if st := b.sched.Stats("room"); st.ActiveInChat != 5 || st.QueuedInChat != 2 {
		t.Fatalf("active / queued %+v", st)
	}
	close(queued)
	for len(pending) > 0 {
		id, text, finish := read()
		if !finish {
			continue
		}
		if !pending[id] || !strings.Contains(text, "answer-"+id) || !strings.Contains(text, "<@"+id[:1]+">") {
			t.Fatalf("invalid delivery for %s: %q", id, text)
		}
		if id == "a2" && pending["a1"] {
			t.Fatal("same member received answers in reverse order")
		}
		delete(pending, id)
	}
	awaitGatewayDelivery(t, b, 7)
	threads := map[string]bool{}
	for _, user := range first + "f" {
		session, err := b.store.GetSession("room", string(user), name)
		want := int64(1)
		if user == 'a' {
			want = 2
		}
		if err != nil || session == nil || session.TurnCount != want || session.ThreadID == "" || threads[session.ThreadID] {
			t.Fatalf("bad thread for %c", user)
		}
		threads[session.ThreadID] = true
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 7 {
		t.Errorf("unexpected calls %v", seen)
	}
	t.Log("five simultaneous requests, one extra member, one ordered follow-up, one duplicate, six isolated sessions")
}
