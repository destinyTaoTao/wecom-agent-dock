package agent

import "strings"

// FailureHint only emits fixed recovery guidance. Diagnostics can contain
// local paths, provider URLs, tokens, and text returned by external tools.
func FailureHint(err error) string {
	if err == nil {
		return ""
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
	case matches("binary not found", "executable file not found", "unknown option", "unexpected argument", "unrecognized option", "unknown flag"):
		return "请管理员用 /agent list 查看兼容引擎，并在运行机器执行 check 核对 CLI 安装和版本。"
	case matches("invalid api key", "invalid_api_key", "invalid x-api-key", "authentication_error", "authentication failed", "not logged in", "login required", "please log in", "please run /login", "unauthorized", "token expired", "认证失败", "模型设置缺少认证"):
		return "请管理员在运行机器核对 Agent 登录和供应商认证。请勿在聊天中发送密钥。"
	case matches("insufficient_quota", "insufficient quota", "quota exceeded", "exceeded your current quota", "credit balance", "usage limit", "额度不足"):
		return "模型服务提示额度不足，请管理员检查运行账号的用量和额度。"
	case matches("rate_limit", "rate limit", "too many requests"):
		return "模型服务可能正在限流，请稍后重试。"
	case matches("reasoning_effort", "reasoning effort", "invalid effort", "unsupported effort"):
		return "请管理员使用 /effort 核对思考强度，发 /effort default 清除本会话的强度覆盖。"
	case matches("model not found", "model_not_found", "unknown model", "invalid model", "invalid_model", "unsupported model", "model is not supported", "model does not exist", "does not exist or you do not have access", "模型不存在"):
		return "请管理员使用 /model 核对模型 ID、路由和访问权限。发 /model default 清除模型覆盖，/agent default 恢复全部默认设置。"
	}
	return ""
}
