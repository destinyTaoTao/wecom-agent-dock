package agent

import (
	"strings"
	"testing"
)

func TestBothCLIsUseReadableScopedStages(t *testing.T) {
	for _, tc := range []struct{ server, tool, want string }{
		{"toolbox-sit3", "execute-sql", "SIT3 数据库"},
		{"dock_read", "search_text", "检索代码"},
		{"dock_read", "list_files", "项目"},
		{"dock_read", "read_image", "图片"},
		{"dock_read", "read_text", "代码与文档"},
		{"dock_read", "fetch_lark_doc", "飞书文档"},
		{"dock_read", "query_logs", "服务日志"},
		{"lark", "docx_fetch", "飞书文档"},
	} {
		codex := codexStageFromItem(map[string]any{"type": "mcp_tool_call", "server": tc.server, "tool": tc.tool})
		claude := FriendlyToolStage("mcp__"+tc.server+"__"+tc.tool, "PRIVATE_ARGUMENT")
		if codex != claude || !strings.Contains(claude, tc.want) || strings.Contains(claude, "PRIVATE_ARGUMENT") {
			t.Errorf("%s: %q %q", tc.tool, codex, claude)
		}
	}
	if got := FriendlyToolStage("Bash", "lark-cli docs +fetch --doc https://example.invalid/private"); !strings.Contains(got, "飞书文档") || strings.Contains(got, "private") {
		t.Fatal(got)
	}
}
