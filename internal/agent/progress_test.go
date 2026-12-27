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
		{"feishu", "sheets_get_values", "飞书表格"},
		{"lark-mcp", "bitable_app_table_record_search", "飞书表格"},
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

func TestNativeToolProgressOmitsArguments(t *testing.T) {
	for _, tc := range []struct{ tool, input, want string }{
		{"Bash", `{"command":"& \"C:\\Program Files\\lark-cli.exe\" docs +fetch --doc PRIVATE"}`, "飞书文档"},
		{"exec_command", `{"cmd":"lark-cli  sheets +read --url PRIVATE"}`, "飞书表格"},
		{"command_execution", `'lark-cli.cmd' base +record-list --base-token PRIVATE`, "飞书表格"},
		{"powershell", `lark-cli.exe wiki +get --node PRIVATE`, "飞书文档"},
		{"Bash", `python 'PRIVATE/skills/demo/scripts/check.py'`, "排查"},
		{"Read", `{"file_path":"C:\\PRIVATE\\skills\\sample-garden\\SKILL.md"}`, "sample-garden"},
		{"Skill", `{"skill":"sample:garden","args":"PRIVATE"}`, "sample:garden"},
		{"Skill", `{"skill":"PRIVATE/argument --token xxx"}`, "技能"},
		{"Skill", `{"args":"PRIVATE", "skill":"sample\\PRIVATE"}`, "技能"},
		{"Skill", `{"skill":"sample\n<@PRIVATE>"}`, "技能"},
		{"Read", `{"file_path":"https://example.invalid/PRIVATE"}`, "文档"},
		{"Read", `{"file_path":"/tmp/PRIVATE?access_key=abc"}`, "文档"},
		{"unexpected <@PRIVATE>", "", "工具"},
	} {
		if got := FriendlyToolStage(tc.tool, tc.input); !strings.Contains(got, tc.want) || strings.Contains(got, "PRIVATE") {
			t.Errorf("stage for %s: %q (expected %s)", tc.tool, got, tc.want)
		}
	}
}

func TestCommentaryDoesNotCutThroughBareCredentials(t *testing.T) {
	long := strings.Repeat("排查", 34) + " fixture-orchid-very-long-token"
	if stage := codexCommentaryStage(long); strings.Contains(stage, "fixture") {
		t.Fatal("a partial credential would bypass the outbound filter")
	}
	if stage := codexCommentaryStage("核对环境。" + long); stage != "💭 核对环境。" {
		t.Error("expected the first complete sentence")
	}
}
