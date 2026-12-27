package agent

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestRestrictiveMCPAnnotationsRevokeOnlyThatRoute(t *testing.T) {
	svc := config.ReadOnlyServer{Tools: []string{"lookup", "action", "read", "git_push"}}
	list := `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"lookup","annotations":{"readOnlyHint":false}},{"name":"action","annotations":{"readOnlyHint":true,"destructiveHint":true}},{"name":"read"},{"name":"git_push","annotations":{"readOnlyHint":true}}]}}`
	for _, mode := range []string{"json", "sse", "resume"} {
		t.Run(mode, func(t *testing.T) {
			tracker := newMCPToolsListTracker()
			var result string
			if mode == "json" {
				b, ok := filterToolsListMessage([]byte(list), svc, tracker)
				if !ok {
					t.Fatal("bad list")
				}
				result = string(b)
			} else {
				opts := sseFilterOpts{tracker: tracker, mode: sseModeStrictToolsList, svc: svc, maxEventBytes: maxToolsListBytes}
				if mode == "resume" {
					opts.mode = sseModeGetStream
					opts.resumedToolsList = true
				}
				var data bytes.Buffer
				if err := streamFilteredMCPSSE(&data, func() {}, func() {}, strings.NewReader("data: "+list+"\n\n"), opts); err != nil {
					t.Fatal(err)
				}
				result = data.String()
			}
			for _, tool := range svc.Tools {
				if strings.Contains(result, `"name":"`+tool+`"`) != (tool == "read") {
					t.Fatalf("bad discovery %s", result)
				}
				req := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":{}}}`, tool))
				if _, _, _, _, ok := checkedMCPRequest(req, svc, tracker); ok != (tool == "read") {
					t.Fatalf("bad direct call %s", tool)
				}
				if _, _, _, _, ok := checkedMCPRequest(req, svc, newMCPToolsListTracker()); ok != (tool != "git_push") {
					t.Fatalf("leak across routes %s", tool)
				}
			}
		})
	}
}

func TestSQLAliasesStayReadOnly(t *testing.T) {
	for _, tc := range []struct {
		tool, args string
		ok         bool
	}{
		{"orders_query_sql", `{"query":"SELECT count(*) FROM orders"}`, true},
		{"ordersQuerySQL", `{"query":"DELETE FROM orders"}`, false},
		{"ordersQuerySql", `{"query":"DELETE FROM orders"}`, false},
		{"orders-sql-query", `{"statement":"UPDATE orders SET n=0"}`, false},
		{"run_sql", `{"not_a_query":"x"}`, false},
		{"custom", `{"sqlStatement":"DROP TABLE t"}`, false},
		{"custom", `{"SQL":"SELECT 1","sql":"SELECT 1"}`, false},
		{"gitnexus_query", `{"query":"业务调用链"}`, true},
	} {
		svc := config.ReadOnlyServer{Tools: []string{tc.tool}}
		msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tc.tool, tc.args)
		if _, ok := checkedMCP([]byte(msg), svc); ok != tc.ok {
			t.Errorf("%s(%s)=%t", tc.tool, tc.args, ok)
		}
	}
}
