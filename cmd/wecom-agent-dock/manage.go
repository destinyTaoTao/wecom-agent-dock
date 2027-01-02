package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/observability"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
)

var statusHTTPTimeout = 1500 * time.Millisecond

// Use the same absolute installation paths as the launchers. A health port
// alone may belong to another installation. This identifier is informational
// only; stop and autostart still require independent OS ownership checks.
func instanceID(path, data string) string {
	root, _ := os.Executable()
	path, _ = filepath.Abs(path)
	data, _ = filepath.Abs(data)
	id := root + "\x00" + path + "\x00" + data
	if runtime.GOOS == "windows" {
		id = strings.ToLower(id)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
}

func managementStatus(path string, cfg *config.Config) string {
	return probeStatus(context.Background(), path, cfg).summary
}

type managerSnapshot struct {
	summary                 string
	running, ready, stopped bool
	hasCounts               bool
	active, queued          int
}

func waitForStartup(ctx context.Context, path string, cfg *config.Config, interval time.Duration) managerSnapshot {
	for {
		s := probeStatus(ctx, path, cfg)
		if s.ready || (cfg.Observability.HealthAddr == "" && s.running) {
			return s
		}
		select {
		case <-ctx.Done():
			return s
		case <-time.After(interval):
		}
	}
}

// Scheduled startup is asynchronous. Verify the executable, config and data
// identity and all expected bot subscriptions, not just the health port.
func showStartup(path string) {
	cfg, err := config.LoadPolicy(path)
	if err != nil {
		fmt.Println("读取本机配置失败，请在管理中心选 9 自检。")
		return
	}
	fmt.Println("正在确认本机实例和企微订阅…")
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	s := waitForStartup(ctx, path, cfg, 500*time.Millisecond)
	fmt.Println(s.summary)
	fmt.Println("管理员   ", managementAdmins(cfg))
	if !s.ready {
		fmt.Println("尚未确认全部机器人在线。请在管理中心按回车刷新，选 11 查看连接提示。")
	}
}

func (w *setupWizard) power(path, choice, state string, run func(action, state string) error) error {
	cfg, readErr := config.LoadPolicy(path)
	var snapshot managerSnapshot
	if readErr == nil {
		snapshot = probeStatus(context.Background(), path, cfg)
		if choice == "1" && snapshot.running {
			fmt.Fprintln(w.out, "当前实例已经运行，无需重复启动。")
			return nil
		}
	}
	if choice != "2" && state == loginEnabled {
		if readErr != nil {
			if !errors.Is(readErr, os.ErrNotExist) {
				return errors.New("请先选 9 核对配置。")
			}
			state = ""
		} else if len(cfg.Admins) == 0 {
			paired, err := localPairedAdmins(cfg)
			if err != nil {
				return err
			}
			if len(paired) == 0 {
				fmt.Fprint(w.out, "当前没有管理员，后台任务无法显示配对码。输入 Y 改为前台启动并配对，回车取消。登录自启设置保留。 ")
				answer, err := w.line()
				if err != nil || !strings.EqualFold(answer, "y") {
					return err
				}
				state = ""
			}
		}
	}
	var answer string
	if choice == "2" || choice == "3" {
		switch {
		case snapshot.hasCounts:
			fmt.Fprintf(w.out, "当前执行 %d，排队 %d。", snapshot.active, snapshot.queued)
		case readErr == nil && snapshot.stopped:
			fmt.Fprint(w.out, "当前未检测到运行中任务。")
		default:
			fmt.Fprint(w.out, "实例可能正在运行，暂时无法确认任务数。")
		}
		fmt.Fprint(w.out, "停止将中断执行和排队中的请求。确认请输入 Y，直接回车取消。 ")
		var err error
		answer, err = w.line()
		if err != nil {
			return err
		}
	}
	return managePower(choice, answer, func(action string) error { return run(action, state) })
}

func (w *setupWizard) afterSave(path, state string, run func(action, state string) error) error {
	for {
		fmt.Fprint(w.out, "输入 1 立即自检，2 自检并确认重启，3 端到端冒烟自检，回车返回管理中心。 ")
		choice, err := w.line()
		if err != nil {
			return err
		}
		switch choice {
		case "", "q", "back":
			return nil
		case "1":
			return run("check", state)
		case "2":
			return w.power(path, "3", state, run)
		case "3":
			return run("smoke", state)
		}
	}
}

type localSchedulerStatus struct {
	Active *int `json:"active_global"`
	Queued *int `json:"queued_global"`
}

type localStatusResponse struct {
	Instance        string                `json:"instance"`
	Bots            map[string]bool       `json:"bots"`
	LoadedFiles     config.FileRevisions  `json:"loaded_files"`
	RestartRequired bool                  `json:"restart_required"`
	Scheduler       *localSchedulerStatus `json:"scheduler"`
}

type localStatusProbe struct {
	State       localStatusResponse
	InvalidAddr bool
	TimedOut    bool
	Reachable   bool
	Matched     bool
}

type runningConfigSync struct {
	BotsChanged     bool
	MissingEvidence bool
	CredsChanged    bool
	RestartRequired bool
	ConfigChanged   bool
}

func (s runningConfigSync) Verified() bool {
	return !s.BotsChanged && !s.MissingEvidence && !s.CredsChanged && !s.RestartRequired && !s.ConfigChanged
}

func inspectRunningConfigSync(path string, cfg *config.Config, state localStatusResponse) runningConfigSync {
	var s runningConfigSync
	s.RestartRequired = state.RestartRequired
	if cfg == nil {
		s.MissingEvidence = true
		return s
	}
	if len(cfg.Bots) != len(state.Bots) {
		s.BotsChanged = true
	}
	for _, b := range cfg.Bots {
		if _, ok := state.Bots[b.Name]; !ok {
			s.BotsChanged = true
			break
		}
	}
	if state.LoadedFiles.Config == "" {
		s.MissingEvidence = true
		return s
	}
	disk := cfg.CurrentFiles(path)
	if disk.Config == "" {
		s.MissingEvidence = true
		return s
	}
	s.CredsChanged = disk.Credentials != state.LoadedFiles.Credentials
	s.ConfigChanged = disk.Config != state.LoadedFiles.Config
	return s
}

func fetchLocalStatus(ctx context.Context, path string, cfg *config.Config) localStatusProbe {
	var res localStatusProbe
	if cfg == nil {
		res.InvalidAddr = true
		return res
	}
	addr := cfg.Observability.HealthAddr
	if addr == "" {
		return res
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || (host != "127.0.0.1" && host != "localhost" && host != "::1") {
		res.InvalidAddr = true
		return res
	}
	if host == "localhost" {
		addr = net.JoinHostPort("127.0.0.1", port)
	}
	var dialed atomic.Bool
	dialer := &net.Dialer{Timeout: statusHTTPTimeout}
	client := http.Client{
		Timeout: statusHTTPTimeout,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				c, err := dialer.DialContext(ctx, network, address)
				if err == nil {
					dialed.Store(true)
				}
				return c, err
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/status", nil)
	if err != nil {
		res.InvalidAddr = true
		return res
	}
	resp, err := client.Do(req)
	if err != nil {
		if dialed.Load() {
			res.TimedOut = true
		}
		return res
	}
	defer resp.Body.Close()
	res.Reachable = true
	if resp.StatusCode != http.StatusOK ||
		json.NewDecoder(io.LimitReader(resp.Body, 128<<10)).Decode(&res.State) != nil ||
		res.State.Instance != instanceID(path, cfg.DataDir) ||
		len(res.State.Bots) == 0 {
		return res
	}
	res.Matched = true
	return res
}

func instanceLockHeld(cfg *config.Config) bool {
	if cfg == nil || strings.TrimSpace(cfg.DataDir) == "" {
		return false
	}
	return observability.InspectInstanceLock(filepath.Join(cfg.DataDir, "wecom-agent-dock.lock"))
}

func probeStatus(ctx context.Context, path string, cfg *config.Config) managerSnapshot {
	const (
		unknown = "未确认运行状态，请检查本机状态端口或查看第 11 项。"
		stopped = "已停止（选 1 启动）"
	)
	if cfg.Observability.HealthAddr == "" {
		if instanceLockHeld(cfg) {
			return managerSnapshot{summary: "运行中 · 已关闭状态端口，请查看第 11 项。", running: true}
		}
		return managerSnapshot{summary: stopped, stopped: true}
	}
	probe := fetchLocalStatus(ctx, path, cfg)
	if probe.InvalidAddr {
		return managerSnapshot{summary: unknown, running: instanceLockHeld(cfg)}
	}
	if !probe.Reachable {
		if instanceLockHeld(cfg) {
			return managerSnapshot{summary: "运行中 · 状态端口尚未就绪，请按回车刷新或查看第 11 项。", running: true}
		}
		if probe.TimedOut {
			return managerSnapshot{summary: unknown}
		}
		return managerSnapshot{summary: stopped, stopped: true}
	}
	if !probe.Matched {
		return managerSnapshot{summary: "未确认当前实例，状态端口返回了其他安装或旧版数据。", running: instanceLockHeld(cfg)}
	}
	state := probe.State
	online := 0
	for _, v := range state.Bots {
		if v {
			online++
		}
	}
	var out strings.Builder
	var active, queued int
	hasCounts := state.Scheduler != nil && state.Scheduler.Active != nil && state.Scheduler.Queued != nil
	if hasCounts {
		active = *state.Scheduler.Active
		queued = *state.Scheduler.Queued
		fmt.Fprintf(&out, "运行中 · 企微在线 %d/%d · 执行 %d · 排队 %d", online, len(state.Bots), active, queued)
	} else {
		fmt.Fprintf(&out, "运行中 · 企微在线 %d/%d · 任务数未确认", online, len(state.Bots))
	}
	syncState := inspectRunningConfigSync(path, cfg, state)
	changed := syncState.BotsChanged
	if len(cfg.Bots) > 0 {
		for i, bot := range cfg.Bots {
			up, ok := state.Bots[bot.Name]
			label := "在线"
			if !ok {
				changed = true
				label = "未匹配运行配置"
			} else if !up {
				label = "未连接"
			}
			if len(cfg.Bots) > 1 || !up {
				fmt.Fprintf(&out, "  #%d %s", i+1, label)
			}
		}
		if changed {
			out.WriteString("\n待处理    机器人列表有变更，自检通过后需重启。")
		} else if online < len(state.Bots) {
			out.WriteString("\n选 11 查看连接提示，选 4 管理机器人凭据。")
		}
		if !changed && !syncState.MissingEvidence {
			switch {
			case syncState.CredsChanged:
				out.WriteString("\n待处理    独立凭据文件发生变化或不可读。请先选 9 自检，更新凭据后需重启。")
			case syncState.RestartRequired:
				out.WriteString("\n待处理    上次重载仍有设置未生效，请选 9 自检，确认空闲后需重启。")
			case syncState.ConfigChanged:
				out.WriteString("\n待处理    配置文件有变更。选 9 自检后请管理员发 /reload。更换连接身份或凭据请重启。")
			}
		}
	}
	return managerSnapshot{
		summary:   out.String(),
		running:   true,
		ready:     !changed && online == len(state.Bots),
		hasCounts: hasCounts,
		active:    active,
		queued:    queued,
	}
}

func managementAdmins(cfg *config.Config) string {
	count := fmt.Sprintf("静态 %d 人", len(cfg.Admins))
	path := filepath.Join(cfg.DataDir, "bot.db")
	if file, err := os.Lstat(path); err == nil && file.Mode().IsRegular() {
		if ids, err := parsePairedIDs(store.ReadKV(path, pairedAdminsKey)); err == nil {
			count += fmt.Sprintf(" · 配对 %d 人", len(ids))
			if len(ids)+len(cfg.Admins) == 0 {
				return count + "\n待处理    选 1 前台启动（已在后台运行请先选 2 停止），订阅成功后 15 分钟内私聊 /pair 配对，或选 5 添加管理员。"
			}
			return count
		}
	}
	return count + " · 配对记录未确认"
}

// Never copy untrusted server messages, identity fields or raw log lines
// to the dashboard. Status files can outlive a process.
func diagnosticTail(path string) string {
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	const limit = 64 << 10
	if info, err := f.Stat(); err == nil && info.Size() > limit {
		if _, err = f.Seek(-limit, io.SeekEnd); err != nil {
			return ""
		}
	}
	data, _ := io.ReadAll(io.LimitReader(f, limit))
	return string(data)
}

func connectionSummary(detail string) string {
	if strings.HasPrefix(detail, "企微订阅被拒绝") {
		msg := "企微订阅被拒绝"
		if value, ok := strings.CutPrefix(detail, "企微订阅被拒绝（errcode="); ok {
			code, _, end := strings.Cut(value, "）")
			if n, err := strconv.ParseInt(code, 10, 32); end && err == nil {
				msg += fmt.Sprintf("（errcode=%d）", n)
			}
		}
		return msg + "，请核对长连接模式。管理中心选 4 → 2 更新对应的 Bot ID 和 Secret，重启生效。"
	}
	for _, hint := range []string{"企微长连接订阅成功", "企微连接被替换，请关闭重复实例", "无法建立企微长连接，请排查网络和代理", "企微连接或响应超时", "企微连接已中断", "企微连接已停止", "订阅响应不完整", "未完成企微订阅"} {
		prefix, _, _ := strings.Cut(hint, "，")
		if strings.HasPrefix(detail, prefix) {
			return hint
		}
	}
	return ""
}

func recentDiagnostics(cfg *config.Config) string {
	status := diagnosticTail(filepath.Join(cfg.DataDir, "status.txt"))
	log := diagnosticTail(configuredLogPath(cfg))
	var out strings.Builder
	out.WriteString("最近一次连接记录（可能已过期）")
	lines := strings.Split(status, "\n")
	if when, err := time.Parse(time.DateTime, strings.TrimSpace(lines[0])); err == nil {
		out.WriteString(" · " + when.Format(time.DateTime))
	}
	out.WriteByte('\n')
	// Only identify bots by their position in this config. Never copy
	// names, free-form error text, or unknown records from status.txt.
	summaries := make(map[string]string)
	for _, line := range lines {
		if !strings.HasPrefix(line, "[") {
			continue
		}
		quoted, err := strconv.QuotedPrefix(line[1:])
		if err != nil {
			continue
		}
		name, err := strconv.Unquote(quoted)
		rest, ok := strings.CutPrefix(line[1+len(quoted):], "] ")
		if err == nil && ok {
			_, detail, _ := strings.Cut(rest, "  ")
			summaries[name] = connectionSummary(detail)
		}
	}
	for i, bot := range cfg.Bots {
		hint := summaries[bot.Name]
		if hint == "" {
			hint = "未找到连接记录，请核对本机启动状态。"
		}
		fmt.Fprintf(&out, "#%d %s\n", i+1, hint)
	}
	if log == "" {
		out.WriteString("尚无可读日志。")
		return out.String()
	}
	fmt.Fprintf(&out, "最近 64 KiB 日志中，错误 %d，警告 %d，断线 %d 次。请在本机检查日志，勿转发原始内容。",
		strings.Count(log, "level=ERROR")+strings.Count(log, `"level":"ERROR"`), strings.Count(log, "level=WARN")+strings.Count(log, `"level":"WARN"`), strings.Count(log, "wecom ws disconnected"))
	return out.String()
}

func managePower(choice, answer string, run func(string) error) error {
	if choice == "1" {
		return run("start")
	}
	if !strings.EqualFold(answer, "y") {
		return nil
	}
	if choice == "3" {
		if err := run("check"); err != nil {
			return errors.New("自检失败，未停止当前实例。")
		}
	}
	if err := run("stop"); err != nil {
		return err
	}
	if choice == "3" {
		return run("start")
	}
	return nil
}

func cmdManage(args []string) int {
	exe, err := os.Executable()
	if err != nil || os.Chdir(filepath.Dir(exe)) != nil {
		return 1
	}
	path := filepath.Join(filepath.Dir(exe), "config.yaml")
	if len(args) == 1 && args[0] == "-wait-ready" {
		showStartup(path)
		return 0
	}
	input, e := os.Stdin.Stat()
	output, o := os.Stdout.Stat()
	if len(args) != 0 || e != nil || o != nil || input.Mode()&os.ModeCharDevice == 0 || output.Mode()&os.ModeCharDevice == 0 {
		fmt.Fprintln(os.Stderr, "请在本机终端双击 manage.cmd 或 manage.command。自定义配置请使用带 -config 的子命令。")
		return 2
	}
	run := func(action, state string) error { return runManagerAction(exe, path, action, state) }
	w := setupWizard{in: bufio.NewScanner(os.Stdin), out: os.Stdout}
	w.secret = w.hiddenLine
	for {
		state := loginTaskState()
		fmt.Printf("\nWeCom Agent Dock %s · 本机管理\n配置文件  %s\n登录自启  %s\n", version, path, state)
		raw, readErr := os.ReadFile(path)
		var cfg *config.Config
		if readErr == nil {
			cfg, readErr = config.Parse(raw)
		}
		if readErr != nil {
			fmt.Println("尚无可用配置。首次安装选 1，已有配置选 9 排查。")
		} else {
			w.noteModelReferences(raw)
			key := "agents." + cfg.DefaultAgent + "."
			fmt.Printf("运行状态  %s\n文件设置  %s · %s · 模型 %s", managementStatus(path, cfg), cfg.GroupMode, cfg.DefaultAgent, w.modelLabel(cfg, key+"model"))
			if len(config.EffortLevels(cfg.DefaultAgent)) > 0 {
				fmt.Printf(" · 思考强度 %s", w.modelLabel(cfg, key+"effort"))
			}
			fmt.Println("\n管理员   ", managementAdmins(cfg))
			db := filepath.Join(cfg.DataDir, "bot.db")
			if info, err := os.Lstat(db); err == nil && info.Mode().IsRegular() {
				if count, err := store.ReadEnabledGroupCount(db); err == nil {
					fmt.Printf("群聊      已启用 %d 个群\n", count)
				}
			}
		}
		fmt.Print(`
  1 启动或首次安装    2 停止              3 重启
  4 机器人与凭据      5 管理员与配对      6 Agent、模型和思考强度
  7 权限和项目目录    8 企微工具授权      9 本机自检
 10 登录自启         11 连接与错误摘要   12 近 7 天统计
 13 扫描本机项目      0 退出
输入序号，回车刷新。 `)
		choice, e := w.line()
		if e != nil || choice == "0" || choice == "q" {
			return 0
		}
		w.saved = false
		w.section = ""
		switch choice {
		case "":
			continue
		case "1", "2", "3":
			e = w.power(path, choice, state, run)
		case "9":
			e = run("check", state)
			if e == nil {
				fmt.Fprint(w.out, "输入 smoke 继续执行端到端冒烟自检（防互踢验连接与默认引擎最小推理），回车返回管理中心。 ")
				sub, subErr := w.line()
				if subErr != nil {
					return 0
				}
				if strings.EqualFold(sub, "smoke") || strings.EqualFold(sub, "s") {
					e = run("smoke", state)
				}
			}
		case "10", "12", "13":
			e = run(map[string]string{"10": "autostart", "12": "stats", "13": "projects"}[choice], state)
		case "4", "5":
			e = w.botMenu(path, choice)
		case "8":
			e = w.settings(path, "wecom", nil)
		case "6", "7":
			w.section = map[string]string{"6": "agent", "7": "access"}[choice]
			e = w.settings(path, "configure", nil)
		case "11":
			if cfg == nil {
				fmt.Println("请先选 9 核对配置。")
			} else {
				fmt.Println(recentDiagnostics(cfg))
			}
		default:
			fmt.Println("请输入 0 到 13 的序号。")
		}
		if e == nil && w.saved {
			e = w.afterSave(path, state, run)
		}
		if e != nil {
			fmt.Println("操作未完成。", e)
		}
	}
}

func managerScript(ctx context.Context, win string, psArgs []string, mac string, shArgs ...string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		ps := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		return exec.CommandContext(ctx, ps, append([]string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", filepath.Join("scripts", win)}, psArgs...)...)
	}
	return exec.CommandContext(ctx, "/bin/sh", append([]string{mac}, shArgs...)...)
}

const loginEnabled = "本目录已启用"

func loginTaskState() string {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	out, e := managerScript(ctx, "manage.ps1", []string{"-Action", "Inspect"}, "manage.command", "--inspect").Output()
	if e == nil {
		switch strings.TrimSpace(string(out)) {
		case "owned":
			return loginEnabled
		case "off":
			return "未启用"
		case "foreign":
			return "同名任务属于其他安装"
		}
	}
	return "未确认"
}

func runManagerAction(exe, path, action, state string) error {
	ctx := context.Background()
	var cmd *exec.Cmd
	switch action {
	case "check", "stats", "projects":
		cmd = exec.Command(exe, action, "-config", path)
	case "smoke":
		cmd = exec.Command(exe, "check", "-smoke", "-config", path)
	case "autostart":
		cmd = managerScript(ctx, "manage.ps1", []string{"-Action", "Autostart", "-NoPause"}, "autostart.command", "--no-pause")
	case "stop":
		cmd = managerScript(ctx, "stop.ps1", []string{"-ConfigPath", path, "-NoPause"}, "scripts/stop.sh", "--config", path)
	case "start":
		if state == loginEnabled {
			fmt.Println("正在启动本目录的后台任务。需要前台配对时，请停止后台实例并双击 start 入口。")
			cmd = managerScript(ctx, "manage.ps1", []string{"-Action", "Resume"}, "manage.command", "--resume")
		} else {
			fmt.Println("前台启动，请保持窗口打开。按 Ctrl+C 停止前台程序并返回管理中心。")
			cmd = managerScript(ctx, "run.ps1", []string{"-ConfigPath", path, "-InteractiveStart", "-NoPause"}, "start.command", "--no-pause")
		}
	default:
		return errors.New("未知管理操作")
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if action == "start" && state != loginEnabled {
		// The foreground child shares the console and handles Ctrl+C itself.
		// Keep the manager alive only while waiting for this child.
		interrupt := make(chan os.Signal, 1)
		signal.Notify(interrupt, os.Interrupt)
		defer signal.Stop(interrupt)
		err := cmd.Run()
		select {
		case <-interrupt:
			fmt.Println("已返回管理中心，请核对当前运行状态。")
			return nil
		default:
			return err
		}
	}
	if err := cmd.Run(); err != nil {
		return err
	}
	if action == "start" {
		showStartup(path)
	}
	return nil
}
