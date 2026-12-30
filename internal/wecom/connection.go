package wecom

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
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

var probeReqSeq atomic.Int64

// ProbeSubscription performs a short-lived aibot_subscribe handshake over a
// temporary WebSocket and closes the connection immediately after verifying
// the ACK. Callers must confirm no local bot instance is running beforehand to
// avoid triggering WeCom single-connection displacement. Returned errors work
// directly with ConnectionHint and retain no remote errmsg, URL, or secret.
func ProbeSubscription(ctx context.Context, wsURL, botID, botSecret string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	wsURL = strings.TrimSpace(wsURL)
	if wsURL == "" {
		wsURL = DefaultWSEndpoint
	}
	botID = strings.TrimSpace(botID)
	botSecret = strings.TrimSpace(botSecret)
	if botID == "" || botSecret == "" {
		return errors.New("wecom: bot_id and bot_secret are required")
	}

	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	conn, resp, err := websocket.DefaultDialer.DialContext(probeCtx, wsURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		if probeCtx.Err() != nil {
			return connectionError("dial", probeCtx.Err())
		}
		return connectionError("dial", err)
	}
	stopClose := context.AfterFunc(probeCtx, func() {
		_ = conn.Close()
	})
	defer func() {
		if stopClose() {
			_ = conn.WriteControl(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
				time.Now().Add(100*time.Millisecond),
			)
		}
		_ = conn.Close()
	}()

	conn.SetReadLimit(wsMaxInboundFrame)
	deadline := time.Now().Add(15 * time.Second)
	if d, ok := probeCtx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}

	subReqID := fmt.Sprintf("aibot_subscribe_probe_%d_%d", time.Now().UnixMilli(), probeReqSeq.Add(1))
	subFrame := map[string]any{
		"cmd":     "aibot_subscribe",
		"headers": map[string]string{"req_id": subReqID},
		"body": map[string]string{
			"bot_id": botID,
			"secret": botSecret,
		},
	}
	_ = conn.SetWriteDeadline(deadline)
	if err := conn.WriteJSON(subFrame); err != nil {
		if probeCtx.Err() != nil {
			return connectionError("subscribe write", probeCtx.Err())
		}
		return connectionError("subscribe write", err)
	}
	_ = conn.SetWriteDeadline(time.Time{})

	_ = conn.SetReadDeadline(deadline)
	var subResp Frame
	if err := conn.ReadJSON(&subResp); err != nil {
		if probeCtx.Err() != nil {
			return connectionError("subscribe read", probeCtx.Err())
		}
		return connectionError("subscribe read", err)
	}
	_ = conn.SetReadDeadline(time.Time{})

	if subResp.Headers.ReqID != subReqID || subResp.ErrCode == nil {
		return errInvalidSubscription
	}
	if *subResp.ErrCode != 0 {
		return subscriptionRejected(*subResp.ErrCode)
	}
	return nil
}
