package agent

import (
	"strings"
	"testing"
)

func TestCodexToolReceiptsAreUniqueAndConservative(t *testing.T) {
	raw := `{"type":"item.started","item":{"type":"mcp_tool_call","id":"a","server":"docs","tool":"read"}}
{"type":"item.completed","item":{"type":"mcp_tool_call","id":"a","status":"completed","server":"docs","tool":"read","result":{"isError":true}}}
{"type":"item.completed","item":{"type":"mcp_tool_call","id":"a","status":"completed","server":"docs","tool":"read"}}
{"type":"item.started","item":{"type":"command_execution","id":"b"}}
{"type":"item.completed","item":{"type":"command_execution","id":"b","exit_code":0}}
{"type":"item.started","item":{"type":"mcp_tool_call","id":"c","server":"docs","tool":"search"}}
{"type":"item.completed","item":{"type":"command_execution","id":"d","exit_code":1}}
{"type":"item.completed","item":{"type":"mcp_tool_call","server":"other","tool":"read","status":"completed"}}
{"type":"item.completed","item":{"type":"agent_message","text":"done"}}
{"type":"turn.completed"}`
	r, err := parseCodexJSONL(strings.NewReader(raw), "", nil)
	if err != nil || r.ToolCalls != 4 || r.ToolReturns != 1 || r.ToolFailures != 2 {
		t.Fatalf("incorrect terminal accounting: %v %+v", err, r)
	}
}
