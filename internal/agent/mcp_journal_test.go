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
