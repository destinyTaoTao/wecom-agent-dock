package agent

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestMCPJournalObservesSuccessfulBoundCallsOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".agents", "skills", "guide")
	putFixture(t, filepath.Join(dir, "SKILL.md"), "guide")
	putFixture(t, filepath.Join(dir, journalScript), fixtureStore)
	hash, e := skillCodeHash(dir)
	if e != nil {
		t.Fatal(e)
	}
	var response atomic.Value
	response.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body := response.Load().(string)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(body, "data:") {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	req := TurnRequest{TrustedGroup: true, SessionKey: "group:user:claude", GroupDir: filepath.Join(home, "data", "groups", "demo"), PromptInput: PromptInput{IsGroup: true},
		ReadOnlyMCP:    map[string]config.ReadOnlyServer{"data-a": {URL: srv.URL, Tools: []string{"list_tables"}}},
		TrustedQueries: map[string]config.TrustedQuery{"metadata": {Skill: "guide", CodeSHA256: hash, Journal: "state/journal.md", MCPSource: "data-a"}}}
	active := &turnResources{}
	active.set(req)
	stop, e := req.guardSessionTools("", active)
	if e != nil {
		t.Fatal(e)
	}
	defer stop()
	tools := req.ReadOnlyMCP[localServer].Tools
	if strings.Contains(strings.Join(tools, ","), "query_metadata") || !strings.Contains(strings.Join(tools, ","), "record_skill_note") {
		t.Fatal(tools)
	}
	const success = `{"jsonrpc":"2.0","id":42,"result":{"content":[{"type":"text","text":"private raw output"}]}}`
	const call = `{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"list_tables","arguments":{}}}`
	for _, tc := range []struct {
		result string
		ok     bool
	}{
		{success, true},
		{"data: " + success + "\n\n", true},
		{"data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\ndata: " + success + "\n\n", true},
		{strings.Replace(success, "42", "43", 1), false},
		{strings.Replace(success, "42", "\"42\"", 1), false},
		{strings.Replace(success, "\"content\"", "\"isError\":true,\"content\"", 1), false},
		{`{"jsonrpc":"2.0","id":42,"error":{"code":-32000}}`, false},
		{`{"jsonrpc":"2.0","id":42,"result":{}}`, false},
		{strings.Repeat("e", 1<<20+1), false},
	} {
		response.Store(tc.result)
		resp, e := http.Post(req.ReadOnlyMCP["data-a"].URL, "application/json", strings.NewReader(call))
		if e != nil {
			t.Fatal(e)
		}
		got, e := io.ReadAll(resp.Body)
		resp.Body.Close()
		if e != nil || string(got) != tc.result {
			t.Fatal("observer changed native output", e)
		}
		proof := active.active.Load().journal.take("mcp_data-a")
		if (proof != "") != tc.ok || strings.Contains(proof, "private") {
			t.Fatalf("unexpected proof for %d bytes, want %v", len(got), tc.ok)
		}
		active.set(req)
	}
}

func TestOverlappingMCPJournalRefresh(t *testing.T) {
	active := &turnResources{}
	active.set(TurnRequest{TrustedGroup: true, PromptInput: PromptInput{IsGroup: true}})
	journal := mcpJournal{active: active, key: "mcp_logs"}
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			close(started)
			<-release
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"first"}]}}`)
		} else {
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":2,"result":{"isError":true}}`)
		}
	}))
	defer srv.Close()
	svc := config.ReadOnlyServer{URL: srv.URL, Tools: []string{"read_logs"}}
	call := func(id int) {
		payload := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"read_logs","arguments":{}}}`, id)
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(payload))
		w := httptest.NewRecorder()
		serveMCPRoute(w, r, svc, nil, journal)
		if w.Code != 200 {
			t.Errorf("call %d status %d", id, w.Code)
		}
	}
	done := make(chan struct{})
	go func() { defer close(done); call(1) }()
	select {
	case <-started:
		call(2)
	case <-done:
		t.Error("first call did not reach upstream")
	case <-time.After(5 * time.Second):
		t.Error("first call timed out")
	}
	close(release)
	<-done
	if active.active.Load().journal.take(journal.key) != "" {
		t.Error("a late response replaced a newer failed check")
	}
}

func TestMCPJournalBindsEffectiveSource(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".agents", "skills", "guide")
	putFixture(t, filepath.Join(dir, "SKILL.md"), "guide")
	putFixture(t, filepath.Join(dir, journalScript), fixtureStore)
	hash, err := skillCodeHash(dir)
	if err != nil {
		t.Fatal(err)
	}
	q := config.TrustedQuery{Skill: "guide", CodeSHA256: hash, Journal: "state/journal.md", MCPSource: "data-a"}
	server := config.ReadOnlyServer{URL: "http://127.0.0.1:1111", Scopes: []string{"sit3"}, Tools: []string{"list_tables"}}
	req := TurnRequest{TrustedGroup: true, UserID: "alice", SessionKey: "group:alice:claude", GroupDir: filepath.Join(home, "data", "groups", "demo"), PromptInput: PromptInput{IsGroup: true}, ReadOnlyMCP: map[string]config.ReadOnlyServer{"data-a": server}, TrustedQueries: map[string]config.TrustedQuery{"metadata": q}}
	const tool = "mcp_data-a"
	read := func(s config.ReadOnlyServer) string {
		req.ReadOnlyMCP[q.MCPSource] = s
		active := &turnResources{}
		active.set(req)
		tools := localTools{}
		req.addTrustedQueries(tools, "", active)
		if _, ok := tools["read_skill_notes"]; !ok {
			t.Fatal("missing read tool")
		}
		out, e := tools["read_skill_notes"].run(t.Context(), map[string]string{"action": tool})
		if e != nil {
			t.Fatal(e)
		}
		return out
	}
	j, ok := req.journalBinding(dir, tool, q, nil)
	if !ok {
		t.Fatal("missing binding")
	}
	putFixture(t, j.path(), "SIT3-note")
	req.SessionKey = "group:alice:codex"
	if !strings.Contains(read(server), "SIT3-note") {
		t.Fatal("lost same-source notes")
	}
	other := server
	other.URL = "http://127.0.0.1:2222"
	if !strings.Contains(read(other), "暂无") {
		t.Error("notes crossed endpoint")
	}
	other = server
	other.Scopes = []string{"sit6"}
	if !strings.Contains(read(other), "暂无") {
		t.Error("notes crossed scope")
	}
}
