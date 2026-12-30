package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/bot"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/buildinfo"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/observability"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

const version = buildinfo.Version

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "run":
			os.Exit(cmdRun(os.Args[2:]))
		case "check":
			os.Exit(cmdCheck(os.Args[2:]))
		case "setup":
			os.Exit(cmdSetup(os.Args[2:]))
		case "configure", "config":
			os.Exit(cmdSettings(os.Args[1:], os.Stdin, os.Stdout))
		case "bots":
			os.Exit(cmdBots(os.Args[2:], os.Stdin, os.Stdout))
		case "manage":
			os.Exit(cmdManage(os.Args[2:]))
		case "projects":
			os.Exit(cmdProjects(os.Args[2:], os.Stdout))
		case "skills":
			os.Exit(cmdSkills(os.Args[2:], os.Stdout))
		case "stats":
			os.Exit(cmdStats(os.Args[2:]))
		case "init-config":
			os.Exit(cmdInitConfig(os.Args[2:]))
		case "version", "-v", "--version":
			fmt.Printf("wecom-agent-dock %s\n", version)
			return
		case "help", "-h", "--help":
			printUsage()
			return
		}
	}
	os.Exit(cmdRun(os.Args[1:]))
}

func printUsage() {
	fmt.Println(`WeCom Agent Dock (wecom-agent-dock) - Go gateway for Codex / Claude Code / OpenCode

Usage:
  wecom-agent-dock setup [-config config.yaml]      Detect agents and configure a new installation
  wecom-agent-dock configure [-config config.yaml]  Edit an existing installation interactively
  wecom-agent-dock manage                           Open the local management menu beside the executable
  wecom-agent-dock bots [-config config.yaml]       Manage bots, local credentials, admins and pairing
  wecom-agent-dock config show [-config config.yaml]
  wecom-agent-dock config set [-config config.yaml] <key> <value>
  wecom-agent-dock projects [-config config.yaml]   Refresh and list local project aliases and Git remotes
  wecom-agent-dock [run] [-config config.yaml]      Start the WeCom WebSocket bot
  wecom-agent-dock check [-config config.yaml]      Verify config, SQLite, git, and agent CLIs
  wecom-agent-dock skills [-config config.yaml] [-pack actions.yaml]... [-inspect name] [-env name]
                                                   Check local skill policy without running tools
  wecom-agent-dock stats [-config config.yaml]      Show recent usage, latency, tokens, and feedback
  wecom-agent-dock init-config [-out config.yaml]   Create a starter config.yaml
  wecom-agent-dock version                          Print version`)
}

func cmdBots(args []string, input io.Reader, out io.Writer) int {
	fs := flag.NewFlagSet("bots", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // Never echo a credential accidentally supplied as a flag.
	path := fs.String("config", defaultConfigPath(), "config file")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		fmt.Fprintln(out, "用法  bots [-config config.yaml]。请在本机交互输入凭据。")
		return 2
	}
	w := setupWizard{in: bufio.NewScanner(input), out: out}
	w.secret = w.hiddenLine
	if err := w.manageBots(*path); err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	return 0
}

func cmdRun(args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config.yaml")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "加载配置失败: %v\n首次使用请运行 wecom-agent-dock setup。已有安装请核对 -config 指向的配置。\n", err)
		return 1
	}
	if err := cfg.ValidateForRun(); err != nil {
		fmt.Fprintf(os.Stderr, "配置校验失败: %v\n", err)
		return 1
	}

	closeInstance, err := setupInstanceLogging(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	defer closeInstance()

	dbPath := filepath.Join(cfg.DataDir, "bot.db")
	st, err := store.Open(dbPath)
	if err != nil {
		slog.Error("open sqlite failed", "path", dbPath, "err", err)
		return 1
	}
	defer st.Close()

	if recovered, err := st.RecoverAbortedRuns(); err != nil {
		slog.Error("cannot reconcile interrupted requests", "err", err)
		return 1
	} else if recovered > 0 {
		slog.Warn("recovered stale running audit logs from previous exit", "count", recovered)
	}

	wsMgr := workspace.NewManager(cfg.DataDir, cfg.AdminDisplayName)
	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{
		MaxSessions: cfg.Concurrency.MaxWarmSessions,
		IdleTTL:     time.Duration(cfg.Concurrency.WarmIdleMinutes) * time.Minute,
	})
	defer eng.Close()

	b, err := bot.New(cfg, st, wsMgr, eng)
	if err != nil {
		slog.Error("init bot failed", "err", err)
		return 1
	}
	b.SetConfigPath(*cfgPath)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Printf("本机配置已加载，正在连接 %d 个企微机器人。请等待各机器人订阅成功。\n", len(cfg.Bots))
	if err := b.Start(ctx); err != nil {
		slog.Error("start bot failed", "err", err)
		return 1
	}

	var healthSrv *observability.HealthServer
	if cfg.Observability.HealthAddr != "" {
		hs, herr := observability.StartHealthServer(cfg.Observability.HealthAddr, b.Healthy, func() map[string]any {
			snap := b.StatusSnapshot()
			snap["version"] = version
			snap["instance"] = instanceID(*cfgPath, cfg.DataDir)
			return snap
		})
		if herr != nil {
			slog.Warn("health server unavailable (continuing without it)", "addr", cfg.Observability.HealthAddr, "err", herr)
		} else {
			healthSrv = hs
			defer healthSrv.Close()
			slog.Info("local health endpoint listening", "url", "http://"+hs.Addr()+"/status")
		}
	}

	slog.Info("wecom-agent-dock started",
		"version", version,
		"data_dir", cfg.DataDir,
		"bots", len(cfg.Bots),
		"default_agent", cfg.DefaultAgent,
		"max_concurrency", cfg.Concurrency.MaxGlobal,
		"max_warm_sessions", cfg.Concurrency.MaxWarmSessions,
	)

	<-ctx.Done()
	slog.Info("shutting down wecom-agent-dock...")
	b.Stop()
	slog.Info("wecom-agent-dock stopped cleanly")
	return 0
}

func cmdCheck(args []string) int {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config.yaml")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	fmt.Printf("wecom-agent-dock %s 环境自检\n", version)
	fmt.Println(strings.Repeat("-", 56))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Printf("[FAIL] 配置文件读取失败 (%s): %v\n", *cfgPath, err)
		return 1
	}
	if err := cfg.ValidateForRun(); err != nil {
		fmt.Printf("[FAIL] 配置校验失败 (%s): %v\n", *cfgPath, err)
		return 1
	}
	fmt.Printf("[OK]   配置文件 (%s): %d 个机器人, 默认引擎=%s, 最大并发=%d, 热会话池=%d\n",
		*cfgPath, len(cfg.Bots), cfg.DefaultAgent, cfg.Concurrency.MaxGlobal, cfg.Concurrency.MaxWarmSessions)

	dbPath := filepath.Join(cfg.DataDir, "bot.db")
	st, err := store.Open(dbPath)
	if err != nil {
		fmt.Printf("[FAIL] SQLite 打开失败 (%s): %v\n", dbPath, err)
		return 1
	}
	paired, pairErr := pairedIDs(st)
	_ = st.Close()
	if pairErr != nil {
		fmt.Println("[FAIL]", pairErr)
		return 1
	}
	checkAdmission(os.Stdout, cfg, paired)
	fmt.Printf("[OK]   SQLite 状态库就绪: %s\n", dbPath)

	if cfg.ProjectRoot != "" {
		if info, err := os.Stat(cfg.ProjectRoot); err == nil && info.IsDir() {
			fmt.Printf("[OK]   项目根目录: %s\n", cfg.ProjectRoot)
		} else {
			fmt.Printf("[WARN] 项目根目录不存在: %s\n", cfg.ProjectRoot)
		}
	}
	for alias, p := range cfg.Repos {
		isGit := workspace.IsGitRepo(context.Background(), p)
		tag := "dir"
		if isGit {
			tag = "git"
		}
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			fmt.Printf("[OK]   仓库别名 %-16s -> %s (%s)\n", alias, p, tag)
		} else {
			fmt.Printf("[WARN] 仓库别名 %-16s -> %s (目录不存在)\n", alias, p)
		}
	}

	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{MaxSessions: 0})
	defer eng.Close()
	if err := eng.ValidateGroupDefaults(cfg); err != nil {
		fmt.Println("[FAIL]", err)
		return 1
	}
	if mode := cfg.NativeGroupMode(); mode != "" {
		fmt.Println("[WARN]", mode.Notice())
	}
	checks := eng.CheckScopes(context.Background(), cfg)
	defaults, scoped := reportAgentChecks(os.Stdout, checks, cfg.NativeGroupMode() != "")
	for _, warn := range append(agent.ScopedWarnings(cfg, scoped), agent.QueryWarnings(cfg)...) {
		fmt.Println("[WARN]", warn)
	}
	if warn := windowsCodexIsolationWarning(runtime.GOOS, cfg, scoped); warn != "" {
		fmt.Println(warn)
	}

	fmt.Println(strings.Repeat("-", 56))
	for i, bc := range cfg.Bots {
		if !defaults[bc.DefaultAgent] {
			fmt.Printf("[FAIL] 机器人 #%d 的默认引擎 %s 不满足群聊或已开放的成员私聊要求。请按上方提示检查 CLI 或修改默认引擎。\n", i+1, bc.DefaultAgent)
			return 1
		}
	}
	fmt.Printf("结果：默认引擎通过本机检查，%d/%d 个引擎可设为默认。尚未验证企微连接、模型登录和外部工具权限。\n", len(defaults), len(checks))
	return 0
}

// A wrapper may print arbitrary text, including configuration, to --version.
// Keep only a recognizable version number in the interactive report.
var cliVersion = regexp.MustCompile(`(?i)^(?:codex-cli |claude |opencode )?v?([0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5})(?:\s|$)`)

func reportAgentChecks(out io.Writer, checks []agent.ScopeChecks, native bool) (defaults, scoped map[string]bool) {
	defaults, scoped = map[string]bool{}, map[string]bool{}
	for _, c := range checks {
		name := c.Group.Name
		member := "未开放"
		if c.MemberDM != nil {
			member = c.MemberDM.Hint()
		}
		memberOK := c.MemberDM != nil && c.MemberDM.Available
		if !native && c.Group.Available || memberOK {
			scoped[name] = true
		}
		if c.ReadyForDefault() {
			defaults[name] = true
		}
		label := "[MISS]"
		if c.Group.Available || c.AdminDM.Available || memberOK {
			label = "[OK]"
		}
		release := ""
		for _, raw := range []string{c.Group.Version, c.AdminDM.Version} {
			if v := cliVersion.FindStringSubmatch(raw); v != nil {
				release = v[1]
				break
			}
		}
		fmt.Fprintf(out, "%-6s Agent %-8s %-9s 群聊 %s · 管理员私聊 %s · 成员私聊 %s\n", label, name, release, c.Group.Hint(), c.AdminDM.Hint(), member)
		if c.Group.Available && !c.AdminDM.Available {
			fmt.Fprintln(out, "[WARN] 该引擎暂不可用于管理员私聊问答，/pair、/whoami 等管理命令仍可用。")
		}
	}
	return defaults, scoped
}

func checkAdmission(out io.Writer, cfg *config.Config, paired []string) {
	if bin := cfg.Access.WeComCLI; bin != "" {
		if _, err := exec.LookPath(bin); err != nil {
			fmt.Fprintln(out, "[WARN] 找不到 wecom-cli，通讯录与扫码授权可能不可用。请在 configure 第 10 项核对运行账号和程序路径。普通问答不受影响。")
		} else {
			fmt.Fprintln(out, "[OK]   已找到 wecom-cli。管理员可私聊 /auth contact 核实登录和通讯录授权。")
		}
	}
	admins := append(slices.Clone(cfg.Admins), paired...)
	for i, bc := range cfg.Bots {
		if len(bc.AllowFrom) == 0 || slices.Contains(bc.AllowFrom, "*") {
			continue
		}
		if len(admins) == 0 {
			fmt.Fprintf(out, "[WARN] 机器人 #%d 已限制 allow_from。请确保首次配对的 UserID 在其中。\n", i+1)
			continue
		}
		if slices.ContainsFunc(admins, func(id string) bool { return !slices.Contains(bc.AllowFrom, strings.TrimSpace(id)) }) {
			fmt.Fprintf(out, "[WARN] 机器人 #%d 的 allow_from 未包含全部管理员。如需管理此机器人，请在本机核对准入名单及管理员 UserID，修改后重启。\n", i+1)
		}
	}
}

func cmdStats(args []string) int {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config.yaml")
	days := fs.Int("days", 7, "days to aggregate")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	explicitConfig := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			explicitConfig = true
		}
	})
	envConfigSet := os.Getenv("WECOM_AGENT_DOCK_CONFIG") != ""

	cfg, err := loadStatsConfig(*cfgPath, explicitConfig, envConfigSet)
	if err != nil {
		fmt.Fprintf(os.Stderr, "加载配置失败 (%s): %v\n", *cfgPath, err)
		return 1
	}
	dbPath := filepath.Join(cfg.DataDir, "bot.db")
	st, err := store.Open(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开状态库失败 (%s): %v\n", dbPath, err)
		return 1
	}
	defer st.Close()

	sum, err := st.QueryStats(time.Now().AddDate(0, 0, -*days))
	if err != nil {
		fmt.Fprintf(os.Stderr, "查询统计失败: %v\n", err)
		return 1
	}
	rate := 0.0
	if sum.TotalRequests > 0 {
		rate = float64(sum.SuccessCount) * 100 / float64(sum.TotalRequests)
	}
	fmt.Printf("近 %d 天统计 (%s)\n", *days, dbPath)
	fmt.Printf("  排查总数: %d (成功 %d / 失败 %d / 超时 %d, 成功率 %.1f%%)\n", sum.TotalRequests, sum.SuccessCount, sum.ErrorCount, sum.TimeoutCount, rate)
	fmt.Printf("  耗时分布: 平均 %.1f 秒 / P50 %.1f 秒 / P95 %.1f 秒\n",
		float64(sum.AvgDurationMS)/1000.0, float64(sum.P50DurationMS)/1000.0, float64(sum.P95DurationMS)/1000.0)
	fmt.Printf("  Token:    输入 %d / 输出 %d\n", sum.InputTokens, sum.OutputTokens)
	fmt.Printf("  活跃范围: %d 个群 / %d 位成员\n", sum.ActiveGroups, sum.ActiveUsers)
	fmt.Printf("  质量反馈: 👍 %d / 👎 %d\n", sum.Likes, sum.Dislikes)
	if len(sum.ByAgent) > 0 {
		fmt.Println("  按引擎明细:")
		for _, a := range sum.ByAgent {
			aRate := 0.0
			if a.TotalRequests > 0 {
				aRate = float64(a.SuccessCount) * 100 / float64(a.TotalRequests)
			}
			fmt.Printf("    %-10s %d 次 (成功率 %.0f%%, 超时 %d) 均 %.1fs / P50 %.1fs / P95 %.1fs\n",
				a.Agent, a.TotalRequests, aRate, a.TimeoutCount,
				float64(a.AvgDurationMS)/1000.0, float64(a.P50DurationMS)/1000.0, float64(a.P95DurationMS)/1000.0)
		}
	}
	return 0
}

func cmdInitConfig(args []string) int {
	fs := flag.NewFlagSet("init-config", flag.ContinueOnError)
	outPath := fs.String("out", "config.yaml", "destination file path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if _, err := os.Stat(*outPath); err == nil {
		fmt.Fprintf(os.Stderr, "文件 %s 已存在，为防止覆盖已中止。\n", *outPath)
		return 1
	}
	raw, err := os.ReadFile("config.example.yaml")
	if os.IsNotExist(err) {
		if exe, e := os.Executable(); e == nil {
			raw, err = os.ReadFile(filepath.Join(filepath.Dir(exe), "config.example.yaml"))
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "未找到 config.example.yaml: %v\n", err)
		return 1
	}
	f, err := os.OpenFile(*outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_, err = f.Write(raw)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "写入 %s 失败: %v\n", *outPath, err)
		return 1
	}
	fmt.Printf("已生成 %s，请填入新申请的企微智能机器人 bot_id 和 bot_secret 后运行 wecom-agent-dock。\n", *outPath)
	return 0
}

func defaultConfigPath() string {
	if p := os.Getenv("WECOM_AGENT_DOCK_CONFIG"); p != "" {
		return p
	}
	return "config.yaml"
}

func loadStatsConfig(cfgPath string, explicitConfig, envConfigSet bool) (*config.Config, error) {
	loaded, err := config.Load(cfgPath)
	if err == nil {
		return loaded, nil
	}
	if explicitConfig || envConfigSet {
		return nil, err
	}
	if _, statErr := os.Stat(cfgPath); !os.IsNotExist(statErr) {
		return nil, err
	}
	return config.DefaultConfig(), nil
}

func windowsCodexIsolationWarning(goos string, cfg *config.Config, available map[string]bool) string {
	if goos != "windows" || cfg.NativeGroupMode() != "" && cfg.DMPolicy == config.DefaultDMPolicy {
		return ""
	}
	usesCodex := available["codex"]
	if !usesCodex && cfg != nil {
		for _, bc := range cfg.Bots {
			if config.NormalizeAgent(bc.DefaultAgent) == "codex" {
				usesCodex = true
				break
			}
		}
	}
	if !usesCodex {
		return ""
	}
	return "[WARN] Windows 下 Codex 受限模式无系统级 deny-read 隔离（仅 unelevated sandbox），敏感路径读取隔离弱于非 Windows 环境。"
}

func setupInstanceLogging(cfg *config.Config) (func(), error) {
	// Opening the log can recover a staged rotation. Only the instance owner
	// may touch those files, including during startup and shutdown.
	instLock, err := observability.AcquireInstanceLock(filepath.Join(cfg.DataDir, "wecom-agent-dock.lock"))
	if err != nil {
		return nil, err
	}
	level := slog.LevelInfo
	switch strings.ToLower(cfg.Logging.Level) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}

	logFile := configuredLogPath(cfg)
	writers := []io.Writer{os.Stdout}

	var rot *observability.RotatingFileWriter
	if w, err := observability.NewRotatingFileWriter(logFile, cfg.Logging.MaxSizeMB, cfg.Logging.MaxBackups); err == nil {
		rot = w
		writers = append(writers, rot)
	} else {
		fmt.Fprintf(os.Stderr, "[WARN] 无法打开日志文件 %s：%v（仅输出到标准输出）\n", logFile, err)
	}
	handler := slog.NewTextHandler(io.MultiWriter(writers...), &slog.HandlerOptions{Level: level})
	slog.SetDefault(slog.New(handler))
	return func() {
		if rot != nil {
			if err := rot.Close(); err != nil {
				fmt.Fprintln(os.Stderr, "[WARN] 日志关闭或过期备份清理失败，请检查日志目录。")
			}
		}
		instLock.Release()
	}, nil
}

func configuredLogPath(cfg *config.Config) string {
	if cfg.Logging.File != "" {
		return cfg.Logging.File
	}
	return filepath.Join(cfg.DataDir, "bot.log")
}
