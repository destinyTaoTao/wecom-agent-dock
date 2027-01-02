package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/bot"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
	"gopkg.in/yaml.v3"
)

type setupWizard struct {
	in              *bufio.Scanner
	out             io.Writer
	detect          func(context.Context, *config.Config) []agent.CheckStatus
	secret          func() (string, error)
	hasWeComCLI     bool
	modelReferences map[string]bool
	navigating      bool
	editStep        int
	section         string
	saved           bool
}

var errWizardBack = errors.New("返回上一步")

func cmdSetup(args []string) int {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	path := fs.String("config", defaultConfigPath(), "new config file (never overwritten)")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		return 2
	}
	w := setupWizard{in: bufio.NewScanner(os.Stdin), out: os.Stdout}
	w.secret = w.hiddenLine
	_, lookupErr := exec.LookPath("wecom-cli")
	w.hasWeComCLI = lookupErr == nil
	if err := w.run(*path); err != nil {
		fmt.Fprintln(os.Stderr, "初始化未完成。", err)
		return 1
	}
	return 0
}

func detectAgents(ctx context.Context, cfg *config.Config) []agent.CheckStatus {
	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{})
	defer eng.Close()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return eng.CheckForConfig(ctx, cfg)
}

func (w *setupWizard) line() (string, error) {
	if !w.in.Scan() {
		return "", errors.New("输入已结束。请在本机终端运行 setup。")
	}
	value := strings.TrimSpace(w.in.Text())
	if w.navigating && strings.EqualFold(value, "back") {
		return "", errWizardBack
	}
	return value, nil
}

func (w *setupWizard) hiddenLine() (string, error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	restore, err := hideConsoleInput(os.Stdin)
	if err != nil {
		return "", errors.New("无法隐藏凭据输入。请在交互式终端运行，或用 init-config 手动配置。")
	}
	defer fmt.Fprintln(w.out)
	defer restore()
	done := make(chan struct{})
	var line string
	go func() { line, err = w.line(); close(done) }()
	select {
	case <-ctx.Done():
		return "", errors.New("已取消。")
	case <-done:
		return line, err
	}
}

func (w *setupWizard) choose(label string, choices []string) (string, error) {
	return w.chooseDefault(label, choices, choices[0])
}

func (w *setupWizard) chooseDefault(label string, choices []string, fallback string) (string, error) {
	for {
		fmt.Fprintf(w.out, "%s  %s  [回车选 %s] ", label, strings.Join(choices, " / "), fallback)
		s, err := w.line()
		if err != nil {
			return "", err
		}
		if s == "" {
			return fallback, nil
		}
		if i, e := strconv.Atoi(s); e == nil && i > 0 && i <= len(choices) {
			return choices[i-1], nil
		}
		if value := strings.ToLower(s); slices.Contains(choices, value) {
			return value, nil
		}
		fmt.Fprintln(w.out, "请输入列表中的名称或序号。")
	}
}

// A trial installation gets its own empty, persistent working directory.
// Never pass the empty string to discovery here, since that enables auto-scan.
const trialRoot = "none"

func newTrialRoot(data string) (string, error) {
	invalid := errors.New("无法在用户主目录创建独立试用目录，请手动指定已有空目录。")
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", invalid
	}
	dir, err := os.MkdirTemp(home, "wecom-agent-trial-")
	if err != nil {
		return "", invalid
	}
	if _, ok := projectInput(dir, data); !ok || restrictSetupDir(dir) != nil {
		_ = os.Remove(dir)
		return "", invalid
	}
	return dir, nil
}

func (w *setupWizard) chooseRoot(data, current string) (string, error) {
	fmt.Fprintln(w.out, "输入 none 暂不接入项目，保存时将在用户主目录新建独立空目录，不自动扫描常用目录。")
	for {
		if current == "" {
			fmt.Fprint(w.out, "代码根目录（可拖入文件夹，回车自动扫描常用开发目录） ")
		} else {
			fmt.Fprint(w.out, "代码根目录（回车保留，输入 auto 改为自动扫描常用开发目录） ")
		}
		s, err := w.line()
		if err != nil {
			return "", err
		}
		if s == "" {
			return current, nil
		}
		if s == trialRoot {
			return trialRoot, nil
		}
		if s == "auto" {
			return "", nil
		}
		if root, ok := projectInput(s, data); ok {
			return root, nil
		}
		fmt.Fprintln(w.out, "请选择已存在的普通项目目录，避开主目录、磁盘根目录和机器人数据目录。")
	}
}

func (w *setupWizard) readBotName(fallback string) (string, error) {
	fmt.Fprintln(w.out, "请填写企微中的完整昵称，尤其要保留昵称里的空格，方便识别 @ 后的命令。")
	for {
		fmt.Fprintf(w.out, "机器人显示名 [%s] ", fallback)
		name, err := w.line()
		if err != nil {
			return "", err
		}
		if name == "" {
			name = fallback
		}
		if looksLikeBotURL(name) {
			fmt.Fprintln(w.out, "请填写机器人显示名，请勿粘贴 URL 或群机器人 Webhook。")
			continue
		}
		if name != "" && !strings.Contains(name, "${") && strings.IndexFunc(name, unicode.IsControl) < 0 {
			return name, nil
		}
		fmt.Fprintln(w.out, "请输入机器人显示名，不能含变量或控制字符。")
	}
}

func looksLikeBotURL(s string) bool {
	return strings.Contains(s, "://") || strings.Contains(strings.ToLower(s), "qyapi.weixin.qq.com/")
}

// Apply the same explicit ID syntax as /member. Names cannot identify a user.
var adminIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_.-][a-zA-Z0-9_.@-]{0,127}$`)

func validAdminID(s string) bool { return adminIDPattern.MatchString(s) }

func (w *setupWizard) credentialInput(label, current string) (string, error) {
	hint := "粘贴后回车"
	if current != "" {
		hint = "已填写，回车保留"
	}
	for {
		fmt.Fprintf(w.out, "%s（%s，输入不回显） ", label, hint)
		value, err := w.secret()
		if err != nil {
			return "", err
		}
		if value == "" && current != "" {
			return current, nil
		}
		if looksLikeBotURL(value) {
			fmt.Fprintf(w.out, "请填写企微智能机器人「API 模式 → 使用长连接」的 %s，请勿粘贴 URL 或群机器人 Webhook。\n", label)
			continue
		}
		if value != "" && !strings.Contains(value, "${") && strings.IndexFunc(value, unicode.IsSpace) < 0 && strings.IndexFunc(value, unicode.IsControl) < 0 {
			fmt.Fprintf(w.out, "已收到 %s。\n", label)
			return value, nil
		}
		fmt.Fprintf(w.out, "%s 不能为空或含有空白、变量、控制字符，请重新粘贴。\n", label)
	}
}

func projectInput(s, data string) (string, bool) {
	if len(s) > 1 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		s = s[1 : len(s)-1]
	}
	root := config.ExpandHome(s)
	if root == "" || strings.Contains(root, "${") {
		return "", false
	}
	roots := workspace.ProjectSearchRoots(root)
	if len(roots) != 1 {
		return "", false
	}
	if real, err := filepath.EvalSymlinks(data); err == nil {
		data = real
	}
	rel, err := filepath.Rel(roots[0], data)
	inverse, other := filepath.Rel(data, roots[0])
	return roots[0], (err != nil || !filepath.IsLocal(rel)) && (other != nil || !filepath.IsLocal(inverse))
}

// Never inherit another bot's paired admins or group policies on first setup.
func newSetupDir() (string, error) {
	base := config.DefaultConfig().DataDir
	if !filepath.IsAbs(base) || strings.Contains(base, "${") {
		return "", errors.New("当前用户主目录不可用。")
	}
	for n := 1; n <= 100; n++ {
		path := base
		if n > 1 {
			path = fmt.Sprintf("%s-%d", base, n)
		}
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return path, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", errors.New("已有多个数据目录，请核对原有配置。")
}

func (w *setupWizard) setupAdmin(current []string) ([]string, error) {
	for {
		if len(current) == 0 {
			fmt.Fprint(w.out, "管理员 UserID（推荐留空或输入 pair，启动后由本人私聊 /pair 配对。同名账号填 id:pair） ")
		} else {
			fmt.Fprint(w.out, "管理员 UserID（已填写，回车保留，输入 pair 改用首次配对） ")
		}
		id, err := w.line()
		if err != nil || id == "" {
			return current, err
		}
		if id == "pair" {
			return nil, nil
		}
		id = strings.TrimPrefix(id, "id:")
		if validAdminID(id) {
			return []string{id}, nil
		}
		fmt.Fprintln(w.out, "需要单个企微 UserID，昵称、@选人和链接无法确认身份。不确定时请留空配对。")
	}
}

func (w *setupWizard) retryAgentDetection(cfg *config.Config) ([]string, error) {
	fmt.Fprintln(w.out, "未发现兼容引擎。用运行机器人的账号安装并登录一个 CLI，在终端确认它能回答问题。")
	fmt.Fprintln(w.out, "  codex --version     https://learn.chatgpt.com/docs/codex/cli")
	fmt.Fprintln(w.out, "  claude --version    https://code.claude.com/docs/zh-CN/quickstart")
	fmt.Fprintln(w.out, "  opencode --version  https://opencode.ai/docs/ （需要 v2）")
	if cfg.NativeGroupMode() != "" {
		fmt.Fprintln(w.out, "  也可使用 pi、dsh、codebuddy（WorkBuddy Code）或 zcode 的命令行版。")
	}
	fmt.Fprintln(w.out, "安装后输入 retry 重新检测，back 重选群权限。若刚修改 PATH，请退出后重新打开启动入口。")
	for {
		label, options := "选择下一步", []string{"retry", "cancel"}
		if cfg.NativeGroupMode() != "" {
			label = "换用受控模式或重试当前模式"
			options = []string{"restricted", "trusted", "cancel", "retry"}
		}
		action, err := w.choose(label, options)
		if err != nil {
			return nil, err
		}
		if action == "cancel" {
			return nil, errors.New("已取消，未创建配置。")
		}
		if action != "retry" {
			cfg.GroupMode = action
		}
		if available := w.availableAgents(cfg); len(available) != 0 {
			return available, nil
		}
	}
}

// A draft lives only in memory. Going back never commits a partially read
// field, and editing a completed section jumps directly back to the review.
func (w *setupWizard) collectSetup(path string, cfg *config.Config) error {
	const (
		mode = iota
		engine
		profile
		role
		advanced
		dm
		turn
		queue
		ttl
		root
		wecomCLI
		name
		admin
		id
		secret
		review
	)
	first := []int{mode, role, root, wecomCLI, review}
	w.navigating = true
	defer func() { w.navigating = false }()
	fmt.Fprintln(w.out, "WeCom Agent Dock · 首次设置\n输入 back 返回上一项，回车保留已填内容，Ctrl+C 取消。确认前不会创建文件。")
	fmt.Fprintf(w.out, "将创建配置 %s\n数据目录 %s\n凭据文件 %s\n", path, cfg.DataDir, filepath.Join(cfg.DataDir, "secrets", "primary.yaml"))
	// Only a fresh interactive installation defaults to the host's full tools.
	cfg.GroupMode = string(config.NativeFull)
	b := config.BotConfig{Name: "main"}
	var available []string
	var agentChosen, advancedShown, editing bool
	for field := mode; ; {
		prev, next := field-1, field+1
		draft, bot := *cfg, b
		var err error
		switch field {
		case mode:
			fmt.Fprintln(w.out, "\n[1/5] 选择群权限和默认 Agent。")
			draft.GroupMode, err = w.chooseMode(cfg.GroupMode)
			if err != nil {
				break
			}
			available = w.availableAgents(&draft)
			if len(available) == 0 && draft.NativeGroupMode() != "" && draft.DMPolicy != config.DefaultDMPolicy {
				fmt.Fprintln(w.out, "没有同时支持原生群和受控私聊的引擎，可改用 admin_only 重新检测，或输入 back 重新选择群权限。")
				draft.DMPolicy, err = w.chooseDM(&draft)
				if err != nil {
					break
				}
				if draft.DMPolicy == config.DefaultDMPolicy {
					available = w.availableAgents(&draft)
				}
			}
			if len(available) == 0 {
				available, err = w.retryAgentDetection(&draft)
			}
		case engine:
			current := ""
			if agentChosen && slices.Contains(available, cfg.DefaultAgent) {
				current = cfg.DefaultAgent
			}
			draft.DefaultAgent, err = w.chooseAgent(available, current)
			if err == nil {
				agentChosen = true
			}
		case profile:
			err = w.setupProfile(&draft)
		case role:
			fmt.Fprintln(w.out, "\n[2/5] 新群偏好。视角不改变账号权限。")
			draft.DefaultRole, err = w.chooseRole(cfg.DefaultRole)
		case advanced:
			fmt.Fprintf(w.out, "私聊 %s，普通执行 %d 秒，排队 %d 秒。回车沿用，输入 edit 修改（含分支同步）。 ", cfg.DMPolicy, cfg.Concurrency.TurnTimeoutSeconds, cfg.Concurrency.QueueTimeoutSeconds)
			var value string
			value, err = w.line()
			if err == nil {
				switch strings.ToLower(value) {
				case "":
					advancedShown = false
					next = root
				case "edit":
					advancedShown = true
				default:
					fmt.Fprintln(w.out, "请按回车沿用，或输入 edit 修改。")
					continue
				}
			}
		case dm:
			draft.DMPolicy, err = w.chooseDM(cfg)
			if err == nil && draft.DMPolicy != config.DefaultDMPolicy && draft.NativeGroupMode() != "" && !slices.Contains(w.availableAgents(&draft), draft.DefaultAgent) {
				fmt.Fprintln(w.out, "该引擎不支持同时处理原生群和受控私聊。回车改用仅管理员私聊。")
				draft.DMPolicy = config.DefaultDMPolicy
				next = dm
			}
		case turn:
			draft.Concurrency.TurnTimeoutSeconds, err = w.chooseNumber("普通执行超时（秒）", cfg.Concurrency.TurnTimeoutSeconds, parseTimeout)
		case queue:
			draft.Concurrency.QueueTimeoutSeconds, err = w.chooseNumber("排队超时（秒）", cfg.Concurrency.QueueTimeoutSeconds, parseTimeout)
		case ttl:
			draft.Sync.TTLMinutes, err = w.chooseTTL(cfg.Sync.TTLMinutes)
		case root:
			if !advancedShown {
				prev = advanced
			}
			fmt.Fprintln(w.out, "\n[3/5] 选择扫描范围。未绑定项目的群可查询发现的项目，请仅选择允许共享的目录。")
			draft.ProjectRoot, err = w.chooseRoot(cfg.DataDir, cfg.ProjectRoot)
		case wecomCLI:
			fmt.Fprintln(w.out, "\n[4/5] 企微长连接机器人。请从智能机器人 API 模式复制 Bot ID 和 Secret，勿填群机器人 Webhook。")
			if w.hasWeComCLI {
				fmt.Fprintln(w.out, "检测到 wecom-cli。普通问答不需要它。启用后管理员可私聊 /auth，在本机扫码。按职务识别还需配置 access.positions。")
				current := cfg.Access.WeComCLI
				if current == "" {
					current = "off"
				}
				draft.Access.WeComCLI, err = w.chooseDefault("启用企微工具授权？", []string{"off", "wecom-cli"}, current)
				if draft.Access.WeComCLI == "off" {
					draft.Access.WeComCLI = ""
				}
			}
		case name:
			if !w.hasWeComCLI {
				prev = root
			}
			bot.Name, err = w.readBotName(b.Name)
		case admin:
			draft.Admins, err = w.setupAdmin(cfg.Admins)
		case id:
			bot.BotID, err = w.credentialInput("Bot ID", b.BotID)
			if err == nil && b.BotID != "" && bot.BotID != b.BotID {
				fmt.Fprintln(w.out, "Bot ID 已更换，请重新填写对应的 Secret。")
				bot.BotSecret = ""
			}
		case secret:
			bot.BotSecret, err = w.credentialInput("Bot Secret", b.BotSecret)
		case review:
			// Model flags were selected after discovery, and a jump to step 1
			// can retain a member DM policy chosen in a different group mode.
			p := agent.ResolveProfile(cfg.Agents, cfg.DefaultAgent, "", "")
			memberDM := cfg.NativeGroupMode() != "" && cfg.DMPolicy != config.DefaultDMPolicy
			if p.Model != "" || p.Effort != "" || memberDM {
				if issue := w.checkProfile(cfg, cfg.DefaultAgent); issue != nil {
					fmt.Fprintln(w.out, issue, "已保留本轮设置。")
					editing = true
					if memberDM {
						onlyAdmin := *cfg
						onlyAdmin.DMPolicy = config.DefaultDMPolicy
						if w.checkProfile(&onlyAdmin, cfg.DefaultAgent) == nil {
							fmt.Fprintln(w.out, "该引擎无法同时支持原生群和受控私聊。输入 admin_only 限制为管理员私聊，或输入 back 换引擎。")
							policy, e := w.chooseDM(cfg)
							if errors.Is(e, errWizardBack) {
								field = mode
								continue
							}
							if e != nil {
								return e
							}
							cfg.DMPolicy = policy
							continue
						}
					}
					fmt.Fprintln(w.out, "请调整当前模型或强度，输入 back 可改用其他引擎。")
					field = profile
					continue
				}
			}
			cfg.Bots = []config.BotConfig{b}
			if err := cfg.ValidateForRun(); err != nil {
				return errors.New("机器人配置无效，请检查 Bot ID 和 Secret。")
			}
			fmt.Fprintln(w.out, "\n[5/5] 核对设置")
			w.summary(path, cfg)
			fmt.Fprintln(w.out, "  独立凭据     "+filepath.Join(cfg.DataDir, "secrets", "primary.yaml")+"（Bot ID 和 Secret 均已填写）")
			if len(cfg.Admins) == 0 {
				fmt.Fprintln(w.out, "  首次配对      启动并连接后，由本人私聊 /pair 绑定管理员")
			}
			if cfg.DataDir != config.DefaultConfig().DataDir {
				fmt.Fprintln(w.out, "已有数据将保持原样。升级旧机器人请取消并使用其原配置。")
			}
			w.editStep = 4
			err = w.confirmSave(cfg, nil, true)
			if !errors.Is(err, errWizardBack) {
				return err
			}
			editing = true
			field = first[w.editStep-1]
			continue
		}
		if errors.Is(err, errWizardBack) {
			field = max(mode, prev)
			continue
		}
		if err != nil {
			return err
		}
		*cfg, b = draft, bot
		if editing && slices.Contains(first, next) {
			next = review
		}
		field = next
	}
}

func (w *setupWizard) run(path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return errors.New("请核对目标配置路径。")
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return errors.New("配置已存在或不可访问，未覆盖。日常查看状态与修改设置可双击 manage.cmd / manage.command，或用 config show 查看，configure 修改，check 自检。")
	}
	if parent, err := os.Stat(filepath.Dir(path)); err != nil || !parent.IsDir() {
		return errors.New("目标配置目录不存在。")
	}
	data, err := newSetupDir()
	if err != nil {
		return err
	}
	cfg := config.DefaultConfig()
	cfg.DataDir = data
	if err := w.collectSetup(path, cfg); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := w.save(ctx, path, cfg); err != nil {
		return err
	}
	fmt.Fprintln(w.out, "\n✓ 首次设置已保存，项目扫描结果见上方。")
	w.summary(path, cfg)
	fmt.Fprintln(w.out, "凭据已单独保存。config show 查看设置，configure 调整模型和权限，bots 管理机器人、凭据和管理员。check 本机自检，run 启动后验证连接和问答。")
	fmt.Fprintln(w.out, "日常查看状态与修改设置可双击 manage.cmd / manage.command。")
	if len(cfg.Admins) == 0 {
		fmt.Fprintln(w.out, "企微首次订阅成功后 15 分钟内，在私聊发送控制台给出的 /pair 六位码。配对成功后再设置登录自启。")
	}
	fmt.Fprintln(w.out, "私聊 /whoami 确认身份，再在可信群里 @机器人 发送 /init 或 /init template。")
	fmt.Fprintln(w.out, "长期运行时，先完成配对并退出前台，再双击 autostart.cmd（Windows）或 autostart.command（macOS）。")
	return nil
}

func writeNewYAML(path string, fields any) error {
	raw, err := yaml.Marshal(fields)
	if err != nil {
		return errors.New("无法生成配置")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(raw)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

func (w *setupWizard) save(ctx context.Context, path string, cfg *config.Config) (err error) {
	// Reserve a fresh private directory. Publish the config only after its
	// credentials and project index are ready. Never merge old permission data.
	if err = os.Mkdir(cfg.DataDir, 0700); err != nil {
		return err
	}
	created := []string{cfg.DataDir}
	defer func() {
		if err != nil {
			// Only remove files belonging to this setup attempt.
			for i := len(created) - 1; i >= 0; i-- {
				if e := os.Remove(created[i]); e != nil && !errors.Is(e, os.ErrNotExist) {
					err = errors.Join(err, e)
				}
			}
		}
	}()
	if err = restrictSetupDir(cfg.DataDir); err != nil {
		return err
	}
	if cfg.ProjectRoot == trialRoot {
		cfg.ProjectRoot, err = newTrialRoot(cfg.DataDir)
		if err != nil {
			return err
		}
		created = append(created, cfg.ProjectRoot)
	}
	db := filepath.Join(cfg.DataDir, "bot.db")
	f, err := os.OpenFile(db, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	created = append(created, db)
	if err = f.Close(); err != nil {
		return err
	}
	if err = indexProjects(ctx, cfg, w.out, 12); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Join(cfg.DataDir, "secrets")
	cred := filepath.Join(dir, "primary.yaml")
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	created = append(created, dir)
	b := cfg.Bots[0]
	if err = writeNewYAML(cred, map[string]string{"bot_id": b.BotID, "bot_secret": b.BotSecret}); err != nil {
		return err
	}
	created = append(created, cred)
	// Store no credential values or generated alias overrides in config.yaml.
	fields := map[string]any{
		"data_dir": cfg.DataDir, "project_root": cfg.ProjectRoot, "admins": cfg.Admins,
		"default_agent": cfg.DefaultAgent, "default_role": cfg.DefaultRole,
		"group_mode": cfg.GroupMode, "dm_policy": cfg.DMPolicy,
		"concurrency": map[string]int{
			"turn_timeout_seconds":  cfg.Concurrency.TurnTimeoutSeconds,
			"queue_timeout_seconds": cfg.Concurrency.QueueTimeoutSeconds,
		},
		"sync": map[string]int{"ttl_minutes": cfg.Sync.TTLMinutes},
		"bots": []map[string]string{{"name": b.Name, "credentials_file": cred}},
		"agents": map[string]any{
			"codex":    map[string]string{"model": cfg.Agents.Codex.Model, "effort": cfg.Agents.Codex.Effort},
			"claude":   map[string]any{"model": cfg.Agents.Claude.Model, "effort": cfg.Agents.Claude.Effort, "use_model_settings": cfg.Agents.Claude.UseModelSettings},
			"opencode": map[string]string{"model": cfg.Agents.OpenCode.Model},
		},
		"access": map[string]string{"wecom_cli": cfg.Access.WeComCLI},
	}
	if cli := cfg.Agents.NativeCLI(cfg.DefaultAgent); cli != nil && (cli.Model != "" || cli.Effort != "") {
		fields["agents"].(map[string]any)[cfg.DefaultAgent] = map[string]string{"model": cli.Model, "effort": cli.Effort}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = writeNewYAML(path, fields); err != nil {
		return err
	}
	loaded, err := config.Load(path)
	if err != nil || loaded.ValidateForRun() != nil || !groupDefaultsValid(loaded) {
		return errors.Join(errors.New("新配置未通过校验"), os.Remove(path))
	}
	return nil
}

func cmdProjects(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("projects", flag.ContinueOnError)
	path := fs.String("config", defaultConfigPath(), "config file")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		return 2
	}
	cfg, err := config.LoadPolicy(*path)
	if err == nil {
		err = indexProjects(context.Background(), cfg, out, 0)
	}
	if err != nil {
		fmt.Fprintln(out, "项目索引刷新失败。", err)
		return 1
	}
	fmt.Fprintln(out, "如机器人正在运行，管理员可在群里发送 /project scan 立即刷新内存中的项目清单。")
	return 0
}

func indexProjects(parent context.Context, cfg *config.Config, out io.Writer, limit int) error {
	st, err := store.Open(filepath.Join(cfg.DataDir, "bot.db"))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	projects, partial, err := bot.ScanProjects(ctx, cfg, st)
	if err = errors.Join(err, st.Close()); err != nil {
		return err
	}
	fmt.Fprintf(out, "已在本机索引 %d 个 Git 项目。\n", len(projects))
	if partial {
		fmt.Fprintln(out, "部分目录未扫描完成，请缩小扫描范围或手动配置 repos。")
	}
	for i, p := range projects {
		if limit > 0 && i >= limit {
			fmt.Fprintln(out, "运行 projects 查看完整清单。")
			break
		}
		fmt.Fprintf(out, "  %s  %q", p.Alias, filepath.ToSlash(p.Path))
		if p.Remote != "" {
			fmt.Fprintf(out, "  %q", p.Remote)
		}
		fmt.Fprintln(out)
	}
	return nil
}
