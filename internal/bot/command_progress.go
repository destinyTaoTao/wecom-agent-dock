package bot

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// Most commands finish in milliseconds. Delay only the placeholder, never
// command execution or admission to the per-user queue. Git and draft work
// register cancellation themselves before releasing the next message.
type commandProgress struct {
	timer  *time.Timer
	stream *wecom.StreamResponder
	cancel context.CancelFunc
}

func commandStage(cmd parsedCmd) string {
	return commandStageForMessage(nil, cmd)
}

func commandStageForMessage(msg *wecom.IncomingMessage, cmd parsedCmd) string {
	sub, _ := splitFirstToken(cmd.arg)
	switch cmd.name {
	case "/sync":
		return "正在同步分支，发 /stop 可取消"
	case "/init":
		return "正在核对项目并初始化，发 /stop 可取消同步或整理"
	case "/context":
		if cmd.arg != "" && !strings.EqualFold(strings.TrimSpace(cmd.arg), "show") {
			return "正在处理群背景，发 /stop 可取消整理"
		}
	case "/project":
		switch strings.ToLower(sub) {
		case "sync", "同步", "add", "添加":
			return "正在准备项目和分支，发 /stop 可取消同步"
		case "describe":
			return "正在处理项目摘要，发 /stop 可取消生成"
		case "scan", "扫描", "刷新", "search", "查找", "发现":
			return "正在查询本机项目索引"
		case "remove", "移除", "clear", "清空":
			return "正在更新项目绑定"
		}
	case "/agent", "/model", "/effort":
		return "正在检查本机引擎和参数"
	case "/member":
		return "正在核对成员信息"
	case "/auth":
		if msg == nil || (msg.ChatType == "single" && !msg.FromVoice && !msg.HasQuote && !msg.HasMedia()) {
			return "正在检查授权状态并准备本机二维码"
		}
	case "/doc":
		if msg != nil && msg.HasMedia() && !msg.FromVoice {
			return "正在下载并归档群文档"
		}
	case "/pin":
		if strings.TrimSpace(cmd.arg) == "" {
			return "正在整理并收录 FAQ，发 /stop 可取消"
		}
	case "/review":
		if strings.EqualFold(sub, "pin") {
			return "正在整理并收录 FAQ，发 /stop 可取消"
		}
	}
	return ""
}

func beginCommandProgress(ctx context.Context, tr wecom.Transport, msg *wecom.IncomingMessage, cmd parsedCmd, admin bool) *commandProgress {
	if !admin {
		return nil
	}
	stage := commandStageForMessage(msg, cmd)
	if stage == "" {
		return nil
	}
	pctx, cancel := context.WithCancel(ctx)
	s := wecom.NewStreamResponder(pctx, tr, msg.ReplyCtx, 12*time.Second, false)
	return &commandProgress{stream: s, cancel: cancel, timer: time.AfterFunc(650*time.Millisecond, func() { s.Start(stage) })}
}

func (p *commandProgress) close() {
	if p != nil {
		p.timer.Stop()
		p.cancel()
	}
}

func (p *commandProgress) finish(ctx context.Context, reply string) bool {
	if p == nil || p.timer.Stop() {
		return false
	}
	// Finish serializes with any progress ACK and suppresses late timers. A
	// failed or ambiguous final ACK never causes a second command execution.
	if _, err := p.stream.Finish(ctx, reply); err != nil {
		slog.Warn("command delivery not confirmed", "stream", p.stream.StreamID(), "err", err)
	}
	return true
}
