package agent

import (
	"fmt"
	"strings"
	"testing"
)

func TestAgentGrantOnlyFromFailedWeComTools(t *testing.T) {
	const denied = `{"errcode":850003,"help_message":"[授权](https://work.weixin.qq.com/ai/aiHelper/authorizationList?aibotid=synthetic-bot&type=doc)"}`
	claude := strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"wecom-cli doc get --help"}}]}}`,
		fmt.Sprintf(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":[{"type":"text","text":%q}]}]}}`, "Exit code 1\n"+denied),
		`{"type":"result","is_error":false,"result":"required"}`,
	}, "\n")
	codex := fmt.Sprintf(`{"type":"item.completed","item":{"type":"command_execution","command":"powershell -Command \"wecom-cli.cmd doc get\"","exit_code":1,"aggregated_output":%q}}
{"type":"item.completed","item":{"type":"agent_message","text":"required"}}
{"type":"turn.completed"}`, denied)
	opencode := fmt.Sprintf(`{"type":"tool_use","part":{"tool":"bash","state":{"status":"error","input":{"command":"wecom-cli doc get"},"error":%q}}}
{"type":"text","part":{"text":"required"}}
{"type":"step_finish","part":{"reason":"stop"}}`, denied)
	for name, s := range map[string]string{"claude": claude, "codex": codex, "opencode": opencode} {
		t.Run(name, func(t *testing.T) {
			parse := parseClaudeStreamJSON
			switch name {
			case "codex":
				parse = parseCodexJSONL
			case "opencode":
				parse = parseOpenCodeJSONL
			}
			success := strings.NewReplacer(`"is_error":true`, `"is_error":false`, `"exit_code":1`, `"exit_code":0`, `"status":"error"`, `"status":"completed"`).Replace(s)
			for i, raw := range []string{s, success, strings.ReplaceAll(s, "wecom-cli", "other-binary"), strings.ReplaceAll(s, "work.weixin.qq.com", "example.invalid")} {
				r, err := parse(strings.NewReader(raw), "", nil)
				if err != nil || r == nil {
					t.Fatalf("failed to decode %d", i)
				}
				if (i == 0) != (r.Grant.Valid() && r.Grant.ForBot("synthetic-bot") && r.GrantService == "doc") {
					t.Fatalf("grant classification %d", i)
				}
			}
		})
	}
	for _, s := range []string{strings.Replace(claude, `"tool_use_id":"t1"`, `"tool_use_id":"missing"`, 1), fmt.Sprintf(`{"type":"result","is_error":false,"result":%q}`, denied)} {
		r, err := parseClaudeStreamJSON(strings.NewReader(s), "", nil)
		if err != nil || r == nil || r.Grant != nil {
			t.Fatal("accepted unrelated tool or model output")
		}
	}
}
