package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/bot"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
	"gopkg.in/yaml.v3"
)

type setupWizard struct {
	in     *bufio.Scanner
	out    io.Writer
	detect func(context.Context, *config.Config) []agent.CheckStatus
	secret func() (string, error)
}

func cmdSetup(args []string) int {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	path := fs.String("config", defaultConfigPath(), "new config file (never overwritten)")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		return 2
	}
	w := setupWizard{in: bufio.NewScanner(os.Stdin), out: os.Stdout, detect: detectAgents}
	w.secret = w.hiddenLine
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
	return strings.TrimSpace(w.in.Text()), nil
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
	for {
		fmt.Fprintf(w.out, "%s  %s  [回车选 %s] ", label, strings.Join(choices, " / "), choices[0])
		s, err := w.line()
		if err != nil {
			return "", err
		}
		if s == "" {
			return choices[0], nil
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

func (w *setupWizard) chooseRoot(data string) (string, error) {
	for {
		fmt.Fprint(w.out, "代码根目录（可拖入文件夹，回车自动扫描常用开发目录） ")
		s, err := w.line()
		if err != nil {
			return "", err
		}
		if s == "" {
			return "", nil
		}
		if root, ok := projectInput(s, data); ok {
			return root, nil
		}
		fmt.Fprintln(w.out, "请选择已存在的普通项目目录，避开主目录、磁盘根目录和机器人数据目录。")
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

func (w *setupWizard) run(path string) error {
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return errors.New("配置已存在或不可访问，未覆盖。用 config show 查看，configure 修改，check 自检。")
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
	cfg.Agents.Codex.Model, cfg.Agents.Codex.Effort = "", ""
	fmt.Fprintln(w.out, "WeCom Agent Dock · 首次设置\n[1/5] 选择群权限和默认 Agent。保存前可以取消，稍后可用 configure 修改。")
	cfg.GroupMode, err = w.chooseMode()
	if err != nil {
		return err
	}
	available := w.availableAgents(cfg)
	if len(available) == 0 && cfg.NativeGroupMode() != "" {
		fmt.Fprintln(w.out, "没有可用的原生群引擎。OpenCode v2 只支持受控模式。")
		cfg.GroupMode, err = w.choose("换用受控模式重新检测", []string{"restricted", "trusted", "cancel"})
		if err != nil || cfg.GroupMode == "cancel" {
			return errors.New("已取消，未创建配置。")
		}
		available = w.availableAgents(cfg)
	}
	cfg.DefaultAgent, err = w.chooseAgent(available)
	if err != nil {
		return err
	}
	fmt.Fprintln(w.out, "\n[2/5] 新群偏好。视角不改变账号权限。")
	cfg.DefaultRole, err = w.chooseRole()
	if err != nil {
		return err
	}
	fmt.Fprint(w.out, "私聊仅管理员，普通执行 30 分钟，排队 10 分钟。回车沿用，输入 edit 进入高级设置（含分支同步）。 ")
	extra, err := w.line()
	if err != nil {
		return err
	}
	if extra != "" {
		if !strings.EqualFold(extra, "edit") {
			return errors.New("只接受回车或 edit，未创建配置。")
		}
		cfg.DMPolicy, err = w.chooseDM(cfg)
		if err != nil {
			return err
		}
		if cfg.DMPolicy != config.DefaultDMPolicy && cfg.NativeGroupMode() != "" && !slices.Contains(w.availableAgents(cfg), cfg.DefaultAgent) {
			return errors.New("该引擎不支持同时处理原生群和受控私聊，请改选仅管理员私聊。")
		}
		cfg.Concurrency.TurnTimeoutSeconds, err = w.chooseNumber("普通执行超时（秒）", cfg.Concurrency.TurnTimeoutSeconds, parseTimeout)
		if err != nil {
			return err
		}
		cfg.Concurrency.QueueTimeoutSeconds, err = w.chooseNumber("排队超时（秒）", cfg.Concurrency.QueueTimeoutSeconds, parseTimeout)
		if err != nil {
			return err
		}
		cfg.Sync.TTLMinutes, err = w.chooseTTL(cfg.Sync.TTLMinutes)
		if err != nil {
			return err
		}
	}
	fmt.Fprintln(w.out, "\n[3/5] 选择扫描范围。未绑定项目的群可查询发现的项目，请仅选择允许共享的目录。")
	cfg.ProjectRoot, err = w.chooseRoot(data)
	if err != nil {
		return err
	}
	fmt.Fprint(w.out, "\n[4/5] 企微长连接机器人显示名 [main] ")
	name, err := w.line()
	if err != nil {
		return err
	}
	if name == "" {
		name = "main"
	}
	fmt.Fprint(w.out, "管理员 UserID（不知道就回车，启动后私聊配对） ")
	admin, err := w.line()
	if err != nil {
		return err
	}
	if strings.Contains(name+admin, "${") || strings.ContainsAny(admin, " \t,，") {
		return errors.New("请填写有效的机器人名称和单个管理员 UserID。")
	}
	if admin != "" {
		cfg.Admins = []string{admin}
	}
	fmt.Fprint(w.out, "Bot ID（隐藏输入） ")
	id, err := w.secret()
	if err != nil {
		return err
	}
	fmt.Fprint(w.out, "Bot Secret（隐藏输入） ")
	secret, err := w.secret()
	if err != nil {
		return err
	}
	cfg.Bots = []config.BotConfig{{Name: name, BotID: id, BotSecret: secret}}
	if err := cfg.ValidateForRun(); err != nil {
		return errors.New("机器人配置无效，请检查 Bot ID 和 Secret。")
	}
	fmt.Fprintln(w.out, "\n[5/5] 核对设置")
	w.summary(path, cfg)
	if data != config.DefaultConfig().DataDir {
		fmt.Fprintln(w.out, "已有数据将保持原样。升级旧机器人请取消并使用其原配置。")
	}
	if err := w.confirm(cfg, nil); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := w.save(ctx, path, cfg); err != nil {
		return err
	}
	fmt.Fprintln(w.out, "\n✓ 首次设置已保存，项目扫描结果见上方。")
	w.summary(path, cfg)
	fmt.Fprintln(w.out, "凭据已单独保存。用 config show 查看，configure 修改，check 自检，run 启动。模型登录和企微连接需启动后验证。")
	if admin == "" {
		fmt.Fprintln(w.out, "启动后 15 分钟内在企微私聊发送 /pair <code>，将 <code> 换成控制台的六位码。")
	}
	fmt.Fprintln(w.out, "私聊 /whoami 确认身份，再在可信群里 @机器人 发送 /init 或 /init template。")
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
		"sync":   map[string]int{"ttl_minutes": cfg.Sync.TTLMinutes},
		"bots":   []map[string]string{{"name": b.Name, "credentials_file": cred}},
		"agents": map[string]any{"codex": map[string]string{"model": "", "effort": ""}},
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
