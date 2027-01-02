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
	"gopkg.in/yaml.v3"
)

var groupModes = []string{"restricted", "trusted", "native", "native-full"}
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
	detect := w.detect
	if detect == nil {
		detect = detectAgents
	}
	for _, check := range detect(context.Background(), cfg) {
		switch {
		case eng.Capabilities(check.Name).RequiresNativeGroup && (cfg.NativeGroupMode() == "" || cfg.DMPolicy != config.DefaultDMPolicy):
			fmt.Fprintf(w.out, "  -  %s  设为默认引擎需要原生群和仅管理员私聊\n", check.Name)
		case cfg.NativeGroupMode() != "" && !eng.Capabilities(check.Name).SupportsNativeGroup:
			fmt.Fprintf(w.out, "  -  %s  不支持原生群\n", check.Name)
		case !check.Available:
			fmt.Fprintf(w.out, "  -  %s  %s\n", check.Name, check.Hint())
		default:
			available = append(available, check.Name)
			fmt.Fprintf(w.out, "  %d. %s  可用\n", len(available), check.Name)
		}
	}
	return available
}

func (w *setupWizard) chooseAgent(available []string, current string) (string, error) {
	if len(available) == 0 {
		return "", errors.New("未发现兼容引擎。请安装并登录与当前权限兼容的 CLI，加入 PATH 后重试。")
	}
	if current == "" {
		return w.choose("默认 Agent", available)
	}
	if slices.Contains(available, current) {
		return w.chooseDefault("默认 Agent", available, current)
	}
	fmt.Fprintf(w.out, "当前默认 Agent %s 不可用。请选择可用引擎，或回车返回菜单，不切换引擎。\n", current)
	const back = "返回菜单"
	choice, err := w.chooseDefault("默认 Agent", append(available, back), back)
	if choice == back {
		return "", nil
	}
	return choice, err
}

// Only a profile in use needs a CLI probe. An inactive adapter can be
// configured ahead of installing its binary. Never print CLI output.
func (w *setupWizard) checkProfile(cfg *config.Config, name string) error {
	fmt.Fprintf(w.out, "复核 %s 的模型、强度和权限参数，不发起模型对话。\n", name)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var st agent.CheckStatus
	if w.detect != nil {
		for _, c := range w.detect(ctx, cfg) {
			if c.Name == name {
				st = c
				break
			}
		}
	} else {
		e := agent.NewEngine(cfg.Agents, agent.PoolOptions{})
		defer e.Close()
		st = e.CheckSelection(ctx, cfg, agent.Selection{Agent: name})
	}
	if st.Available {
		return nil
	}
	hint := "请核对 CLI 安装、版本和当前权限。"
	for _, flag := range []string{"--effort", "--model", "--config"} {
		if strings.Contains(st.Error, flag) {
			hint = "CLI 缺少 " + flag + " 参数，请升级或输入 default 清除对应覆盖。"
			break
		}
	}
	return fmt.Errorf("%s 参数检查未通过。%s", name, hint)
}

func (w *setupWizard) checkAgentSettings(prior, next *config.Config, raw []byte) error {
	// Unrelated edits must not require an installed CLI.
	if prior.GroupMode == next.GroupMode && prior.DMPolicy == next.DMPolicy && prior.DefaultAgent == next.DefaultAgent && groupDefaultsValid(next) {
		for _, name := range profileAgents {
			if name != next.DefaultAgent && !slices.ContainsFunc(next.Bots, func(b config.BotConfig) bool { return b.DefaultAgent == name }) {
				continue
			}
			old := agent.ResolveProfile(prior.Agents, name, "", "")
			p := agent.ResolveProfile(next.Agents, name, "", "")
			// Allow removing stale overrides even if a CLI was uninstalled.
			if (p.Model != "" && p.Model != old.Model) || (p.Effort != "" && p.Effort != old.Effort) {
				if err := w.checkProfile(next, name); err != nil {
					return fmt.Errorf("%w 可在 configure 选 9 调整。", err)
				}
			}
		}
		return nil
	}
	// Parse fills inherited defaults. A bot explicitly pinned to the same
	// agent as the global setting won't follow a subsequent switch.
	var literal struct{ Bots []config.BotConfig }
	if yaml.Unmarshal(raw, &literal) != nil || len(literal.Bots) != len(next.Bots) {
		return errors.New("无法核对机器人的 default_agent，请检查配置。")
	}
	available := w.availableAgents(next)
	var issues []string
	if len(available) == 0 {
		issues = append(issues, "未发现兼容引擎。请检查所需 CLI 是否已安装。")
	} else if !slices.Contains(available, next.DefaultAgent) {
		issues = append(issues, fmt.Sprintf("默认 Agent %s 不可用，请在 configure 选 1 更换默认 Agent。", next.DefaultAgent))
	}
	for i, b := range next.Bots {
		override := string(config.ExpandEnvVars([]byte(literal.Bots[i].DefaultAgent)))
		if strings.TrimSpace(override) != "" && !slices.Contains(available, b.DefaultAgent) {
			issues = append(issues, fmt.Sprintf("机器人 #%d 单独指定的 default_agent %s 不可用，更换全局默认 Agent 对它无效。", i+1, b.DefaultAgent))
		}
	}
	if len(issues) == 0 {
		return nil
	}
	return errors.New(strings.Join(issues, "\n") + "\n可在 configure 选 3 调整群权限、选 6 调整私聊策略，或选 9 清除不支持的模型和强度。")
}

func (w *setupWizard) expandSectionOnConflict() {
	if w.section != "" {
		w.section = ""
		fmt.Fprintln(w.out, "已展开完整设置菜单，请按提示序号同时调整关联项。")
	}
}

func (w *setupWizard) chooseMode(current string) (string, error) {
	fmt.Fprintln(w.out, "  1. restricted   仅使用受控工具。")
	fmt.Fprintln(w.out, "  2. trusted      受控工具和经授权的技能。")
	fmt.Fprintln(w.out, "  3. native       沿用本机 CLI 权限，可能写入。需要确认的操作可能失败。")
	fmt.Fprintln(w.out, "  4. native-full  使用本机技能和 MCP，请求跳过 CLI 支持的审批和沙箱，可写入本地和远端。")
	return w.chooseDefault("群权限", groupModes, current)
}

func (w *setupWizard) chooseRole(current string) (string, error) {
	return w.chooseDefault("默认视角（开发者 / 测试 / 产品）", setupRoles, current)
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
	fmt.Fprintln(w.out, "仅开放给指定成员时，请先在管理中心 7 → 4 添加私聊白名单，再到 7 → 3 选择 allowlist。")
	return w.chooseDefault("私聊策略", dmOptions(cfg), cfg.DMPolicy)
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
	} else if root == trialRoot {
		root = "暂不接入项目（新建独立试用目录，不影响已有绑定和手动别名）"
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
	fmt.Fprintf(w.out, "  默认 Agent    %s\n", cfg.DefaultAgent)
	w.profileSummary(cfg)
	if cfg.Access.WeComCLI != "" {
		fmt.Fprintln(w.out, "  企微工具      已配置 wecom-cli，可由管理员私聊 /auth，扫码仅在本机进行")
	} else {
		fmt.Fprintln(w.out, "  企微工具      未启用，普通问答无需配置。需要 /auth 可在管理中心选 8（或 configure 中选择 10）")
	}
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
	err := w.confirmSave(cfg, prior, false)
	if errors.Is(err, errWizardBack) {
		return errors.New("已取消，未保存配置。")
	}
	return err
}

func (w *setupWizard) confirmEdit(cfg, prior *config.Config) error {
	fmt.Fprintln(w.out, "输入 back 返回编辑，回车取消。")
	return w.confirmSave(cfg, prior, false)
}

func (w *setupWizard) confirmSave(cfg, prior *config.Config, firstSetup bool) error {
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
	// An added or replaced bot also has no prior policy. Only setup of a
	// fresh data directory may use the short confirmation for native-full.
	initialFull := firstSetup && word == string(config.NativeFull) && cfg.DMPolicy == config.DefaultDMPolicy
	if firstSetup {
		fmt.Fprintln(w.out, "输入 1 改权限与模型，2 改群偏好，3 改目录，4 改机器人和凭据。back 返回第 4 步。")
	}
	for {
		if initialFull {
			fmt.Fprint(w.out, "确认以 native-full 保存并允许群成员使用本机工具？ [y/N] ")
		} else if word != "" {
			fmt.Fprintf(w.out, "输入 %s 确认并保存，回车取消。 ", word)
		} else {
			fmt.Fprint(w.out, "确认保存？ [y/N] ")
		}
		s, err := w.line()
		if err != nil {
			return err
		}
		if firstSetup && len(s) == 1 && s[0] >= '1' && s[0] <= '4' {
			w.editStep = int(s[0] - '0')
			return errWizardBack
		}
		if word != "" && s == word || (word == "" || initialFull) && slices.Contains([]string{"y", "yes", "是", "确认"}, strings.ToLower(s)) {
			return nil
		}
		if strings.EqualFold(s, "back") {
			return errWizardBack
		}
		if slices.Contains([]string{"", "n", "no", "q", "cancel", "否", "取消"}, strings.ToLower(s)) {
			return errors.New("已取消，未保存配置。")
		}
		fmt.Fprintln(w.out, "未识别确认输入，已保留本轮设置。请按提示重新确认，回车取消。")
	}
}

// The first eight entries are also the numbered shortcuts in configure.
var settingKeys = append([]string{
	"default_agent", "default_role", "group_mode", "project_root", "sync.ttl_minutes", "dm_policy",
	"concurrency.turn_timeout_seconds", "concurrency.queue_timeout_seconds",
	"access.wecom_cli", "agents.claude.use_model_settings",
}, modelKeys...)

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
	var section string
	if action == "configure" {
		fs.StringVar(&section, "section", "", "agent, access or wecom")
	}
	if fs.Parse(args[1:]) != nil || action == "set" && fs.NArg() != 2 || action != "set" && fs.NArg() != 0 ||
		!slices.Contains([]string{"", "agent", "access", "wecom"}, section) {
		fmt.Fprintln(out, "用法  config show | config set <key> <value> | configure [-section agent|access|wecom]\n可选键  "+strings.Join(settingKeys, " / "))
		return 2
	}
	w := setupWizard{in: bufio.NewScanner(input), out: out, section: section}
	w.secret = w.hiddenLine
	if err := w.settings(*path, action, fs.Args()); err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	return 0
}

func (w *setupWizard) settingsMenu() {
	switch w.section {
	case "agent":
		fmt.Fprintln(w.out, "\nAgent 与模型  1 默认 Agent   2 模型和思考强度   3 受控 Claude 读取本机模型与认证设置")
	case "access":
		fmt.Fprintln(w.out, "\n访问权限  1 群权限   2 项目目录   3 私聊策略   4 私聊白名单（单独保存）")
	case "wecom":
		fmt.Fprintln(w.out, "\n企业微信  1 企微工具授权   2 机器人、凭据和管理员（单独保存）")
	default:
		fmt.Fprintln(w.out, "\n常用设置    1 默认 Agent   2 开发/测试/产品视角   3 群权限   4 项目目录\n高级设置    5 分支刷新间隔   6 私聊策略   7 普通执行超时   8 排队超时\n模型与企微  9 模型和思考强度   10 企微工具授权   11 机器人和管理员（单独保存）\n            12 受控 Claude 读取本机模型与认证设置   13 私聊白名单（单独保存）")
	}
	if w.section != "" {
		fmt.Fprintln(w.out, "输入 all 查看全部设置。")
	}
	fmt.Fprint(w.out, "输入序号或设置键，编辑时 back 返回，回车结束选择，q 取消。 ")
}

// Keep full configure and config set semantics independent of focused numbering.
func (w *setupWizard) settingsKey() (string, error) {
	w.settingsMenu()
	key, err := w.line()
	n, e := strconv.Atoi(key)
	if err != nil || e != nil || w.section == "" {
		return key, err
	}
	local := map[string][]string{
		"agent": {"1", "9", "12"}, "access": {"3", "4", "6", "13"}, "wecom": {"10", "11"},
	}[w.section]
	if n < 1 || n > len(local) {
		return "invalid", nil
	}
	return local[n-1], nil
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
	w.noteModelReferences(before)
	w.summary(path, prior)
	if action == "show" {
		fmt.Fprintln(w.out, "运行 configure 分项修改，或 config set <key> <value>。\n可选键  "+strings.Join(settingKeys, " / "))
		fmt.Fprintln(w.out, "模型或思考强度输入 default 取消该项覆盖。access.wecom_cli 输入 off 关闭。agents.claude.use_model_settings 可设 true 或 false。")
		return nil
	}
	changes := map[string]any{}
	next := prior
	for {
		pending := make(map[string]any)
		if action == "set" {
			pending[args[0]], err = settingValue(next, args[0], strings.TrimSpace(args[1]))
		} else if action == "wecom" {
			w.navigating = true
			value, e := w.promptWeComCLI(next.Access.WeComCLI)
			w.navigating = false
			if errors.Is(e, errWizardBack) {
				return nil
			}
			if e != nil {
				return e
			}
			if value == prior.Access.WeComCLI {
				return nil
			}
			pending["access.wecom_cli"] = value
		} else {
			key, readErr := w.settingsKey()
			if readErr != nil {
				return readErr
			}
			if key == "q" {
				return errors.New("已取消，未保存配置。")
			}
			if key == "back" && w.section != "" && len(changes) == 0 {
				return nil
			}
			if key == "all" || key == "back" {
				w.section = ""
				continue
			}

			if key == "" {
				if len(changes) > 0 {
					if err := w.checkAgentSettings(prior, next, before); err != nil {
						fmt.Fprintln(w.out, err)
						w.expandSectionOnConflict()
						fmt.Fprintln(w.out, "尚未保存，已保留本轮修改。请继续调整或输入 q 取消。")
						continue
					}
					w.reviewSettings(path, next, prior)
					if err := w.confirmEdit(next, prior); errors.Is(err, errWizardBack) {
						fmt.Fprintln(w.out, "已保留本轮修改，请继续调整。")
						continue
					} else if err != nil {
						return err
					}
				}
				break
			}
			if n, e := strconv.Atoi(key); e == nil && n > 0 && n <= 8 {
				key = settingKeys[n-1]
			}
			switch key {
			case "11", "bots", "13":
				if len(changes) > 0 {
					fmt.Fprintln(w.out, "名单、机器人和管理员需单独保存。请先回车确认当前修改，或输入 q 取消。")
					continue
				}
				if key == "13" {
					return w.editDMUsers(path, before, prior)
				}
				return w.manageBots(path)
			case "9":
				w.navigating = true
				name, e := w.chooseDefault("设置哪个 Agent 的模型", profileAgents, next.DefaultAgent)
				err = e
				if err == nil {
					pending, err = w.promptProfile(next, name)
				}
			default:
				if key == "10" {
					key = "access.wecom_cli"
				} else if key == "12" {
					key = "agents.claude.use_model_settings"
				}
				if !slices.Contains(settingKeys, key) {
					fmt.Fprintln(w.out, "未识别的设置，请输入列表中的序号或设置键。")
					continue
				}
				w.navigating = true
				pending[key], err = w.promptSetting(next, key)
			}
			w.navigating = false
			if errors.Is(err, errWizardBack) {
				continue
			}
		}
		if err != nil {
			return err
		}
		for _, key := range settingKeys {
			value, ok := pending[key]
			if !ok || action != "set" && value == currentSetting(next, key) {
				continue
			}
			changes[key] = value
			if action != "set" {
				fmt.Fprintf(w.out, "待保存  %s = %v\n", key, value)
			}
		}
		if len(changes) == 0 {
			continue
		}
		data, err := editConfigYAML(before, changes)
		if err != nil {
			return err
		}
		previous := next
		next, err = config.Parse(data)
		if err != nil {
			return errors.New("新设置未通过检查，请核对配置。")
		}
		w.noteModelReferences(data)
		if action == "set" || action == "wecom" {
			if err := w.checkAgentSettings(prior, next, before); err != nil {
				return fmt.Errorf("%w 未保存。", err)
			}
			w.reviewSettings(path, next, prior)
			if action == "wecom" {
				if err := w.confirmEdit(next, prior); errors.Is(err, errWizardBack) {
					continue
				} else if err != nil {
					return err
				}
			} else if err := w.confirm(next, prior); err != nil {
				return err
			}
			break
		}
		if previous.GroupMode != next.GroupMode || previous.DMPolicy != next.DMPolicy {
			if err := w.checkAgentSettings(prior, next, before); err != nil {
				fmt.Fprintln(w.out, err)
				w.expandSectionOnConflict()
			}
		}
	}
	if len(changes) == 0 {
		fmt.Fprintln(w.out, "未修改配置。")
		return nil
	}
	trial := changes["project_root"] == trialRoot
	if trial {
		next.ProjectRoot, err = newTrialRoot(next.DataDir)
		if err != nil {
			return err
		}
		changes["project_root"] = next.ProjectRoot
	}
	if err := editConfigFile(path, before, changes); err != nil {
		if trial {
			_ = os.Remove(next.ProjectRoot)
		}
		return err
	}
	w.saved = true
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

func (w *setupWizard) reviewSettings(path string, next, prior *config.Config) {
	fmt.Fprintln(w.out, "\n请核对修改后的设置")
	w.summary(path, next)
	if next.Agents.Claude.UseModelSettings && !prior.Agents.Claude.UseModelSettings {
		fmt.Fprintln(w.out, "启用后，受控 Claude 会在运行时读取 ~/.claude/settings.json 中允许的模型、服务地址和认证环境变量。请核实服务与账号，密钥不会写入机器人配置。")
	}
}

func settingValue(cfg *config.Config, key, s string) (any, error) {
	if slices.Contains(modelKeys, key) {
		return modelSetting(key, s)
	}
	switch key {
	case "agents.claude.use_model_settings":
		if s == "true" || s == "false" {
			return s == "true", nil
		}
		return nil, errors.New("agents.claude.use_model_settings 仅接受 true 或 false。")
	case "access.wecom_cli":
		return wecomCLISetting(s)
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
		if s == "allowlist" {
			return nil, errors.New("请先在管理中心 7 → 4 或 configure 第 13 项添加私聊白名单。")
		}
	case "sync.ttl_minutes":
		return parseTTL(s)
	case "concurrency.turn_timeout_seconds", "concurrency.queue_timeout_seconds":
		return parseTimeout(s)
	case "project_root":
		if s == trialRoot {
			return trialRoot, nil
		}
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
	case "agents.claude.use_model_settings":
		s, err := w.chooseDefault("允许受控 Claude 读取 ~/.claude/settings.json 中的模型与认证设置？", []string{"false", "true"}, strconv.FormatBool(cfg.Agents.Claude.UseModelSettings))
		return s == "true", err
	case "default_role":
		return w.chooseRole(cfg.DefaultRole)
	case "default_agent":
		available := w.availableAgents(cfg)
		if len(available) == 0 {
			fmt.Fprintln(w.out, "未发现兼容引擎。请在管理中心 7 调整群权限或私聊策略，也可安装所需 CLI 后重新检测。")
			return cfg.DefaultAgent, nil
		}
		name, err := w.chooseAgent(available, cfg.DefaultAgent)
		if name == "" && err == nil {
			return cfg.DefaultAgent, nil
		}
		return name, err
	case "group_mode":
		return w.chooseMode(cfg.GroupMode)
	case "dm_policy":
		return w.chooseDM(cfg)
	case "sync.ttl_minutes":
		return w.chooseTTL(cfg.Sync.TTLMinutes)
	case "concurrency.turn_timeout_seconds":
		return w.chooseNumber("普通执行超时（秒）", cfg.Concurrency.TurnTimeoutSeconds, parseTimeout)
	case "concurrency.queue_timeout_seconds":
		return w.chooseNumber("排队超时（秒）", cfg.Concurrency.QueueTimeoutSeconds, parseTimeout)
	case "project_root":
		return w.chooseRoot(cfg.DataDir, cfg.ProjectRoot)
	case "access.wecom_cli":
		return w.promptWeComCLI(cfg.Access.WeComCLI)
	}
	if strings.HasPrefix(key, "agents.") {
		return w.promptModelField(cfg, key)
	}
	return nil, errEditYAML
}
