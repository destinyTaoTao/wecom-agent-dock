package agent

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

var errNativeResult = errors.New("未收到 CLI 的完整成功结果，请核对本机登录、模型与会话状态")

func parseNativeCLI(name string, r io.Reader, prior string, emit EventFunc) (*TurnResult, error) {
	var res *TurnResult
	var err error
	switch name {
	case "workbuddy":
		// CodeBuddy implements the Claude stream-json protocol, including tool IDs.
		dec := &claudeTurnDecoder{requestedID: prior, fixedSession: true, res: &TurnResult{}}
		if emit != nil {
			dec.emit = func(e Event) {
				if validNativeSession(name, dec.res.ThreadID) {
					emit(e)
				}
			}
		}
		res, err = dec.readOneShot(r)
		// CodeBuddy includes the previous turns' usage when resuming.
		res.Usage.Cumulative = true
		if err == nil && !res.confirmedResult {
			err = errNativeResult
		}
	case "zcode":
		res, err = parseZCode(r)
	default:
		res, err = parseLocalEvents(name, r, prior, emit)
	}
	if res != nil && res.ThreadID != "" && (!validNativeSession(name, res.ThreadID) || prior != "" && prior != res.ThreadID) {
		return nil, errSessionMismatch
	}
	if err != nil {
		return res, err
	}
	if res == nil || res.ThreadID == "" {
		return nil, errNativeResult
	}
	return res, nil
}

type localUsage struct {
	InputTokens, OutputTokens, CacheReadTokens int64
}

// ZCode --json writes a single, pretty-printed document rather than JSONL.
func parseZCode(r io.Reader) (*TurnResult, error) {
	var reply struct {
		SessionID, Response string
		Usage               localUsage
		Error               json.RawMessage
		Projection          struct{ Status string }
	}
	data, err := io.ReadAll(io.LimitReader(r, maxCLIEventBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCLIEventBytes {
		return nil, errOversizedEvent
	}
	if json.Unmarshal(data, &reply) != nil || strings.TrimSpace(reply.Response) == "" ||
		(len(reply.Error) != 0 && string(reply.Error) != "null") || reply.Projection.Status != "idle" {
		return nil, errNativeResult
	}
	return &TurnResult{ThreadID: reply.SessionID, Answer: strings.TrimSpace(reply.Response), confirmedResult: true,
		Usage: TokenUsage{InputTokens: reply.Usage.InputTokens, OutputTokens: reply.Usage.OutputTokens, CachedTokens: reply.Usage.CacheReadTokens}}, nil
}

// Decode only the fields we consume. In particular, Pi repeats messages,
// thinking, and the entire system context on several events.
type localEvent struct {
	Type, ID, SessionID, Phase, Text           string
	Tool, ToolName, CallID, ToolCallID, Status string
	IsError, Aborted                           bool
	WillRetry                                  *bool
	Args, Input                                map[string]any
	Result                                     json.RawMessage
	Usage                                      localUsage
	Reason                                     struct{ Kind string }
	AssistantMessageEvent                      struct{ Type, Delta string }
	Message                                    struct {
		Role, StopReason, Model string
		Content                 []struct{ Type, Text string }
		Usage                   struct{ Input, Output, CacheRead, CacheWrite int64 }
	}
}

func parseLocalEvents(name string, r io.Reader, prior string, emit EventFunc) (*TurnResult, error) {
	res := &TurnResult{}
	calls := make(map[string]string)
	var answer string
	var ended, success, mismatch bool
	var preview pemStreamRedactor
	var lastPreview time.Time
	err := ReadJSONLines(r, func(line []byte) bool {
		var e localEvent
		if json.Unmarshal(line, &e) != nil {
			return false
		}
		if e.Type == "session" {
			id := e.SessionID
			if name == "pi" {
				id = e.ID
			}
			mismatch = !validNativeSession(name, id) || !res.bindThread(id, prior)
			return mismatch
		}
		// Both protocols start with a session frame. Don't show unattributed output.
		if res.ThreadID == "" {
			return false
		}
		switch e.Type {
		case "tool_execution_start", "tool_call":
			res.observedTool = true
			preview.resetVisibleForTool()
			id, tool, input := e.CallID, e.Tool, e.Input
			if name == "pi" {
				id, tool, input = e.ToolCallID, e.ToolName, e.Args
			}
			res.recordTool(tool)
			if _, ok := calls[id]; id != "" && !ok {
				calls[id] = cliService(tool, input)
				res.ToolCalls++
			}
			if emit != nil {
				raw, _ := json.Marshal(input)
				emit(Event{Kind: EventStage, Stage: FriendlyToolStage(tool, string(raw))})
			}
			return false
		case "tool_execution_end", "tool_result":
			res.observedTool = true
			id := e.CallID
			if name == "pi" {
				id = e.ToolCallID
			}
			if service, ok := calls[id]; ok {
				delete(calls, id)
				if e.IsError || name == "dsh" && e.Status != "completed" {
					res.ToolFailures++
					if service != "" {
						var output any
						if json.Unmarshal(e.Result, &output) == nil {
							if obj, ok := output.(map[string]any); ok {
								output = obj["content"]
							}
							res.recordCLIError(service, output)
						}
					}
				} else {
					res.ToolReturns++
				}
			}
			return false
		}
		if name == "dsh" {
			switch e.Type {
			case "status":
				if e.Phase == "step_end" {
					res.Usage.InputTokens += e.Usage.InputTokens
					res.Usage.OutputTokens += e.Usage.OutputTokens
					res.Usage.CachedTokens += e.Usage.CacheReadTokens
				}
			case "text":
				if emit != nil && e.Text != "" {
					preview.write(e.Text)
					emit(Event{Kind: EventPreview, Text: wecom.RedactSecrets(preview.previewText())})
				}
			case "final":
				mismatch = !res.bindThread(e.SessionID, prior)
				success = e.Reason.Kind == "completed" && e.SessionID == res.ThreadID
				answer = e.Text
				return true
			}
			return false
		}
		switch e.Type {
		case "agent_start", "turn_start":
			ended, success, answer = false, false, ""
		case "message_update":
			if delta := e.AssistantMessageEvent; emit != nil && delta.Type == "text_delta" && delta.Delta != "" {
				preview.write(delta.Delta)
				if preview.readyForPreview() && time.Since(lastPreview) >= 400*time.Millisecond {
					lastPreview = time.Now()
					emit(Event{Kind: EventPreview, Text: wecom.RedactSecrets(preview.previewText())})
				}
			}
		case "message_end":
			m := e.Message
			if m.Role != "assistant" {
				return false
			}
			res.Model = m.Model
			res.Usage.InputTokens += m.Usage.Input
			res.Usage.OutputTokens += m.Usage.Output
			res.Usage.CachedTokens += m.Usage.CacheRead + m.Usage.CacheWrite
			answer = ""
			if m.StopReason == "stop" {
				var text []string
				for _, block := range m.Content {
					if block.Type == "text" {
						text = append(text, block.Text)
					}
				}
				answer = strings.Join(text, "\n")
			}
		case "agent_end":
			// Older versions end here. New versions can still retry before settling.
			ended = e.WillRetry == nil || !*e.WillRetry
			if e.WillRetry == nil {
				success = true
				return true
			}
		case "agent_settled":
			success = ended && !e.Aborted
			return true
		}
		return false
	})
	if mismatch {
		return nil, errSessionMismatch
	}
	if err != nil {
		return res, err
	}
	if !success || strings.TrimSpace(answer) == "" {
		return res, errNativeResult
	}
	res.Answer = strings.TrimSpace(answer)
	res.confirmedResult = true
	return res, nil
}
