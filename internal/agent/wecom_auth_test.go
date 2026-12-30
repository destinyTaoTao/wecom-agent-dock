package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

const deniedGrant = `{"errcode":850003,"help_message":"[授权](https://work.weixin.qq.com/ai/aiHelper/authorizationList?aibotid=synthetic-bot&type=doc)"}`

func TestAgentGrantOnlyFromFailedWeComTools(t *testing.T) {
	const denied = deniedGrant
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
				if (i == 0 && (len(r.Grants) != 1 || !r.Grants["doc"].ForBot("synthetic-bot"))) || (i != 0 && len(r.Grants) != 0) {
					t.Fatalf("grant classification %d", i)
				}
			}
			// A failed call for another service must not hide the first one.
			// A newer denial for the same service replaces the previous one.
			lines := strings.Split(s, "\n")
			body := lines[0]
			if name == "claude" {
				body += "\n" + lines[1] // paired tool_use and tool_result
			}
			part := func(service, bot, id string) string {
				return strings.NewReplacer("doc", service, "synthetic-bot", bot, "t1", id).Replace(body)
			}
			stream := strings.Join([]string{part("doc", "old-bot", "t0"), part("meeting", "meeting-bot", "t2"), s}, "\n")
			r, err := parse(strings.NewReader(stream), "", func(Event) {})
			if err != nil || r == nil || len(r.Grants) != 2 || !r.Grants["doc"].ForBot("synthetic-bot") || !r.Grants["meeting"].ForBot("meeting-bot") {
				t.Fatal("failed to collect and de-duplicate multiple services")
			}
			if raw, err := json.Marshal(r); err != nil || strings.Contains(string(raw), "meeting") || strings.Contains(string(raw), "Grants") {
				t.Fatal("serialized CLI grant information")
			}
		})
	}
	for _, s := range []string{strings.Replace(claude, `"tool_use_id":"t1"`, `"tool_use_id":"missing"`, 1), fmt.Sprintf(`{"type":"result","is_error":false,"result":%q}`, denied)} {
		r, err := parseClaudeStreamJSON(strings.NewReader(s), "", nil)
		if err != nil || r == nil || len(r.Grants) != 0 {
			t.Fatal("accepted unrelated tool or model output")
		}
	}
}

func TestGrantFailureStopsAutomaticReplay(t *testing.T) {
	result := &TurnResult{}
	result.recordCLIError("doc", deniedGrant)
	a := &draftProbe{result: result, failure: ErrStaleSession}
	eng := NewEngine(config.DefaultConfig().Agents, PoolOptions{})
	defer eng.Close()
	eng.Register(a)
	got, err := eng.RunTurn(t.Context(), TurnRequest{Agent: a.Name(), ThreadID: "stale"}, nil)
	if !errors.Is(err, ErrStaleSession) || !got.hasGrants() || len(a.seen) != 1 {
		t.Fatal("grant lost or denied request replayed")
	}
}

func TestGrantRetainedWithoutFinalAnswer(t *testing.T) {
	if os.Getenv("WECOM_AGENT_DOCK_TEST_DENIAL") == "1" {
		fmt.Fprintf(os.Stdout, `{"type":"item.completed","item":{"type":"command_execution","command":"wecom-cli doc get","exit_code":1,"aggregated_output":%q}}
{"type":"turn.completed"}
`, deniedGrant)
		os.Exit(0)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	result, err := RunProcessStream(t.Context(), "codex", true, ProcessSpec{
		Binary: exe, Args: []string{"-test.run=^TestGrantRetainedWithoutFinalAnswer$"},
		Restricted: true, ExtraEnv: map[string]string{"WECOM_AGENT_DOCK_TEST_DENIAL": "1"},
	}, func(stdout io.Reader) (*TurnResult, error) {
		return parseCodexJSONL(stdout, "test", nil)
	})
	if err == nil || !result.hasGrants() || !result.Grants["doc"].Valid() {
		t.Fatal("empty final answer should still retain the previous grant")
	}
}
