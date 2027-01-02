package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/observability"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

// A wrapper may print arbitrary text, including configuration, to --version.
// Keep only a recognizable version number in the interactive report.
var (
	cliVersion        = regexp.MustCompile(`(?i)^(?:codex-cli |claude |opencode |pi |dsh |codebuddy |zcode )?v?([0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5}(?:-rc\.[0-9]{1,5})?)(?:\s|$)`)
	gitVersionPattern = regexp.MustCompile(`(?i)\bgit version ([0-9]{1,4}\.[0-9]{1,4}(?:\.[0-9a-z._-]{1,24})?)`)
)

// Test hooks for deterministic offline verification of git, WeCom handshake,
// and isolated default-agent smoke inference.
var (
	gitBinaryName   = "git"
	wecomProbeFn    = wecom.ProbeSubscription
	agentSmokeDraft = func(ctx context.Context, eng *agent.Engine, sel agent.Selection, instructions, input string, dropEnv []string) (*agent.TurnResult, error) {
		return eng.DraftTurn(ctx, sel, instructions, input, dropEnv)
	}
)

type checkReport struct {
	Version  string              `json:"version"`
	OK       bool                `json:"ok"`
	Mode     string              `json:"mode"`
	Config   *checkConfigSummary `json:"config,omitempty"`
	SQLite   checkItemStatus     `json:"sqlite"`
	Git      checkGitStatus      `json:"git"`
	Agents   []checkAgentReport  `json:"agents,omitempty"`
	Smoke    *checkSmokeReport   `json:"smoke,omitempty"`
	Warnings []string            `json:"warnings,omitempty"`
	Errors   []string            `json:"errors,omitempty"`
}

type checkConfigSummary struct {
	BotCount        int    `json:"bot_count"`
	DefaultAgent    string `json:"default_agent"`
	GroupMode       string `json:"group_mode"`
	DMPolicy        string `json:"dm_policy"`
	MaxGlobal       int    `json:"max_global"`
	MaxWarmSessions int    `json:"max_warm_sessions"`
	HasProjectRoot  bool   `json:"has_project_root"`
	RepoAliasCount  int    `json:"repo_alias_count"`
	WeComCLIEnabled bool   `json:"wecom_cli_enabled"`
	HealthEnabled   bool   `json:"health_enabled"`
}

type checkItemStatus struct {
	Available bool `json:"available"`
}

type checkGitStatus struct {
	Available bool   `json:"available"`
	Version   string `json:"version,omitempty"`
}

type checkAgentReport struct {
	Name            string              `json:"name"`
	Version         string              `json:"version,omitempty"`
	ReadyForDefault bool                `json:"ready_for_default"`
	Group           checkSurfaceReport  `json:"group"`
	AdminDM         checkSurfaceReport  `json:"admin_dm"`
	MemberDM        *checkSurfaceReport `json:"member_dm,omitempty"`
}

type checkSurfaceReport struct {
	Available bool   `json:"available"`
	Hint      string `json:"hint"`
}

type checkSmokeReport struct {
	InstanceRunning bool              `json:"instance_running"`
	ConfigSynced    bool              `json:"config_synced,omitempty"`
	WeComSkipped    bool              `json:"wecom_skipped,omitempty"`
	WeComNote       string            `json:"wecom_note,omitempty"`
	Bots            []checkBotSmoke   `json:"bots,omitempty"`
	DefaultAgent    *checkAgentSmoke  `json:"default_agent,omitempty"`
	Agents          []checkAgentSmoke `json:"agents,omitempty"`
}

type checkBotSmoke struct {
	Index        int    `json:"index"`
	Source       string `json:"source"`
	Online       bool   `json:"online,omitempty"`
	ConfigSynced bool   `json:"config_synced,omitempty"`
	Probed       bool   `json:"probed,omitempty"`
	OK           bool   `json:"ok"`
	Summary      string `json:"summary"`
}

type checkAgentSmoke struct {
	Agent      string `json:"agent"`
	Bots       []int  `json:"bots,omitempty"`
	OK         bool   `json:"ok"`
	DurationMS int64  `json:"duration_ms"`
	Summary    string `json:"summary"`
}

func cmdCheck(args []string) int {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config.yaml")
	jsonOut := fs.Bool("json", false, "output sanitized JSON report")
	smoke := fs.Bool("smoke", false, "run anti-displacement WeCom probe and isolated default-agent minimal inference")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "用法  check [-config config.yaml] [-smoke] [-json]")
		return 2
	}

	mode := "offline"
	title := "环境自检"
	if *smoke {
		mode = "smoke"
		title = "端到端冒烟自检"
	}
	report := checkReport{
		Version: version,
		Mode:    mode,
	}

	out := io.Writer(os.Stdout)
	if *jsonOut {
		out = io.Discard
	}

	finish := func(ok bool, cfg *config.Config) int {
		report.OK = ok
		report.sanitize(cfg, *cfgPath)
		if *jsonOut {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			enc.SetEscapeHTML(false)
			_ = enc.Encode(report)
		}
		if ok {
			return 0
		}
		return 1
	}

	fmt.Fprintf(out, "wecom-agent-dock %s %s\n", version, title)
	fmt.Fprintln(out, strings.Repeat("-", 56))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(out, "[FAIL] 配置文件读取失败 (%s): %v\n", *cfgPath, err)
		fmt.Fprintln(out, "       修复建议：首次安装请运行 setup（或双击 start.cmd / start.command）；独立凭据缺失请在管理中心选 4 → 2 修复。")
		report.Errors = append(report.Errors, "配置文件读取或解析失败。首次安装请运行 setup；若独立凭据缺失请在本机管理中心选 4 → 2 修复。")
		return finish(false, nil)
	}
	if err := cfg.ValidateForRun(); err != nil {
		fmt.Fprintf(out, "[FAIL] 配置校验失败 (%s): %v\n", *cfgPath, err)
		fmt.Fprintln(out, "       修复建议：请在本机管理中心选 4 → 2（或运行 bots）核对 Bot ID / Secret，或运行 configure 检查必填项。")
		report.Errors = append(report.Errors, "配置校验未通过。请在本机管理中心选 4 → 2（或运行 bots）核对机器人凭据，或运行 configure 检查必填项。")
		return finish(false, cfg)
	}
	report.Config = &checkConfigSummary{
		BotCount:        len(cfg.Bots),
		DefaultAgent:    cfg.DefaultAgent,
		GroupMode:       cfg.GroupMode,
		DMPolicy:        cfg.DMPolicy,
		MaxGlobal:       cfg.Concurrency.MaxGlobal,
		MaxWarmSessions: cfg.Concurrency.MaxWarmSessions,
		HasProjectRoot:  cfg.ProjectRoot != "",
		RepoAliasCount:  len(cfg.Repos),
		WeComCLIEnabled: cfg.Access.WeComCLI != "",
		HealthEnabled:   cfg.Observability.HealthAddr != "",
	}
	fmt.Fprintf(out, "[OK]   配置文件 (%s): %d 个机器人, 默认引擎=%s, 最大并发=%d, 热会话池=%d\n",
		*cfgPath, len(cfg.Bots), cfg.DefaultAgent, cfg.Concurrency.MaxGlobal, cfg.Concurrency.MaxWarmSessions)

	dbPath := filepath.Join(cfg.DataDir, "bot.db")
	st, err := store.Open(dbPath)
	if err != nil {
		fmt.Fprintf(out, "[FAIL] SQLite 打开失败 (%s): %v\n", dbPath, err)
		fmt.Fprintln(out, "       修复建议：请检查 data_dir 目录读写权限与磁盘空间。")
		report.Errors = append(report.Errors, "SQLite 状态库打开失败，请检查 data_dir 目录读写权限与磁盘空间。")
		return finish(false, cfg)
	}
	paired, pairErr := pairedIDs(st)
	_ = st.Close()
	if pairErr != nil {
		fmt.Fprintln(out, "[FAIL]", pairErr)
		report.Errors = append(report.Errors, "配对管理员记录异常，请在本机管理中心选 5 核对或修复。")
		return finish(false, cfg)
	}
	report.SQLite.Available = true

	var admitBuf bytes.Buffer
	checkAdmission(&admitBuf, cfg, paired)
	if admitText := admitBuf.String(); admitText != "" {
		fmt.Fprint(out, admitText)
		for line := range strings.SplitSeq(strings.TrimSpace(admitText), "\n") {
			if msg, ok := strings.CutPrefix(strings.TrimSpace(line), "[WARN]"); ok {
				report.Warnings = append(report.Warnings, strings.TrimSpace(msg))
			}
		}
	}
	fmt.Fprintf(out, "[OK]   SQLite 状态库就绪: %s\n", dbPath)

	report.Git = probeGitVersion(context.Background(), gitBinaryName)
	if report.Git.Available {
		if report.Git.Version != "" {
			fmt.Fprintf(out, "[OK]   Git 工具就绪: %s\n", report.Git.Version)
		} else {
			fmt.Fprintln(out, "[OK]   Git 工具就绪")
		}
	} else {
		gitWarn := "未检测到可用的 git：不影响无分支普通问答，但无法扫描 Git 远端或绑定分支工作树。如需分支对比请安装 Git 并加入 PATH。"
		fmt.Fprintln(out, "[WARN]", gitWarn)
		report.Warnings = append(report.Warnings, gitWarn)
	}

	if cfg.ProjectRoot != "" {
		if info, err := os.Stat(cfg.ProjectRoot); err == nil && info.IsDir() {
			fmt.Fprintf(out, "[OK]   项目根目录: %s\n", cfg.ProjectRoot)
		} else {
			fmt.Fprintf(out, "[WARN] 项目根目录不存在: %s（可在管理中心 7 → 2 或 config set project_root 修正）\n", cfg.ProjectRoot)
			report.Warnings = append(report.Warnings, "项目根目录不存在，可在管理中心 7 → 2 或 config set project_root 修正。")
		}
	}
	repoAliases := make([]string, 0, len(cfg.Repos))
	for alias := range cfg.Repos {
		repoAliases = append(repoAliases, alias)
	}
	slices.Sort(repoAliases)
	missingRepos := 0
	for _, alias := range repoAliases {
		p := cfg.Repos[alias]
		isGit := workspace.IsGitRepo(context.Background(), p)
		tag := "dir"
		if isGit {
			tag = "git"
		}
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			fmt.Fprintf(out, "[OK]   仓库别名 %-16s -> %s (%s)\n", alias, p, tag)
		} else {
			fmt.Fprintf(out, "[WARN] 仓库别名 %-16s -> %s (目录不存在，请核对 config.yaml 的 repos)\n", alias, p)
			missingRepos++
		}
	}
	if missingRepos > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("存在 %d 个不存在的静态仓库目录，请核对 config.yaml 的 repos。", missingRepos))
	}

	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{MaxSessions: 0})
	defer eng.Close()
	if err := eng.ValidateGroupDefaults(cfg); err != nil {
		msg := fmt.Sprintf("%v（可在管理中心 6 → 1 更换默认引擎，或在 7 → 1 调整群权限）", err)
		fmt.Fprintln(out, "[FAIL]", msg)
		report.Errors = append(report.Errors, msg)
		return finish(false, cfg)
	}
	if modeNotice := cfg.NativeGroupMode(); modeNotice != "" {
		notice := modeNotice.Notice()
		fmt.Fprintln(out, "[WARN]", notice)
		report.Warnings = append(report.Warnings, notice)
	}
	checks := eng.CheckScopes(context.Background(), cfg)
	defaults, scoped := reportAgentChecks(out, checks, cfg.NativeGroupMode() != "")
	report.Agents = buildAgentReports(checks)
	for _, c := range checks {
		if c.Group.Available && !c.AdminDM.Available {
			report.Warnings = append(report.Warnings, fmt.Sprintf("引擎 %s 暂不可用于管理员私聊问答，/pair、/whoami 等管理命令仍可用。", c.Group.Name))
		}
	}
	for _, warn := range append(agent.ScopedWarnings(cfg, scoped), agent.QueryWarnings(cfg)...) {
		fmt.Fprintln(out, "[WARN]", warn)
		report.Warnings = append(report.Warnings, warn)
	}
	if warn := windowsCodexIsolationWarning(runtime.GOOS, cfg, scoped); warn != "" {
		fmt.Fprintln(out, warn)
		report.Warnings = append(report.Warnings, strings.TrimSpace(strings.TrimPrefix(warn, "[WARN]")))
	}

	offlineOK := true
	for i, bc := range cfg.Bots {
		if !defaults[bc.DefaultAgent] {
			msg := fmt.Sprintf("机器人 #%d 的默认引擎 %s 不满足群聊或已开放的成员私聊要求。请在管理中心 6 → 1（或 config set default_agent）更换默认引擎，或在 7 → 1 / 7 → 3 调整权限策略。", i+1, bc.DefaultAgent)
			if !*smoke {
				fmt.Fprintln(out, strings.Repeat("-", 56))
				fmt.Fprintln(out, "[FAIL]", msg)
				report.Errors = append(report.Errors, msg)
				return finish(false, cfg)
			}
			fmt.Fprintln(out, "[FAIL]", msg)
			report.Errors = append(report.Errors, msg)
			offlineOK = false
		}
	}

	if !*smoke {
		fmt.Fprintln(out, strings.Repeat("-", 56))
		fmt.Fprintf(out, "结果：默认引擎通过本机检查，%d/%d 个引擎可设为默认。尚未验证企微连接、模型登录和外部工具权限。\n", len(defaults), len(checks))
		fmt.Fprintln(out, "提示：端到端验证企微连接（运行中自动走回环状态防互踢）与默认引擎最小推理请运行 check -smoke；脚本验收可用 check -json。")
		return finish(true, cfg)
	}

	fmt.Fprintln(out, strings.Repeat("-", 56))
	smokeRep, smokeOK := runSmokeChecks(context.Background(), out, *cfgPath, cfg, eng, defaults)
	report.Smoke = smokeRep
	if smokeRep.WeComSkipped && smokeRep.WeComNote != "" {
		report.Warnings = append(report.Warnings, smokeRep.WeComNote)
		if len(smokeRep.Bots) == 0 {
			report.Errors = append(report.Errors, fmt.Sprintf("企微冒烟：%s", smokeRep.WeComNote))
		}
	}
	for _, b := range smokeRep.Bots {
		if !b.OK {
			report.Errors = append(report.Errors, fmt.Sprintf("企微冒烟 #%d：%s", b.Index, b.Summary))
		}
	}
	if len(smokeRep.Agents) > 0 {
		for _, a := range smokeRep.Agents {
			if !a.OK {
				report.Errors = append(report.Errors, fmt.Sprintf("模型冒烟 (%s)：%s", a.Agent, a.Summary))
			}
		}
	} else if smokeRep.DefaultAgent != nil && !smokeRep.DefaultAgent.OK {
		report.Errors = append(report.Errors, fmt.Sprintf("模型冒烟 (%s)：%s", smokeRep.DefaultAgent.Agent, smokeRep.DefaultAgent.Summary))
	}

	fmt.Fprintln(out, strings.Repeat("-", 56))
	allOK := offlineOK && smokeOK
	if allOK {
		fmt.Fprintf(out, "结果：本机环境与端到端冒烟自检全部通过（%d/%d 个引擎可设为默认）。\n", len(defaults), len(checks))
	} else {
		fmt.Fprintln(out, "结果：端到端冒烟自检未通过，请按上方提示修复后重试。")
	}
	return finish(allOK, cfg)
}

func probeGitVersion(parent context.Context, binary string) checkGitStatus {
	if strings.TrimSpace(binary) == "" {
		return checkGitStatus{}
	}
	if _, err := exec.LookPath(binary); err != nil {
		return checkGitStatus{}
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	raw, err := exec.CommandContext(ctx, binary, "--version").Output()
	if err != nil {
		return checkGitStatus{}
	}
	ver := ""
	if m := gitVersionPattern.FindSubmatch(raw); m != nil {
		ver = string(m[1])
	}
	return checkGitStatus{Available: true, Version: ver}
}

func buildAgentReports(checks []agent.ScopeChecks) []checkAgentReport {
	out := make([]checkAgentReport, 0, len(checks))
	for _, c := range checks {
		release := ""
		for _, raw := range []string{c.Group.Version, c.AdminDM.Version} {
			if v := cliVersion.FindStringSubmatch(raw); v != nil {
				release = v[1]
				break
			}
		}
		rep := checkAgentReport{
			Name:            c.Group.Name,
			Version:         release,
			ReadyForDefault: c.ReadyForDefault(),
			Group:           checkSurfaceReport{Available: c.Group.Available, Hint: c.Group.Hint()},
			AdminDM:         checkSurfaceReport{Available: c.AdminDM.Available, Hint: c.AdminDM.Hint()},
		}
		if c.MemberDM != nil {
			rep.MemberDM = &checkSurfaceReport{Available: c.MemberDM.Available, Hint: c.MemberDM.Hint()}
		}
		out = append(out, rep)
	}
	return out
}

type smokeAgentTarget struct {
	agentName string
	profile   agent.Profile
	bots      []int
}

func effectiveBotAgent(cfg *config.Config, bc config.BotConfig) string {
	if a := config.NormalizeAgent(bc.DefaultAgent); a != "" {
		return a
	}
	if cfg != nil {
		if a := config.NormalizeAgent(cfg.DefaultAgent); a != "" {
			return a
		}
	}
	return config.DefaultAgent
}

func collectSmokeAgentTargets(cfg *config.Config, eng *agent.Engine) []smokeAgentTarget {
	type key struct {
		agent, model, effort string
	}
	if cfg == nil || len(cfg.Bots) == 0 {
		name := config.DefaultAgent
		if cfg != nil && config.NormalizeAgent(cfg.DefaultAgent) != "" {
			name = config.NormalizeAgent(cfg.DefaultAgent)
		}
		return []smokeAgentTarget{{agentName: name, profile: eng.ResolveProfile(name, "", "")}}
	}
	idxByKey := make(map[key]int, len(cfg.Bots))
	var out []smokeAgentTarget
	for i, bc := range cfg.Bots {
		name := effectiveBotAgent(cfg, bc)
		prof := eng.ResolveProfile(name, "", "")
		k := key{agent: name, model: prof.Model, effort: prof.Effort}
		if idx, exists := idxByKey[k]; exists {
			out[idx].bots = append(out[idx].bots, i+1)
			continue
		}
		idxByKey[k] = len(out)
		out = append(out, smokeAgentTarget{agentName: name, profile: prof, bots: []int{i + 1}})
	}
	return out
}

func formatBotRefs(bots []int) string {
	if len(bots) == 0 {
		return "全局默认"
	}
	parts := make([]string, len(bots))
	for i, idx := range bots {
		parts[i] = "#" + strconv.Itoa(idx)
	}
	return strings.Join(parts, ", ")
}

func runSmokeChecks(ctx context.Context, out io.Writer, cfgPath string, cfg *config.Config, eng *agent.Engine, defaults map[string]bool) (*checkSmokeReport, bool) {
	smoke := &checkSmokeReport{}
	wecomOK := true

	// Anti-displacement check MUST verify loopback /status identity first, never
	// probe on port conflict/timeout, and hold an exclusive instance lock on
	// <data_dir>/wecom-agent-dock.lock throughout any offline WeCom WS probe.
	statusProbe := fetchLocalStatus(ctx, cfgPath, cfg)
	switch {
	case statusProbe.Matched:
		smoke.InstanceRunning = true
		syncState := inspectRunningConfigSync(cfgPath, cfg, statusProbe.State)
		verified := syncState.Verified() && !cfg.BotCredentialsFromEnv
		smoke.ConfigSynced = verified
		if !verified {
			smoke.WeComSkipped = true
			wecomOK = false
		}
		for i, bc := range cfg.Bots {
			online, exists := statusProbe.State.Bots[bc.Name]
			switch {
			case exists && online && verified:
				msg := "实例运行中，磁盘配置与已加载版本一致，回环 /status 确认企微长连接在线（已跳过重复握手防互踢）。"
				smoke.Bots = append(smoke.Bots, checkBotSmoke{
					Index: i + 1, Source: "running_status", Online: true, ConfigSynced: true, OK: true, Summary: msg,
				})
				fmt.Fprintf(out, "[OK]   企微冒烟 #%d: %s\n", i+1, msg)
			case exists && online && !verified:
				var msg string
				switch {
				case syncState.MissingEvidence:
					msg = "当前旧连接在线，但回环 /status 缺少已加载配置版本信息，无法确认磁盘配置或凭据已生效（未执行新握手，未验证）。"
				case syncState.CredsChanged || syncState.RestartRequired:
					msg = "当前旧连接在线，但磁盘凭据或需重启配置尚未生效（未执行新握手；请确认空闲后重启再验收）。"
				case syncState.BotsChanged:
					msg = "当前旧连接在线，但机器人列表有变更尚未重启生效（未执行新握手；请确认空闲后重启再验收）。"
				case cfg.BotCredentialsFromEnv && !syncState.ConfigChanged:
					msg = "当前连接在线。配置中有凭据来自环境变量，文件版本一致也无法核实运行实例的变量值，未重复握手。请在实例停用后运行 check -smoke 验证当前环境。"
				default:
					msg = "当前旧连接在线，但磁盘配置文件有变更尚未重载或重启生效（未执行新握手；请先发 /reload 或空闲重启后再验收）。"
				}
				smoke.Bots = append(smoke.Bots, checkBotSmoke{
					Index: i + 1, Source: "running_status", Online: true, ConfigSynced: false, OK: false, Summary: msg,
				})
				fmt.Fprintf(out, "[WARN] 企微冒烟 #%d: %s\n", i+1, msg)
				wecomOK = false
			case !exists:
				msg := "实例运行中，但机器人配置已变更尚未重启生效（未执行新握手，请确认空闲后在管理中心选 3 重启再验收）。"
				smoke.Bots = append(smoke.Bots, checkBotSmoke{
					Index: i + 1, Source: "running_status", Online: false, ConfigSynced: false, OK: false, Summary: msg,
				})
				fmt.Fprintf(out, "[FAIL] 企微冒烟 #%d: %s\n", i+1, msg)
				wecomOK = false
			default:
				msg := "实例运行中，但企微长连接当前离线。请在管理中心选 11 查看连接记录，或选 4 → 2 核对 Bot ID / Secret 后重启。"
				smoke.Bots = append(smoke.Bots, checkBotSmoke{
					Index: i + 1, Source: "running_status", Online: false, ConfigSynced: verified, OK: false, Summary: msg,
				})
				fmt.Fprintf(out, "[FAIL] 企微冒烟 #%d: %s\n", i+1, msg)
				wecomOK = false
			}
		}

	case statusProbe.InvalidAddr || statusProbe.TimedOut || statusProbe.Reachable:
		smoke.InstanceRunning = instanceLockHeld(cfg)
		smoke.WeComSkipped = true
		wecomOK = false
		var note string
		switch {
		case statusProbe.InvalidAddr:
			note = "状态端口地址无效，无法确认运行实例归属，未执行企微长连接握手（未验证）。"
		case statusProbe.TimedOut:
			note = "状态端口响应超时，无法确认运行状态与凭据归属，已跳过企微长连接握手以避免互踢（未验证）。"
		default:
			note = "状态端口返回了其他实例或旧版数据（身份冲突，无法确认归属），未执行企微长连接握手以避免互踢（未验证）。"
		}
		smoke.WeComNote = note
		fmt.Fprintf(out, "[FAIL] 企微冒烟: %s\n", note)

	default:
		func() {
			lockPath := ""
			if cfg != nil && strings.TrimSpace(cfg.DataDir) != "" {
				lockPath = filepath.Join(cfg.DataDir, "wecom-agent-dock.lock")
			}
			var probeLock *observability.InstanceLock
			var lockErr error
			if lockPath == "" {
				lockErr = errors.New("missing data_dir")
			} else {
				probeLock, lockErr = observability.AcquireInstanceLock(lockPath)
			}
			if lockErr != nil {
				smoke.InstanceRunning = true
				smoke.WeComSkipped = true
				wecomOK = false
				var note string
				if cfg != nil && cfg.Observability.HealthAddr == "" {
					note = "检测到同目录实例或并发自检持有锁（状态端口已关闭，连接状态未知），已跳过企微长连接握手以避免互踢（未验证）。"
				} else {
					note = "检测到同目录并发实例或自检持有锁，无法通过状态端口确认连接，已跳过企微长连接握手以避免互踢（未验证）。"
				}
				smoke.WeComNote = note
				fmt.Fprintf(out, "[WARN] 企微冒烟: %s\n", note)
				return
			}
			defer probeLock.Release()

			for i, bc := range cfg.Bots {
				pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				err := wecomProbeFn(pCtx, bc.WSURL, bc.BotID, bc.BotSecret)
				cancel()
				if err == nil {
					msg := "企微长连接一次性握手验权通过（已即刻安全断开）。"
					smoke.Bots = append(smoke.Bots, checkBotSmoke{
						Index: i + 1, Source: "handshake_probe", Probed: true, OK: true, Summary: msg,
					})
					fmt.Fprintf(out, "[OK]   企微冒烟 #%d: %s\n", i+1, msg)
				} else {
					msg := smokeWeComPrescription(err)
					smoke.Bots = append(smoke.Bots, checkBotSmoke{
						Index: i + 1, Source: "handshake_probe", Probed: true, OK: false, Summary: msg,
					})
					fmt.Fprintf(out, "[FAIL] 企微冒烟 #%d: %s\n", i+1, msg)
					wecomOK = false
				}
			}
		}()
	}

	targets := collectSmokeAgentTargets(cfg, eng)
	plannedCalls := 0
	planParts := make([]string, 0, len(targets))
	for _, t := range targets {
		if defaults[t.agentName] && eng.Capabilities(t.agentName).SupportsDraft {
			plannedCalls++
		}
		planParts = append(planParts, fmt.Sprintf("%s (机器人 %s)", t.agentName, formatBotRefs(t.bots)))
	}
	fmt.Fprintf(out, "[INFO] 模型冒烟计划: 生效默认引擎 %s，预计发起 %d 次隔离最小推理。\n", strings.Join(planParts, "、"), plannedCalls)

	agentOK := true
	drop := collectSmokeDropEnvVars(cfg)
	for _, t := range targets {
		refs := formatBotRefs(t.bots)
		if !defaults[t.agentName] {
			msg := fmt.Sprintf("机器人 %s 的默认引擎未通过本机 CLI 参数检查，已跳过最小推理探针。请在管理中心 6 → 1 更换引擎或修复 CLI。", refs)
			item := checkAgentSmoke{Agent: t.agentName, Bots: slices.Clone(t.bots), OK: false, Summary: msg}
			smoke.Agents = append(smoke.Agents, item)
			fmt.Fprintf(out, "[FAIL] 模型冒烟 (%s · 机器人 %s): %s\n", t.agentName, refs, msg)
			agentOK = false
			continue
		}
		if !eng.Capabilities(t.agentName).SupportsDraft {
			msg := "该引擎没有隔离的无工具模式，已跳过模型调用。请在授权的测试会话中验证。"
			smoke.Agents = append(smoke.Agents, checkAgentSmoke{Agent: t.agentName, Bots: slices.Clone(t.bots), Summary: msg})
			fmt.Fprintf(out, "[WARN] 模型冒烟 (%s · 机器人 %s) %s\n", t.agentName, refs, msg)
			agentOK = false
			continue
		}
		sel := agent.Selection{Agent: t.agentName, Model: t.profile.Model, Effort: t.profile.Effort}
		dCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		start := time.Now()
		res, err := agentSmokeDraft(dCtx, eng, sel, "连通性冒烟自检：请仅回复大写字母 OK，不要输出其他任何内容。", "OK", drop)
		durMS := max(1, time.Since(start).Milliseconds())
		timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(dCtx.Err(), context.DeadlineExceeded)
		cancel()
		if err == nil && res != nil && strings.TrimSpace(res.Answer) != "" {
			msg := fmt.Sprintf("隔离无工具最小推理通过（适用机器人 %s）。", refs)
			item := checkAgentSmoke{Agent: t.agentName, Bots: slices.Clone(t.bots), OK: true, DurationMS: durMS, Summary: msg}
			smoke.Agents = append(smoke.Agents, item)
			fmt.Fprintf(out, "[OK]   模型冒烟 (%s · 机器人 %s): %s (%dms)\n", t.agentName, refs, msg, durMS)
		} else {
			msg := smokeAgentPrescription(err, timedOut, t.profile)
			item := checkAgentSmoke{Agent: t.agentName, Bots: slices.Clone(t.bots), OK: false, DurationMS: durMS, Summary: msg}
			smoke.Agents = append(smoke.Agents, item)
			fmt.Fprintf(out, "[FAIL] 模型冒烟 (%s · 机器人 %s): %s\n", t.agentName, refs, msg)
			agentOK = false
		}
	}

	if len(smoke.Agents) > 0 {
		// Keep the legacy field tied to the configured default when tested.
		// Failures are reported by Agents and the overall result.
		smoke.DefaultAgent = &smoke.Agents[0]
		for i := range smoke.Agents {
			if cfg != nil && smoke.Agents[i].Agent == cfg.DefaultAgent {
				smoke.DefaultAgent = &smoke.Agents[i]
				break
			}
		}
	}

	return smoke, wecomOK && agentOK
}

func smokeWeComPrescription(err error) string {
	hint := wecom.ConnectionHint("reconnecting", err)
	for _, suffix := range []string{"，正在重连。", "正在重试。", "稍后重连。", "正在重连。"} {
		hint = strings.TrimSpace(strings.TrimSuffix(hint, suffix))
	}
	hint = strings.TrimRight(hint, " ，,。") + "。"
	return hint + "请在本机管理中心选 4 → 2（或运行 bots）核对「API 模式 → 使用长连接」的 Bot ID 与 Secret。"
}

func smokeAgentPrescription(err error, timedOut bool, effective agent.Profile) string {
	if timedOut {
		return "默认引擎最小推理超过 15 秒超时。请检查网络、代理、模型服务响应，或在管理中心 6 → 2 核对模型与思考强度。"
	}
	if hint := agent.FailureHintFor(err, agent.Selection{}, effective); hint != "" {
		return hint
	}
	return "隔离无工具最小推理未通过。请在运行机器核对 Agent 登录状态、模型路由与思考强度（管理中心 6 → 2；受控 Claude 可在 6 → 3 检查本机模型认证设置）。"
}

func collectSmokeDropEnvVars(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	for _, k := range cfg.TrustedDropEnvVars {
		add(k)
	}
	for _, srv := range cfg.ReadOnlyMCP {
		add(srv.BearerEnv)
	}
	return out
}

func (r *checkReport) sanitize(cfg *config.Config, cfgPath string) {
	secrets := collectConfigSensitiveTokens(cfg, cfgPath)
	clean := func(s string) string {
		s = wecom.RedactSecrets(s)
		for _, tok := range secrets {
			if tok != "" && strings.Contains(s, tok) {
				s = strings.ReplaceAll(s, tok, "[REDACTED]")
			}
		}
		return s
	}
	for i := range r.Warnings {
		r.Warnings[i] = clean(r.Warnings[i])
	}
	for i := range r.Errors {
		r.Errors[i] = clean(r.Errors[i])
	}
	for i := range r.Agents {
		r.Agents[i].Group.Hint = clean(r.Agents[i].Group.Hint)
		r.Agents[i].AdminDM.Hint = clean(r.Agents[i].AdminDM.Hint)
		if r.Agents[i].MemberDM != nil {
			r.Agents[i].MemberDM.Hint = clean(r.Agents[i].MemberDM.Hint)
		}
	}
	if r.Smoke != nil {
		r.Smoke.WeComNote = clean(r.Smoke.WeComNote)
		for i := range r.Smoke.Bots {
			r.Smoke.Bots[i].Summary = clean(r.Smoke.Bots[i].Summary)
		}
		if r.Smoke.DefaultAgent != nil {
			r.Smoke.DefaultAgent.Summary = clean(r.Smoke.DefaultAgent.Summary)
		}
		for i := range r.Smoke.Agents {
			r.Smoke.Agents[i].Summary = clean(r.Smoke.Agents[i].Summary)
		}
	}
}

func collectConfigSensitiveTokens(cfg *config.Config, cfgPath string) []string {
	var tokens []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if len(v) >= 3 && !slices.Contains(tokens, v) {
			tokens = append(tokens, v)
		}
	}
	add(cfgPath)
	if cfg == nil {
		return tokens
	}
	add(cfg.DataDir)
	add(cfg.ProjectRoot)
	for _, p := range cfg.Repos {
		add(p)
	}
	for _, id := range cfg.Admins {
		add(id)
	}
	for _, id := range cfg.AllowedDMUsers {
		add(id)
	}
	for id := range cfg.Access.Users {
		add(id)
	}
	for id, kw := range cfg.Access.LookupKeywords {
		add(id)
		add(kw)
	}
	for _, bc := range cfg.Bots {
		add(bc.BotID)
		add(bc.BotSecret)
		add(bc.CredentialsFile)
		for _, id := range bc.AllowFrom {
			if id != "*" {
				add(id)
			}
		}
	}
	for _, envMap := range []map[string]string{cfg.Agents.Codex.Env, cfg.Agents.Claude.Env, cfg.Agents.OpenCode.Env, cfg.Agents.Pi.Env, cfg.Agents.DSH.Env, cfg.Agents.WorkBuddy.Env, cfg.Agents.ZCode.Env} {
		for _, val := range envMap {
			add(val)
		}
	}
	for _, srv := range cfg.ReadOnlyMCP {
		if srv.BearerEnv != "" {
			add(os.Getenv(srv.BearerEnv))
		}
	}
	slices.SortFunc(tokens, func(a, b string) int { return len(b) - len(a) })
	return tokens
}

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
			fmt.Fprintln(out, "[WARN] 找不到 wecom-cli，通讯录与扫码授权可能不可用。请在本机管理中心选 8（或 configure 第 10 项）核对运行账号和程序路径。普通问答不受影响。")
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
			fmt.Fprintf(out, "[WARN] 机器人 #%d 已限制 allow_from。请确保首次配对的 UserID 在其中（可在管理中心 4 → 5 调整）。\n", i+1)
			continue
		}
		if slices.ContainsFunc(admins, func(id string) bool { return !slices.Contains(bc.AllowFrom, strings.TrimSpace(id)) }) {
			fmt.Fprintf(out, "[WARN] 机器人 #%d 的 allow_from 未包含全部管理员。如需管理此机器人，请在本机管理中心 4 → 5 核对准入名单及管理员 UserID，修改后重启。\n", i+1)
		}
	}
}
