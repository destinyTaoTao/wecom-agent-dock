package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

var groupModes = []string{"native-full", "native", "restricted", "trusted"}
var setupRoles = []string{"dev", "qa", "pm"}

func groupDefaultsValid(cfg *config.Config) bool {
	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{})
	defer eng.Close()
	return eng.ValidateGroupDefaults(cfg) == nil
}

func (w *setupWizard) availableAgents(cfg *config.Config) []string {
	fmt.Fprintf(w.out, "检测本机 CLI 和 %s 所需参数，不发起模型对话。\n", cfg.GroupMode)
	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{})
	defer eng.Close()
	var available []string
	for _, check := range w.detect(context.Background(), cfg) {
		switch {
		case cfg.NativeGroupMode() != "" && !eng.Capabilities(check.Name).SupportsNativeGroup:
			fmt.Fprintf(w.out, "  -  %s  不支持原生群\n", check.Name)
		case !check.Available:
			fmt.Fprintf(w.out, "  -  %s  未安装或缺少必要参数\n", check.Name)
		default:
			available = append(available, check.Name)
			fmt.Fprintf(w.out, "  %d. %s  可用\n", len(available), check.Name)
		}
	}
	return available
}

func (w *setupWizard) chooseAgent(available []string) (string, error) {
	if len(available) == 0 {
		return "", errors.New("未发现兼容引擎。请安装并登录 Codex、Claude Code 或 OpenCode v2，把命令加入 PATH 后重试。")
	}
	return w.choose("默认 Agent", available)
}

func (w *setupWizard) chooseMode() (string, error) {
	fmt.Fprintln(w.out, "  native-full  完全信任的团队。沿用本机技能和 MCP，跳过 CLI 审批和 Codex 沙箱，可写入本地和远端。")
	fmt.Fprintln(w.out, "  native       沿用本机 CLI 权限，可能写入。需要确认的操作可能失败。")
	fmt.Fprintln(w.out, "  restricted   普通团队试用。仅使用受控工具。")
	fmt.Fprintln(w.out, "  trusted      受控工具和经授权的技能。")
	return w.choose("群权限", groupModes)
}

func (w *setupWizard) chooseRole() (string, error) {
	return w.choose("默认视角（开发者 / 测试 / 产品）", setupRoles)
}

func dmOptions(cfg *config.Config) []string {
	choices := []string{"admin_only"}
	if len(cfg.AllowedDMUsers) != 0 || cfg.DMPolicy == "allowlist" {
		choices = append(choices, "allowlist")
	}
	return append(choices, "open")
}

func (w *setupWizard) chooseDM(cfg *config.Config) (string, error) {
	fmt.Fprintln(w.out, "admin_only 仅管理员，open 允许所有可见成员私聊。普通成员私聊仍受限。")
	return w.choose("私聊策略", dmOptions(cfg))
}

func parseTTL(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > int(math.MaxInt64/time.Minute) {
		return 0, errors.New("刷新间隔应为非负整数分钟，0 关闭自动刷新。")
	}
	return n, nil
}

func (w *setupWizard) chooseTTL(current int) (int, error) {
	return w.chooseNumber("分支按需刷新间隔（分钟，0 仅手动同步）", current, parseTTL)
}

func parseTimeout(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 || int64(n) > config.MaxTimeoutSec {
		return 0, errors.New("超时时间应为有效的正整数秒。")
	}
	return n, nil
}

func (w *setupWizard) chooseNumber(label string, current int, parse func(string) (int, error)) (int, error) {
	for {
		fmt.Fprintf(w.out, "%s [回车保留 %d] ", label, current)
		s, err := w.line()
		if err != nil || s == "" {
			return current, err
		}
		n, err := parse(s)
		if err == nil {
			return n, nil
		}
		fmt.Fprintln(w.out, err)
	}
}

// Show only selected policy fields. Do not dump YAML, credentials, identities,
// environment variables, MCP endpoints or command-line arguments.
func (w *setupWizard) summary(path string, cfg *config.Config) {
	root := cfg.ProjectRoot
	if root == "" {
		root = "自动发现常用开发目录"
	}
	ttl := fmt.Sprintf("每 %d 分钟按需刷新", cfg.Sync.TTLMinutes)
	if cfg.Sync.TTLMinutes == 0 {
		ttl = "仅手动 /sync"
	}
	health := cfg.Observability.HealthAddr
	if health == "" {
		health = "off"
	}
	fmt.Fprintf(w.out, "  配置文件      %s\n  数据目录      %s\n", path, cfg.DataDir)
	fmt.Fprintf(w.out, "  默认 Agent    %s · 模型 %s\n", cfg.DefaultAgent, agent.ResolveProfile(cfg.Agents, cfg.DefaultAgent, "", "").Label())
	roles := map[string]string{"dev": "开发者", "qa": "测试", "pm": "产品"}
	rawCount := 0
	if cfg.GroupAllowsOriginal() {
		rawCount = len(cfg.Access.RawRoles)
	}
	fmt.Fprintf(w.out, "  默认视角      %s · %s（仅新群）\n  群权限        %s · 允许展示业务原文的角色数 %d\n", cfg.DefaultRole, roles[cfg.DefaultRole], cfg.GroupMode, rawCount)
	fmt.Fprintf(w.out, "  私聊策略      %s · 静态管理员 %d 人 · 机器人 %d 个\n", cfg.DMPolicy, len(cfg.Admins), len(cfg.Bots))
	takeover := "关闭"
	if cfg.AdminGroupTakeover {
		takeover = "开启"
	}
	fmt.Fprintf(w.out, "  群内接管      %s · 已配对管理员以 /whoami 为准\n", takeover)
	for i, b := range cfg.Bots {
		if b.DefaultAgent != "" && b.DefaultAgent != cfg.DefaultAgent {
			fmt.Fprintf(w.out, "  机器人 #%d    单独指定 %s，不跟随全局 Agent\n", i+1, b.DefaultAgent)
		}
	}
	fmt.Fprintf(w.out, "  扫描范围      %s · 手动别名 %d 个\n  分支同步      %s\n", root, len(cfg.Repos), ttl)
	fmt.Fprintf(w.out, "  并发与超时    全局 %d · 每群 %d · 排队 %d 秒 · 普通执行 %d 秒 · /long %d 秒\n  健康检查      %s\n", cfg.Concurrency.MaxGlobal, cfg.Concurrency.MaxPerGroup, cfg.Concurrency.QueueTimeoutSeconds, cfg.Concurrency.TurnTimeoutSeconds, config.LongTurnTimeoutSec, health)
	if m := cfg.NativeGroupMode(); m != "" {
		fmt.Fprintln(w.out, "  ⚠ "+m.Notice()+" 扫描目录不限制原生工具的访问范围。")
	}
}

func (w *setupWizard) confirm(cfg, prior *config.Config) error {
	word := ""
	if mode := cfg.NativeGroupMode(); mode != "" && (prior == nil || prior.GroupMode != cfg.GroupMode) {
		fmt.Fprintln(w.out, "此设置作用于该实例全部启用的群。未限制提问名单时，群内所有成员都能以运行账号的权限调用工具。")
		if mode == config.NativeFull {
			fmt.Fprintln(w.out, "native-full 会请求跳过 CLI 审批和 Codex 沙箱。请确认信任所有可提问成员。")
		}
		word = string(mode)
	}
	if cfg.DMPolicy == "open" && (prior == nil || prior.DMPolicy != "open") {
		fmt.Fprintln(w.out, "将开放普通成员私聊，可能增加模型调用费用。")
		if word == "" {
			word = "open"
		}
	}
	if word != "" {
		fmt.Fprintf(w.out, "输入 %s 确认并保存，回车取消。 ", word)
	} else {
		fmt.Fprint(w.out, "确认保存？ [y/N] ")
	}
	s, err := w.line()
	if err != nil {
		return err
	}
	if word != "" && s == word || word == "" && slices.Contains([]string{"y", "yes", "是", "确认"}, strings.ToLower(s)) {
		return nil
	}
	return errors.New("已取消，未保存配置。")
}

var settingKeys = []string{"default_agent", "default_role", "group_mode", "project_root", "sync.ttl_minutes", "dm_policy", "concurrency.turn_timeout_seconds", "concurrency.queue_timeout_seconds"}

func cmdSettings(args []string, input io.Reader, out io.Writer) int {
	if len(args) == 0 {
		return 2
	}
	action := "configure"
	if args[0] == "config" {
		if len(args) < 2 || (args[1] != "set" && args[1] != "show") {
			fmt.Fprintln(out, "用法  config show | config set <key> <value> | configure")
			return 2
		}
		action, args = args[1], args[1:]
	}
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	path := fs.String("config", defaultConfigPath(), "config file")
	if fs.Parse(args[1:]) != nil || action == "set" && fs.NArg() != 2 || action != "set" && fs.NArg() != 0 {
		fmt.Fprintln(out, "用法  config show | config set <key> <value> | configure\n可选键  "+strings.Join(settingKeys, " / "))
		return 2
	}
	w := setupWizard{in: bufio.NewScanner(input), out: out, detect: detectAgents}
	if err := w.settings(*path, action, fs.Args()); err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	return 0
}

func (w *setupWizard) settings(path, action string, args []string) error {
	before, err := os.ReadFile(path)
	if err != nil {
		return errors.New("无法读取指定配置。新安装请先运行 setup。")
	}
	prior, err := config.Parse(before)
	if err != nil {
		return errors.New("无法解析配置。请用 check 自检。")
	}
	fmt.Fprintln(w.out, "WeCom Agent Dock · 文件设置（运行中实例以 /status 为准）")
	w.summary(path, prior)
	if action == "show" {
		fmt.Fprintln(w.out, "运行 configure 分项修改，或 config set <key> <value>。\n可选键  "+strings.Join(settingKeys, " / "))
		return nil
	}
	changes := map[string]any{}
	next := prior
	for {
		var key string
		var value any
		if action == "set" {
			key = args[0]
			value, err = settingValue(next, key, strings.TrimSpace(args[1]))
		} else {
			fmt.Fprintln(w.out, "\n常用设置    1 默认 Agent   2 开发/测试/产品视角   3 群权限   4 项目目录\n高级设置    5 分支刷新间隔   6 私聊策略   7 普通执行超时   8 排队超时")
			fmt.Fprint(w.out, "输入序号或设置键，回车结束选择，q 取消。 ")
			key, err = w.line()
			if err != nil {
				return err
			}
			if key == "q" {
				return errors.New("已取消，未保存配置。")
			}
			if key == "" {
				break
			}
			if n, e := strconv.Atoi(key); e == nil && n > 0 && n <= len(settingKeys) {
				key = settingKeys[n-1]
			}
			if !slices.Contains(settingKeys, key) {
				continue
			}
			value, err = w.promptSetting(next, key)
		}
		if err != nil {
			return err
		}
		changes[key] = value
		data, err := editConfigYAML(before, changes)
		if err != nil {
			return err
		}
		next, err = config.Parse(data)
		if err != nil {
			return errors.New("新设置未通过检查，请核对配置。")
		}
		if action == "set" {
			break
		}
		fmt.Fprintf(w.out, "待保存  %s = %v\n", key, value)
	}
	if len(changes) == 0 {
		fmt.Fprintln(w.out, "未修改配置。")
		return nil
	}
	if !groupDefaultsValid(next) {
		return errors.New("当前默认引擎不支持该群模式。请同时核对各机器人的 default_agent，未保存。")
	}
	if next.DefaultAgent != prior.DefaultAgent || next.GroupMode != prior.GroupMode || next.DMPolicy != prior.DMPolicy {
		available := w.availableAgents(next)
		for _, b := range next.Bots {
			if !slices.Contains(available, b.DefaultAgent) {
				return errors.New("该机器人选择的 CLI 不可用或不支持所选模式，未保存。")
			}
		}
	}
	fmt.Fprintln(w.out, "\n请核对修改后的设置")
	w.summary(path, next)
	if err := w.confirm(next, prior); err != nil {
		return err
	}
	if err := editConfigFile(path, before, changes); err != nil {
		return err
	}
	fmt.Fprintln(w.out, "\n✓ 已保存配置文件")
	w.summary(path, next)
	fmt.Fprintln(w.out, "请运行 check。运行中的机器人由管理员发送 /reload，并用 /status 核实。权限变更可能取消在途请求。")
	if next.DefaultRole != prior.DefaultRole {
		fmt.Fprintln(w.out, "已有群保留当前视角。在目标群发 /role default 可改为新默认值。")
	}
	if next.ProjectRoot != prior.ProjectRoot {
		fmt.Fprintln(w.out, "已有绑定保留。运行 projects 重新扫描，或重载后发送 /project scan。")
	}
	return nil
}

func settingValue(cfg *config.Config, key, s string) (any, error) {
	switch key {
	case "default_role":
		if slices.Contains(setupRoles, s) {
			return s, nil
		}
	case "default_agent":
		if name := config.NormalizeAgent(s); name != "" {
			return name, nil
		}
	case "group_mode":
		if slices.Contains(groupModes, s) {
			return s, nil
		}
	case "dm_policy":
		if slices.Contains(dmOptions(cfg), s) {
			return s, nil
		}
	case "sync.ttl_minutes":
		return parseTTL(s)
	case "concurrency.turn_timeout_seconds", "concurrency.queue_timeout_seconds":
		return parseTimeout(s)
	case "project_root":
		if s == "auto" {
			return "", nil
		}
		if root, ok := projectInput(s, cfg.DataDir); ok {
			return root, nil
		}
	}
	return nil, errors.New("不支持该设置或取值，请运行 configure 选择。未保存。")
}

func (w *setupWizard) promptSetting(cfg *config.Config, key string) (any, error) {
	switch key {
	case "default_role":
		return w.chooseRole()
	case "default_agent":
		return w.chooseAgent(w.availableAgents(cfg))
	case "group_mode":
		return w.chooseMode()
	case "dm_policy":
		return w.chooseDM(cfg)
	case "sync.ttl_minutes":
		return w.chooseTTL(cfg.Sync.TTLMinutes)
	case "concurrency.turn_timeout_seconds":
		return w.chooseNumber("普通执行超时（秒）", cfg.Concurrency.TurnTimeoutSeconds, parseTimeout)
	case "concurrency.queue_timeout_seconds":
		return w.chooseNumber("排队超时（秒）", cfg.Concurrency.QueueTimeoutSeconds, parseTimeout)
	case "project_root":
		return w.chooseRoot(cfg.DataDir)
	}
	return nil, errEditYAML
}
