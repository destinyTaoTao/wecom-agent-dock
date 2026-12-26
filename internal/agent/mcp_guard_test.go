package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadQuery(t *testing.T) {
	for _, sql := range []string{
		"SELECT 1 AS ok;", "SELECT count(*),max(created_at) FROM t WHERE id IN (1, 2) AND x='update;abc' GROUP BY id LIMIT 5",
		"WITH t AS (SELECT * FROM orders WHERE created > DATE_SUB(NOW(), INTERVAL 1 DAY)) SELECT * FROM t",
		"SHOW CREATE TABLE orders", "SHOW CREATE VIEW v_orders", "DESCRIBE orders", "EXPLAIN SELECT id FROM orders", "SELECT 'it''s ok'",
		"SELECT CASE (status) WHEN 1 THEN 'on' ELSE 'off' END FROM orders WHERE name LIKE '%\\_test%'",
		"SELECT SUBSTRING(order_no FROM 1 FOR 4), LPAD(id, 8, '0'), JSON_VALUE(ext, '$.code'), JSON_PRETTY(ext) FROM orders",
		"SELECT a.id, EXTRACT(YEAR FROM a.created_at), ISNULL(b.code), FIRST_VALUE(a.id) OVER (ORDER BY a.id) FROM orders a FORCE INDEX (idx_created) JOIN order_items b USING (order_id) WHERE REGEXP_LIKE(a.order_no, '^ORD')"} {
		if !readQuery(sql) {
			t.Errorf("unexpected deny %s", sql)
		}
	}
	for _, sql := range []string{"", "select 1; delete from t", "delete from t", "update t set v=2", "SELECT x INTO OUTFILE 'x' FROM t", "SELECT x INTO DUMPFILE 'a' FROM t", "SELECT /*!50000 SLEEP(1) */ 1", "select 'unclosed", "select @x:=1", "WITH t AS (SELECT 1) DELETE FROM orders", "SELECT foo(1)", "SELECT db.count(1)", "SELECT load_file('x')", "SELECT get_lock('x', 3)", "SELECT * FROM t FOR UPDATE", "select 1 -- x", "SELECT 1; ;", "EXPLAIN ANALYZE DELETE FROM t", "select 1#x", "select 1 /* comment */", "SELECT 1 UNION SELECT SLEEP(2)"} {
		if readQuery(sql) {
			t.Errorf("unexpected allow %s", sql)
		}
	}
}

func TestGuardMCPForwardsOnlyApprovedCalls(t *testing.T) {
	var requests atomic.Int32
	t.Setenv("TEST_MCP_TOKEN", "fixture")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("missing upstream auth")
		}
		w.Header().Set("Mcp-Session-Id", "test-session")
		_, _ = w.Write([]byte("{}"))
	}))
	defer server.Close()
	original := map[string]config.ReadOnlyServer{"test": {URL: server.URL, Tools: []string{"redis-get", "activity-execute-sql", "activity-get-query-plan", "blocked"}, DisabledTools: []string{"blocked"}, BearerEnv: "TEST_MCP_TOKEN"}}
	req := TurnRequest{ReadOnlyMCP: original, PromptInput: PromptInput{IsGroup: true}}
	stop, err := req.guardMCP()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	svc := req.ReadOnlyMCP["test"]
	if svc.URL == server.URL || svc.BearerEnv != "" || original["test"].URL != server.URL {
		t.Fatal("scoping failed")
	}
	for _, c := range []struct {
		name, args string
		allowed    bool
	}{
		{"redis-get", `{"key":"a"}`, true},
		{"redis-del", `{}`, false},
		{"blocked", `{}`, false},
		{"activity-execute-sql", `{"sql":"SELECT 1"}`, true},
		{"activity-get-query-plan", `{"sql_statement":"select 1"}`, true},
		{"activity-execute-sql", `{"sql":"drop table a"}`, false},
		{"activity-execute-sql", `{"sql":"select 1","SQL":"delete from t"}`, false},
		{"activity-execute-sql", `{"sql":"select 1","sql":"delete from t"}`, false},
		{"activity-get-query-plan", `{"sql_statement":"delete from t"}`, false},
	} {
		raw := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, c.name, c.args)
		res, err := http.Post(svc.URL, "application/json", strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		respBody, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if (res.StatusCode == 200) != c.allowed || c.allowed && res.Header.Get("Mcp-Session-Id") != "test-session" {
			t.Error(c.name, res.StatusCode)
		}
		if !c.allowed {
			var errResp struct {
				JSONRPC string `json:"jsonrpc"`
				Error   struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(respBody, &errResp) != nil || errResp.JSONRPC != "2.0" || errResp.Error.Message == "" {
				t.Errorf("expected actionable JSON-RPC error payload for denied %s, got %s", c.name, string(respBody))
			}
		}
	}
	if requests.Load() != 3 {
		t.Error("unexpected upstream count", requests.Load())
	}
	if _, ok := checkedMCP([]byte(`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`), svc); !ok {
		t.Error("expected notifications/roots/list_changed to be allowed")
	}
	for _, raw := range []string{`[{"method":"tools/call"}]`, `{"jsonrpc":"2.0","method":"tools/list","METHOD":"tools/call"}`, `{"jsonrpc":"2.0","method":"tools/list"}{}`, `{"jsonrpc":"2.0","method":"resources/read"}`} {
		if _, ok := checkedMCP([]byte(raw), svc); ok {
			t.Error("unexpected allow", raw)
		}
	}
}

func TestGuardMCPFiltersToolsListJSONAndSSEAndRejectsOrigin(t *testing.T) {
	toolsPayload := `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"redis-get","description":"read"},{"name":"redis-del","description":"write"},{"name":"activity-execute-sql","description":"sql"},{"name":"blocked","description":"denied"}]}}`
	for _, mode := range []string{"json", "sse"} {
		t.Run(mode, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "sse" {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("event: message\ndata: " + toolsPayload + "\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(toolsPayload))
			}))
			defer upstream.Close()

			req := TurnRequest{
				ReadOnlyMCP: map[string]config.ReadOnlyServer{
					"sit6": {URL: upstream.URL, Tools: []string{"redis-get", "activity-execute-sql", "blocked"}, DisabledTools: []string{"blocked"}},
				},
				PromptInput: PromptInput{IsGroup: true},
			}
			stop, err := req.guardMCP()
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			svc := req.ReadOnlyMCP["sit6"]

			// Origin header must be rejected (DNS rebinding / browser CSRF defense).
			badReq, _ := http.NewRequest(http.MethodPost, svc.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			badReq.Header.Set("Origin", "https://evil.example")
			badRes, err := http.DefaultClient.Do(badReq)
			if err != nil {
				t.Fatal(err)
			}
			badRes.Body.Close()
			if badRes.StatusCode != http.StatusNotFound {
				t.Fatalf("expected 404 for Origin header, got %d", badRes.StatusCode)
			}

			// Valid tools/list must strip redis-del and blocked while keeping redis-get & activity-execute-sql.
			res, err := http.Post(svc.URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Fatalf("expected 200, got %d", res.StatusCode)
			}
			text := string(body)
			if !strings.Contains(text, `"redis-get"`) || !strings.Contains(text, `"activity-execute-sql"`) {
				t.Fatalf("allowed tools missing from filtered tools/list: %s", text)
			}
			if strings.Contains(text, `"redis-del"`) || strings.Contains(text, `"blocked"`) {
				t.Fatalf("disallowed tools leaked in tools/list: %s", text)
			}
		})
	}
}

func TestGuardMCPToolsListSSEStreamingAndMultiline(t *testing.T) {
	svc := config.ReadOnlyServer{
		Tools:         []string{"ok", "blocked"},
		DisabledTools: []string{"blocked"},
	}

	// 1. Unit coverage: single-line, multi-line data:, LF, CRLF, multi-event, heartbeat,
	//    pagination nextCursor, numeric ID preservation, malformed & oversized rejection.
	t.Run("formats_and_filters", func(t *testing.T) {
		const payload = `{"jsonrpc":"2.0","id":42,"result":{"tools":[{"name":"ok","description":"keep"},{"name":"unlisted"},{"name":"blocked"}],"nextCursor":"cursor-page-2"}}`
		cases := []struct {
			name string
			ct   string
			raw  string
		}{
			{
				name: "plain_json",
				ct:   "application/json; charset=utf-8",
				raw:  payload,
			},
			{
				name: "single_line_lf_sse",
				ct:   "text/event-stream",
				raw:  "event: message\nid: 7\ndata: " + payload + "\n\n",
			},
			{
				name: "multiline_lf_sse",
				ct:   "text/event-stream; charset=utf-8",
				raw:  "event: message\ndata: " + strings.Replace(payload, "[", "[\ndata: ", 1) + "\n\n",
			},
			{
				name: "multiline_crlf_sse_with_heartbeat_and_notification",
				ct:   "TEXT/EVENT-STREAM",
				raw: ": keepalive\r\n\r\n" +
					"event: message\r\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":1}}\r\n\r\n" +
					"event: message\r\nid: 8\r\ndata: " + strings.Replace(payload, `"tools":[`, "\"tools\":[\r\ndata: ", 1) + "\r\n\r\n",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				out := string(filterToolsListResponse([]byte(tc.raw), tc.ct, svc))
				if out == "" {
					t.Fatalf("expected filtered output, got empty")
				}
				if strings.Contains(out, `"blocked"`) || strings.Contains(out, `"unlisted"`) {
					t.Fatalf("disallowed tool leaked in %s: %s", tc.name, out)
				}
				for _, want := range []string{`"ok"`, `"id":42`, `"nextCursor":"cursor-page-2"`} {
					if !strings.Contains(out, want) {
						t.Fatalf("expected %s preserved in %s: %s", want, tc.name, out)
					}
				}
			})
		}

		// Malformed or truncated tools/list payloads must be rejected rather than passed through.
		for _, bad := range []struct{ ct, raw string }{
			{"application/json", `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"blocked"`},
			{"text/event-stream", "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"tools\":[{\"name\":\"blocked\"}]}}\n"}, // unterminated
			{"text/event-stream", "data: not-json-at-all\n\n"},
			{"application/json", `{"jsonrpc":"2.0","id":1,"result":{"unexpected":"blocked"}}`},
		} {
			if got := filterToolsListResponse([]byte(bad.raw), bad.ct, svc); got != nil {
				t.Fatalf("expected malformed payload (%s) to be rejected, got %q", bad.ct, string(got))
			}
		}

		// Oversized SSE event rejected cleanly without leaking data.
		var sink bytes.Buffer
		oversized := "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"tools\":[{\"name\":\"ok\",\"desc\":\"" + strings.Repeat("x", 256) + "\"}]}}\n\n"
		if err := streamFilteredToolsListSSE(&sink, func() {}, func() {}, strings.NewReader(oversized), svc, 128); err == nil {
			t.Fatalf("expected oversized SSE event error, got output %q", sink.String())
		}
		if sink.Len() != 0 {
			t.Fatalf("oversized SSE event wrote partial bytes: %q", sink.String())
		}
	})

	// 2. Live open-upstream SSE test: complete filtered event must arrive while upstream stays open.
	t.Run("streaming_open_upstream_and_cancel", func(t *testing.T) {
		const msg = `{"jsonrpc":"2.0","id":9,"result":{"tools":[{"name":"ok"},{"name":"blocked"},{"name":"write-op"}],"nextCursor":"c2"}}`
		flushed := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseUpstream := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseUpstream()

		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ": heartbeat\n\n")
			_, _ = io.WriteString(w, "event: message\nid: 101\ndata: "+strings.Replace(msg, "[", "[\ndata: ", 1)+"\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			close(flushed)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer up.Close()

		localSvc := svc
		localSvc.URL = up.URL
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveMCP(w, r, localSvc)
		}))
		defer proxy.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		type parsedEvent struct {
			raw string
			err error
		}
		gotCh := make(chan parsedEvent, 1)
		go func() {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL, strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"tools/list"}`))
			if err != nil {
				gotCh <- parsedEvent{err: err}
				return
			}
			req.Header.Set("Content-Type", "application/json")
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				gotCh <- parsedEvent{err: err}
				return
			}
			defer res.Body.Close()
			scan := bufio.NewScanner(res.Body)
			var dataLines []string
			for scan.Scan() {
				line := scan.Text()
				if line == "" {
					if len(dataLines) > 0 {
						gotCh <- parsedEvent{raw: strings.Join(dataLines, "\n")}
						return
					}
					continue
				}
				if strings.HasPrefix(line, "data:") {
					dataLines = append(dataLines, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
				}
			}
			gotCh <- parsedEvent{err: fmt.Errorf("stream ended without data event (scan=%v)", scan.Err())}
		}()

		select {
		case <-flushed:
		case <-time.After(2 * time.Second):
			t.Fatal("upstream never flushed")
		}

		// Upstream is still open (release not closed yet): downstream must already receive filtered event!
		select {
		case ev := <-gotCh:
			if ev.err != nil {
				t.Fatalf("failed reading streamed SSE event: %v", ev.err)
			}
			var decoded struct {
				JSONRPC string `json:"jsonrpc"`
				ID      int    `json:"id"`
				Result  struct {
					NextCursor string `json:"nextCursor"`
					Tools      []struct {
						Name string `json:"name"`
					} `json:"tools"`
				} `json:"result"`
			}
			if err := json.Unmarshal([]byte(ev.raw), &decoded); err != nil {
				t.Fatalf("invalid filtered JSON event %q: %v", ev.raw, err)
			}
			if decoded.ID != 9 || decoded.Result.NextCursor != "c2" || len(decoded.Result.Tools) != 1 || decoded.Result.Tools[0].Name != "ok" {
				t.Fatalf("unexpected filtered tools/list result: %+v (raw=%s)", decoded, ev.raw)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("complete SSE event was withheld while upstream remained open")
		}
		cancel()
		releaseUpstream()
	})

	// 3. Oversized application/json tools/list (>8 MiB) must return HTTP 502, never truncated 200.
	t.Run("oversized_json_returns_502", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"blocked","description":"`)
			chunk := strings.Repeat("a", 64<<10)
			for i := 0; i < 130; i++ { // > 8 MiB
				_, _ = io.WriteString(w, chunk)
			}
			_, _ = io.WriteString(w, `"}]}}`)
		}))
		defer up.Close()
		localSvc := svc
		localSvc.URL = up.URL
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveMCP(w, r, localSvc)
		}))
		defer proxy.Close()

		res, err := http.Post(proxy.URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusBadGateway {
			t.Fatalf("expected 502 for oversized tools/list JSON, got %d", res.StatusCode)
		}
		if strings.Contains(string(body), "blocked") {
			t.Fatal("oversized 502 response leaked blocked tool schema")
		}
	})
}

func TestGuardMCPToolsListSSEPrimingEvents(t *testing.T) {
	svc := config.ReadOnlyServer{
		Tools:         []string{"ok", "blocked"},
		DisabledTools: []string{"blocked"},
	}
	const listJSON = `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"ok"},{"name":"blocked"}],"nextCursor":"p2"}}`

	// 1. LF and CRLF priming events (id + retry + empty data:) followed by heartbeat & multiline tools/list.
	for _, tc := range []struct {
		name string
		eol  string
	}{
		{"lf", "\n"},
		{"crlf", "\r\n"},
	} {
		t.Run("priming_"+tc.name, func(t *testing.T) {
			stream := "id: ev-1" + tc.eol +
				"retry: 1500" + tc.eol +
				"data:" + tc.eol + tc.eol +
				": keepalive" + tc.eol + tc.eol +
				"event: message" + tc.eol +
				"id: ev-2" + tc.eol +
				"data: " + strings.Replace(listJSON, "[", "["+tc.eol+"data: ", 1) + tc.eol + tc.eol

			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, stream)
			}))
			defer up.Close()

			localSvc := svc
			localSvc.URL = up.URL
			req := httptest.NewRequest(http.MethodPost, "http://localhost/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
			req.Header.Set("Accept", "application/json, text/event-stream")
			rec := httptest.NewRecorder()
			serveMCP(rec, req, localSvc)

			if rec.Code != http.StatusOK {
				t.Fatalf("expected HTTP 200 for primed SSE (%s), got %d: %s", tc.name, rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			for _, want := range []string{"id: ev-1", "retry: 1500", "data:", ": keepalive", "id: ev-2", `"ok"`, `"nextCursor":"p2"`} {
				if !strings.Contains(body, want) {
					t.Fatalf("primed SSE (%s) missing %q in:\n%s", tc.name, want, body)
				}
			}
			if strings.Contains(body, "blocked") {
				t.Fatalf("primed SSE (%s) leaked blocked tool:\n%s", tc.name, body)
			}
		})
	}

	// 2. Open upstream: priming event AND filtered tools/list both arrive before upstream closes.
	t.Run("priming_open_upstream_streaming", func(t *testing.T) {
		flushed := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		closeRelease := func() { once.Do(func() { close(release) }) }
		defer closeRelease()

		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "id: ev-prime\ndata:\n\n")
			_, _ = io.WriteString(w, "id: ev-list\ndata: "+strings.Replace(listJSON, "[", "[\ndata: ", 1)+"\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			close(flushed)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer up.Close()

		localSvc := svc
		localSvc.URL = up.URL
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveMCP(w, r, localSvc)
		}))
		defer proxy.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type evResult struct {
			seenPrimeID bool
			listData    string
			err         error
		}
		doneCh := make(chan evResult, 1)
		go func() {
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				doneCh <- evResult{err: err}
				return
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				doneCh <- evResult{err: fmt.Errorf("unexpected status %d", res.StatusCode)}
				return
			}
			scan := bufio.NewScanner(res.Body)
			var curID string
			var dataLines []string
			var resOut evResult
			for scan.Scan() {
				line := scan.Text()
				if line == "" {
					joined := strings.Join(dataLines, "\n")
					if curID == "ev-prime" && strings.TrimSpace(joined) == "" {
						resOut.seenPrimeID = true
					} else if strings.TrimSpace(joined) != "" {
						resOut.listData = joined
						doneCh <- resOut
						return
					}
					curID = ""
					dataLines = nil
					continue
				}
				if strings.HasPrefix(line, "id:") {
					curID = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
				} else if strings.HasPrefix(line, "data:") {
					dataLines = append(dataLines, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
				}
			}
			doneCh <- evResult{err: fmt.Errorf("ended before list event (prime=%v scan=%v)", resOut.seenPrimeID, scan.Err())}
		}()

		select {
		case <-flushed:
		case <-time.After(2 * time.Second):
			t.Fatal("upstream never flushed")
		}
		select {
		case r := <-doneCh:
			if r.err != nil {
				t.Fatalf("streaming primed SSE failed: %v", r.err)
			}
			if !r.seenPrimeID {
				t.Fatal("client did not receive priming event id: ev-prime")
			}
			if !strings.Contains(r.listData, `"ok"`) || strings.Contains(r.listData, `"blocked"`) {
				t.Fatalf("unexpected filtered tools/list after priming: %s", r.listData)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("primed SSE withheld while upstream remained open")
		}
		cancel()
		closeRelease()
	})

	// 3. Corrupted non-empty payload AFTER priming event must emit JSON-RPC error without leaking blocked tool.
	t.Run("corrupted_after_priming_rejected", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "id: ev-1\ndata:\n\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"tools\":[{\"name\":\"blocked\"\n\n")
		}))
		defer up.Close()
		localSvc := svc
		localSvc.URL = up.URL
		req := httptest.NewRequest(http.MethodPost, "http://localhost/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		rec := httptest.NewRecorder()
		serveMCP(rec, req, localSvc)
		body := rec.Body.String()
		if strings.Contains(body, "blocked") {
			t.Fatalf("corrupted post-priming event leaked blocked tool:\n%s", body)
		}
		if !strings.Contains(body, `"error"`) {
			t.Fatalf("expected JSON-RPC error event after post-priming corruption:\n%s", body)
		}
	})
}

// P2-05 Round 4: MCP 2025-11-25 GET SSE stream resumption filters resumed
// tools/list responses, supports multi-hop resumption, preserves notifications/
// heartbeats/cursors/concurrent sessions, streams immediately when upstream stays
// open, and rejects malformed or oversized resumed tools/list payloads.
func TestGuardMCPGetResumptionToolsListFiltering(t *testing.T) {
	// 1. Standard resumption + multi-hop (ev-1 -> ev-2 priming -> ev-3 multiline tools/list + heartbeat + notification).
	t.Run("resumption_multihop_and_notifications", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			switch r.Method {
			case http.MethodPost:
				_, _ = io.WriteString(w, "id: ev-1\nretry: 500\ndata:\n\n")
			case http.MethodGet:
				switch r.Header.Get("Last-Event-ID") {
				case "ev-1":
					_, _ = io.WriteString(w, "id: ev-2\ndata:\n\n")
				case "ev-2":
					_, _ = io.WriteString(w, ": ping\n\n")
					_, _ = io.WriteString(w, "event: message\nid: ev-n\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n")
					_, _ = io.WriteString(w, "id: ev-3\ndata: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{\n"+
						"data: \"nextCursor\":\"p2\",\"tools\":[{\"name\":\"ok\"},{\"name\":\"blocked\"}]}}\n\n")
				default:
					t.Errorf("unexpected Last-Event-ID=%q", r.Header.Get("Last-Event-ID"))
				}
			}
		}))
		defer up.Close()

		req := TurnRequest{
			ReadOnlyMCP: map[string]config.ReadOnlyServer{
				"mock": {URL: up.URL, Tools: []string{"ok"}, DisabledTools: []string{"blocked"}},
			},
			PromptInput: PromptInput{IsGroup: true},
		}
		stop, err := req.guardMCP()
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		proxyURL := req.ReadOnlyMCP["mock"].URL

		doReq := func(method, lastID, body string) (int, string) {
			var rdr io.Reader
			if body != "" {
				rdr = strings.NewReader(body)
			}
			hr, _ := http.NewRequest(method, proxyURL, rdr)
			hr.Header.Set("Mcp-Protocol-Version", "2025-11-25")
			if method == http.MethodPost {
				hr.Header.Set("Content-Type", "application/json")
				hr.Header.Set("Accept", "application/json, text/event-stream")
			} else {
				hr.Header.Set("Accept", "text/event-stream")
				hr.Header.Set("Last-Event-ID", lastID)
			}
			res, err := http.DefaultClient.Do(hr)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(res.Body)
			res.Body.Close()
			return res.StatusCode, string(raw)
		}

		if code, body := doReq(http.MethodPost, "", `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`); code != 200 || !strings.Contains(body, "ev-1") {
			t.Fatalf("POST priming failed: code=%d body=%q", code, body)
		}
		if code, body := doReq(http.MethodGet, "ev-1", ""); code != 200 || !strings.Contains(body, "ev-2") {
			t.Fatalf("first GET hop failed: code=%d body=%q", code, body)
		}
		code, body := doReq(http.MethodGet, "ev-2", "")
		if code != 200 {
			t.Fatalf("second GET hop failed: code=%d body=%q", code, body)
		}
		for _, want := range []string{": ping", "notifications/tools/list_changed", "id: ev-3", `"ok"`, `"nextCursor":"p2"`, `"id":7`} {
			if !strings.Contains(body, want) {
				t.Fatalf("resumed GET missing %q in:\n%s", want, body)
			}
		}
		if strings.Contains(body, "blocked") {
			t.Fatalf("resumed GET leaked blocked tool:\n%s", body)
		}

		// Verify tools/call enforcement remains intact.
		if code, body := doReq(http.MethodPost, "", `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"blocked","arguments":{}}}`); code != http.StatusForbidden || !strings.Contains(body, "not permitted") {
			t.Fatalf("blocked tools/call was not rejected: code=%d body=%q", code, body)
		}
	})

	// 2. Concurrent sessions with same RPC id=7 stay isolated; open upstream flushes immediately.
	t.Run("concurrent_sessions_and_open_upstream_flush", func(t *testing.T) {
		release := make(chan struct{})
		var once sync.Once
		closeRelease := func() { once.Do(func() { close(release) }) }
		defer closeRelease()

		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			sid := r.Header.Get("Mcp-Session-Id")
			if r.Method == http.MethodPost {
				if sid == "sess-A" {
					_, _ = io.WriteString(w, "id: a-1\ndata:\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":7,"result":{"content":[{"type":"text","text":"ok"}]}}`)
				return
			}
			if sid == "sess-A" {
				_, _ = io.WriteString(w, "id: a-2\ndata: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{\"tools\":[{\"name\":\"ok\"},{\"name\":\"blocked\"}]}}\n\n")
				if fl != nil {
					fl.Flush()
				}
				<-release // keep upstream open!
				return
			}
			// sess-B receives a tools/call-shaped result with the same RPC id=7.
			_, _ = io.WriteString(w, "id: b-2\ndata: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"call-result\"}]}}\n\n")
		}))
		defer up.Close()

		req := TurnRequest{
			ReadOnlyMCP: map[string]config.ReadOnlyServer{
				"mock": {URL: up.URL, Tools: []string{"ok"}, DisabledTools: []string{"blocked"}},
			},
			PromptInput: PromptInput{IsGroup: true},
		}
		stop, err := req.guardMCP()
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		proxyURL := req.ReadOnlyMCP["mock"].URL

		// Prime sess-A tools/list (id=7).
		pr, _ := http.NewRequest(http.MethodPost, proxyURL, strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`))
		pr.Header.Set("Content-Type", "application/json")
		pr.Header.Set("Mcp-Session-Id", "sess-A")
		resA, err := http.DefaultClient.Do(pr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resA.Body)
		resA.Body.Close()

		// sess-B GET with same id=7 but non-tools result must succeed untouched.
		grB, _ := http.NewRequest(http.MethodGet, proxyURL, nil)
		grB.Header.Set("Mcp-Session-Id", "sess-B")
		resB, err := http.DefaultClient.Do(grB)
		if err != nil {
			t.Fatal(err)
		}
		bodyB, _ := io.ReadAll(resB.Body)
		resB.Body.Close()
		if resB.StatusCode != 200 || !strings.Contains(string(bodyB), "call-result") {
			t.Fatalf("sess-B non-tools GET with same RPC id failed: code=%d body=%q", resB.StatusCode, string(bodyB))
		}

		// sess-A GET resumes tools/list while upstream stays open -> must flush filtered event immediately!
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		grA, _ := http.NewRequestWithContext(ctx, http.MethodGet, proxyURL, nil)
		grA.Header.Set("Mcp-Session-Id", "sess-A")
		grA.Header.Set("Last-Event-ID", "a-1")
		resGetA, err := http.DefaultClient.Do(grA)
		if err != nil {
			t.Fatal(err)
		}
		defer resGetA.Body.Close()
		scan := bufio.NewScanner(resGetA.Body)
		var gotData string
		for scan.Scan() {
			line := scan.Text()
			if strings.HasPrefix(line, "data:") {
				gotData = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
			if line == "" && gotData != "" {
				break
			}
		}
		if !strings.Contains(gotData, `"ok"`) || strings.Contains(gotData, "blocked") {
			t.Fatalf("open-upstream resumed GET wrong payload: %q", gotData)
		}
		cancel()
		closeRelease()
	})

	// 3. Malformed and oversized resumed GET streams fail closed (502 before headers; JSON-RPC error after priming).
	t.Run("malformed_and_oversized_resumed_get_rejected", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if r.Method == http.MethodPost {
				_, _ = io.WriteString(w, "id: bad-1\ndata:\n\n")
				return
			}
			switch r.Header.Get("Last-Event-ID") {
			case "bad-1":
				if r.Header.Get("Mcp-Session-Id") == "s-malformed" {
					_, _ = io.WriteString(w, "id: bad-2\ndata: {broken-json\n\n")
				} else if r.Header.Get("Mcp-Session-Id") == "s-after-prime" {
					_, _ = io.WriteString(w, "id: p-1\ndata:\n\n")
					_, _ = io.WriteString(w, "id: p-2\ndata: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{\"tools\":[{\"name\":\"blocked\",\"desc\":\"")
					chunk := strings.Repeat("x", 64<<10)
					for i := 0; i < 130; i++ {
						_, _ = io.WriteString(w, chunk)
					}
					_, _ = io.WriteString(w, "\"}]}}\n\n")
				}
			}
		}))
		defer up.Close()

		req := TurnRequest{
			ReadOnlyMCP: map[string]config.ReadOnlyServer{
				"mock": {URL: up.URL, Tools: []string{"ok"}, DisabledTools: []string{"blocked"}},
			},
			PromptInput: PromptInput{IsGroup: true},
		}
		stop, err := req.guardMCP()
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		proxyURL := req.ReadOnlyMCP["mock"].URL

		for _, sid := range []string{"s-malformed", "s-after-prime"} {
			pr, _ := http.NewRequest(http.MethodPost, proxyURL, strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`))
			pr.Header.Set("Content-Type", "application/json")
			pr.Header.Set("Mcp-Session-Id", sid)
			res, err := http.DefaultClient.Do(pr)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.ReadAll(res.Body)
			res.Body.Close()

			gr, _ := http.NewRequest(http.MethodGet, proxyURL, nil)
			gr.Header.Set("Mcp-Session-Id", sid)
			gr.Header.Set("Last-Event-ID", "bad-1")
			gres, err := http.DefaultClient.Do(gr)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(gres.Body)
			gres.Body.Close()
			if sid == "s-malformed" {
				if gres.StatusCode != http.StatusBadGateway || strings.Contains(string(body), "{broken-json") {
					t.Fatalf("malformed resumed GET expected 502 without leak, got %d: %q", gres.StatusCode, string(body))
				}
			} else {
				if strings.Contains(string(body), "blocked") || !strings.Contains(string(body), "-32603") {
					t.Fatalf("oversized post-priming resumed GET expected JSON-RPC -32603 error without leak, got %d: %q", gres.StatusCode, string(body))
				}
			}
		}
	})
}
