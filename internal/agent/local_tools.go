package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// Local tools share the per-process loopback guard with upstream MCP. They
// provide structured inputs to narrow operations, never a shell command.
const localServer = "dock_read"

type localTool struct {
	localState         bool
	description        string
	params             map[string]config.QueryParam
	required, optional []string
	run                func(context.Context, map[string]string) (string, error)
	image              func(string) ([]byte, string, error)
}
type localTools map[string]localTool

func (tools localTools) names() []string {
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

var queryFieldHelp = map[string]string{
	"environment":  "Environment selected for this turn",
	"name":         "Letters, numbers, hyphens and underscores only",
	"trace":        "Trace ID, including ^ or : separators",
	"milliseconds": "Unix timestamp in milliseconds",
	"datetime":     "YYYY-MM-DD HH:MM:SS",
}

func (t localTool) schema(name string) map[string]any {
	props := map[string]any{}
	for _, key := range append(slices.Clone(t.required), t.optional...) {
		field := map[string]any{"type": "string"}
		param := t.params[key]
		if len(param.Values) > 0 {
			field["enum"] = param.Values
		}
		if desc := queryFieldHelp[param.Type]; desc != "" {
			field["description"] = desc
		}
		if query, key, ok := strings.Cut(param.FromResult, "."); ok {
			field["description"] = "Use " + key + " from query_" + query + " for the same inputs in this turn."
		}
		props[key] = field
	}
	return map[string]any{"name": name, "description": t.description,
		"inputSchema": map[string]any{"type": "object", "properties": props, "required": append([]string{}, t.required...), "additionalProperties": false},
		"annotations": map[string]bool{"readOnlyHint": !t.localState, "destructiveHint": false}}
}

func (tools localTools) serve(w http.ResponseWriter, req *http.Request, svc config.ReadOnlyServer) {
	if req.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 64<<10))
	if err != nil {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	body, id, method, reason, ok := checkedMCPDetailed(raw, svc)
	if !ok {
		writeMCPDenied(w, id, reason)
		return
	}
	if strings.HasPrefix(method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if id == nil {
		writeMCPDenied(w, nil, "missing request id")
		return
	}
	var msg struct {
		Params struct {
			ProtocolVersion string
			Name            string
			Arguments       map[string]string
		}
	}
	if json.Unmarshal(body, &msg) != nil {
		writeMCPDenied(w, id, "expected string arguments")
		return
	}
	result := map[string]any{}
	switch method {
	case "initialize":
		result["protocolVersion"] = msg.Params.ProtocolVersion
		result["serverInfo"] = map[string]string{"name": localServer, "version": "1"}
		result["capabilities"] = map[string]any{"tools": map[string]bool{}}
	case "tools/list":
		list := make([]map[string]any, 0, len(tools))
		for _, name := range tools.names() {
			list = append(list, tools[name].schema(name))
		}
		result["tools"] = list
	case "tools/call":
		tool, exists := tools[msg.Params.Name]
		if !exists {
			writeMCPDenied(w, id, "unavailable tool")
			return
		}
		args := msg.Params.Arguments
		for key, v := range args {
			if (!slices.Contains(tool.required, key) && !slices.Contains(tool.optional, key)) || len(v) > 4096 || strings.ContainsRune(v, 0) {
				writeMCPDenied(w, id, "unsupported argument")
				return
			}
		}
		for _, key := range tool.required {
			if strings.TrimSpace(args[key]) == "" {
				writeMCPDenied(w, id, "missing "+key)
				return
			}
		}
		var text string
		if tool.image != nil {
			data, mime, e := tool.image(args["path"])
			if e == nil {
				result["content"] = []map[string]string{{"type": "image", "mimeType": mime, "data": base64.StdEncoding.EncodeToString(data)}}
				break
			}
			err = e
		} else {
			text, err = tool.run(req.Context(), args)
		}
		if err != nil {
			result["isError"] = true
			text = "读取失败。请检查目标是否在授权范围、文件格式和参数是否正确。"
			switch {
			case errors.Is(err, errMissingReceipt):
				text = "请先用相同的参数重新查询目标，再选择结果中符合条件的同一条记录。" + err.Error()
			case errors.Is(err, errReportedStatus):
				text = "查询尚未完成。请按技能说明处理以下状态，切勿将其作为无数据的结论。" + err.Error()
			case errors.Is(err, errLarkLogin):
				text = "飞书登录或应用配置不可用，请管理员在本机检查，勿在群内发送凭据。"
			case errors.Is(err, errLarkAccess):
				text = "当前飞书身份无权查看或资源不存在。请核对链接与分享范围，不能切换身份重试。"
			case errors.Is(err, errLarkBusy):
				text = "飞书暂时限流，请稍后再查。"
			case errors.Is(err, errSkillChanged):
				text = "技能代码版本与已审核的版本不一致，已停止调用。请管理员复核技能包。"
			case errors.Is(err, errQueryTooLarge):
				text = "查询结果过大，请缩小时间范围、分页或使用关键词。"
			case errors.Is(err, context.DeadlineExceeded):
				text = "本次查询超时，请缩小查询范围。超时不代表没有数据。"
			case errors.Is(err, errQueryUnavailable):
				text = "只读查询入口不可用，请管理员检查 CLI 登录状态、脚本与权限。"
			}
		}
		result["content"] = []map[string]string{{"type": "text", "text": wecom.RedactSecrets(text)}}
	case "ping":
	case "resources/list":
		result["resources"] = []any{}
	case "resources/templates/list":
		result["resourceTemplates"] = []any{}
	case "prompts/list":
		result["prompts"] = []any{}
	default:
		writeMCPDenied(w, id, "unsupported method")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

var errQueryUnavailable = errors.New("read-only query unavailable")
