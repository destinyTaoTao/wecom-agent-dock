package agent

import (
	"errors"
	"strings"
)

const (
	modelHint  = "请管理员使用 /model 核对模型 ID、路由和访问权限。"
	effortHint = "请管理员使用 /effort 核对模型支持的思考强度。"
)

// The adapter's effective values are compared with the room overrides only
// to select a recovery path. Never include actual IDs or diagnostics here.
func FailureHintFor(err error, overrides Selection, effective Profile) string {
	hint := DraftFailureHint(err)
	if hint == "" {
		hint = FailureHint(err)
	}
	var cmd, override, value string
	switch hint {
	case modelHint:
		cmd, override, value = "/model", overrides.Model, effective.Model
	case effortHint:
		cmd, override, value = "/effort", overrides.Effort, effective.Effort
	default:
		return hint
	}
	if override != "" {
		return hint + "当前由本会话指定，可发 " + cmd + " default 清除该项覆盖。"
	}
	if value != "" {
		return hint + "当前沿用网关设置。请在本机管理中心 6 → 2 选择对应引擎，修正该项或输入 default 清除，保存并自检后发 /reload。"
	}
	return hint + "网关未指定该项。请在运行机器上核对 CLI 默认模型、供应商配置和登录状态。"
}

// FailureHint only emits fixed recovery guidance. Diagnostics can contain
// local paths, provider URLs, tokens, and text returned by external tools.
func FailureHint(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errSessionMismatch) {
		return errSessionMismatch.Error()
	}
	text := strings.ToLower(err.Error())
	matches := func(options ...string) bool {
		for _, s := range options {
			if strings.Contains(text, s) {
				return true
			}
		}
		return false
	}
	switch {
	case matches("permission prompts are not available", "requires approval but", "permission denied in non-interactive"):
		return "本机 CLI 需要人工批准，当前会话无法确认。请管理员在运行机器核对该工具的授权。"
	case matches("binary not found", "executable file not found", "unknown option", "unexpected argument", "unrecognized option", "unknown flag"):
		return "请管理员用 /agent list 查看兼容引擎，并在运行机器执行 check 核对 CLI 安装和版本。"
	case matches("invalid api key", "invalid_api_key", "invalid x-api-key", "authentication_error", "authentication failed", "not logged in", "login required", "please log in", "please run /login", "unauthorized", "token expired", "认证失败", "模型设置缺少认证"):
		return "请管理员在运行机器核对 Agent 登录和供应商认证。请勿在聊天中发送密钥。"
	case matches("insufficient_quota", "insufficient quota", "quota exceeded", "exceeded your current quota", "credit balance", "usage limit", "额度不足"):
		return "模型服务提示额度不足，请管理员检查运行账号的用量和额度。"
	case matches("context_length_exceeded", "context length exceeded", "context_window_exceeded", "context window", "maximum context length", "prompt is too long", "input is too long", "request_too_large", "tokens exceed", "exceeds the maximum number of tokens", "too many tokens", "上下文超限", "上下文长度"):
		return "当前对话上下文已超出模型窗口限制，请发 /new <问题> 开启新会话。"
	case matches("rate_limit", "rate limit", "too many requests"):
		return "模型服务可能正在限流，请稍后重试。"
	case matches("overloaded", "overloaded_error", "bad gateway", "service unavailable", "gateway timeout", "gateway time-out", "temporarily unavailable", "upstream connect error", "connection reset", "econnreset", "etimedout", "tls handshake timeout", "网络重置", "服务繁忙") || hasGatewayHTTPStatus(text):
		return "上游模型服务繁忙或网络波动，请稍后重试。"
	case matches("reasoning_effort", "reasoning effort", "invalid effort", "unsupported effort"):
		return effortHint
	case matches("model not found", "model_not_found", "unknown model", "invalid model", "invalid_model", "unsupported model", "model is not supported", "model does not exist", "does not exist or you do not have access", "模型不存在"):
		return modelHint
	}
	return ""
}

func hasGatewayHTTPStatus(lower string) bool {
	for _, code := range []string{"502", "503", "504", "529"} {
		for _, prefix := range []string{
			"http " + code, "http/1.1 " + code, "http/2 " + code,
			"status " + code, "status: " + code, "status=" + code,
			"status code " + code, "status code: " + code,
			"error " + code, "code " + code, "code: " + code,
			"(" + code + ")",
		} {
			idx := strings.Index(lower, prefix)
			if idx < 0 {
				continue
			}
			end := idx + len(prefix)
			if strings.HasSuffix(prefix, ")") || end == len(lower) || !isASCIIAlphaNum(lower[end]) {
				return true
			}
		}
		if strings.HasPrefix(lower, code+" ") {
			return true
		}
	}
	return false
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
