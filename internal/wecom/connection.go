package wecom

import (
	"errors"
	"fmt"
	"net"
)

var (
	errDisplaced           = errors.New("wecom: disconnected_event")
	errInvalidSubscription = errors.New("wecom: invalid subscription ACK")
)

type subscriptionRejected int

func (code subscriptionRejected) Error() string {
	return fmt.Sprintf("subscribe rejected: errcode=%d", int(code))
}

// Avoid persisting remote close reasons, URLs and arbitrary server responses.
// Stage and error type are sufficient for the operator to decide what to check.
type connectionFailure struct {
	stage string
	cause error
}

func (f connectionFailure) Error() string {
	return fmt.Sprintf("wecom: %s failed (%T)", f.stage, f.cause)
}
func (f connectionFailure) Unwrap() error { return f.cause }

func connectionError(stage string, err error) error {
	return connectionFailure{stage, err}
}

// ConnectionHint is safe for the terminal and status.txt, including when the
// endpoint is a custom proxy. Never include the remote errmsg or the URL.
func ConnectionHint(status string, err error) string {
	switch status {
	case "connected":
		return "企微长连接订阅成功，可以收发消息。"
	case "stopped":
		return "企微连接已停止。"
	}
	var rejected subscriptionRejected
	var network net.Error
	var failure connectionFailure
	switch {
	case errors.As(err, &rejected):
		return fmt.Sprintf("企微订阅被拒绝（errcode=%d）。请核对长连接模式及同一机器人的 Bot ID 和 Secret。运行 bots 检查凭据来源，修改后重启。正在重试。", int(rejected))
	case errors.Is(err, errDisplaced):
		return "企微连接被替换。请检查其他设备或后台任务是否在使用同一机器人，只保留一个实例。稍后重连。"
	case errors.Is(err, errInvalidSubscription):
		return "订阅响应不完整或请求编号不匹配。请检查长连接地址和代理。正在重试。"
	case errors.As(err, &network) && network.Timeout():
		return "企微连接或响应超时。请检查网络、代理和防火墙。正在重试。"
	case errors.As(err, &failure):
		if failure.stage == "dial" {
			return "无法建立企微长连接。请检查网络、DNS、代理、证书和长连接地址。正在重试。"
		}
		if failure.stage != "read" {
			return "未完成企微订阅。请检查网络和长连接地址。正在重试。"
		}
	}
	return "企微连接已中断，正在重连。"
}
