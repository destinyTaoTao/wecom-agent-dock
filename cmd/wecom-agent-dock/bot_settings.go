package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"gopkg.in/yaml.v3"
)

// One confirmed operation per invocation. Keep credentials out of command
// arguments and never display the expanded configuration or administrator IDs.
func (w *setupWizard) manageBots(path string) error {
	return w.botMenu(path, "")
}

// Keep the same operation numbers in the focused and full menus.
func (w *setupWizard) botMenu(path, choice string) error {
	before, err := os.ReadFile(path)
	if err != nil {
		return errors.New("无法读取配置，首次安装请运行 setup。")
	}
	cfg, err := config.Parse(before)
	if err != nil || len(cfg.Bots) == 0 {
		return errors.New("未找到有效的机器人配置，请先用 check 核对。")
	}
	section, err := readBotSection(before, "bots")
	if err != nil || len(section.list.Content) != len(cfg.Bots) {
		return errEditYAML
	}
	fmt.Fprintf(w.out, "本机机器人管理 · %s\n所有机器人共享管理员、群模式 %s 和数据目录。静态管理员 %d 人，配对管理员单独保存。\n", path, cfg.GroupMode, len(cfg.Admins))
	for i, entry := range section.list.Content {
		label := cfg.Bots[i].Name
		if name := botField(entry, "name"); name != nil && strings.Contains(name.Value, "${") {
			label = "由环境变量指定"
		}
		fmt.Fprintf(w.out, "  #%d  %q · %s\n", i+1, label, credentialSource(entry))
	}
	if choice != "5" {
		fmt.Fprintln(w.out, "1 修改本机显示名   2 更新凭据   3 新增机器人   6 移除机器人")
	}
	if choice != "4" {
		fmt.Fprintln(w.out, "4 添加静态管理员   5 移除静态管理员")
		fmt.Fprintln(w.out, "7 查看管理员来源   8 撤销配对   9 重新开启首次配对")
	}
	fmt.Fprint(w.out, "输入操作序号，回车取消。 ")
	op, err := w.line()
	if err != nil {
		return err
	}
	if op != "" && op != "q" && (choice == "4" && !slices.Contains([]string{"1", "2", "3", "6"}, op) ||
		choice == "5" && !slices.Contains([]string{"4", "5", "7", "8", "9"}, op)) {
		return errors.New("请输入当前菜单中的序号，未修改配置。")
	}
	switch op {
	case "", "q":
		fmt.Fprintln(w.out, "未修改配置。")
		return nil
	case "4", "5":
		return w.editStaticAdmin(path, before, cfg, op == "4")
	case "7", "8", "9":
		return w.managePairing(path, op, cfg)
	case "1", "2", "3", "6":
	default:
		return errors.New("请输入 1 至 9，未修改配置。")
	}
	index := 0
	if op != "3" && len(cfg.Bots) > 1 {
		for {
			fmt.Fprint(w.out, "选择机器人编号，回车取消。 ")
			s, err := w.line()
			if err != nil || s == "" || s == "q" {
				return err
			}
			n, err := strconv.Atoi(s)
			if err == nil && n > 0 && n <= len(cfg.Bots) {
				index = n - 1
				break
			}
			fmt.Fprintln(w.out, "请输入列表中的编号。")
		}
	}
	entry := section.list.Content[index]
	switch op {
	case "1":
		field := botField(entry, "name")
		if field != nil && strings.Contains(field.Value, "${") {
			return errors.New("显示名引用了环境变量，请在运行账号下更新原变量并重启。")
		}
		name, err := w.uniqueBotName(cfg, index)
		if err != nil {
			return err
		}
		if name == cfg.Bots[index].Name {
			fmt.Fprintln(w.out, "显示名未变化。")
			return nil
		}
		if field == nil {
			entry.Content = append(entry.Content, botString("name"), botString(name))
		} else {
			field.Tag, field.Value, field.Style = "!!str", name, yaml.DoubleQuotedStyle
		}
		fmt.Fprintf(w.out, "将 #%d 的本机显示名改为 %q。请与企微实际昵称保持一致，重启后生效。\n", index+1, name)
	case "2":
		switch credentialSource(entry) {
		case "环境变量":
			return errors.New("本项引用环境变量，请核对 bots 中对应的变量，在运行账号下更新原值后重启。未写入凭据。")
		case "内联字段":
			return errors.New("请在本机配置的对应 bots 条目中修改 bot_id 和 bot_secret 并重启。也可删除两项后改用独立的 credentials_file。")
		}
		err = w.rotateBotCredentials(path, before, cfg, index)
	case "3":
		err = w.addBot(path, before, cfg, section)
	case "6":
		if len(cfg.Bots) <= 1 {
			return errors.New("至少保留一个机器人。更换身份请选更新凭据。")
		}
		section.list.Content = slices.Delete(section.list.Content, index, index+1)
		fmt.Fprintf(w.out, "仅移除 #%d 的配置条目（含内联字段），重启后停止该连接。独立凭据文件和历史记录会保留。\n", index+1)
	}
	if op == "1" || op == "6" {
		if err := w.confirm(cfg, cfg); err != nil {
			return err
		}
		err = section.save(path, before)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(w.out, "✓ 已保存。运行 check 后重启，/reload 不会更新连接。请用本机 /status 逐个核对在线状态。")
	return nil
}

func (w *setupWizard) uniqueBotName(cfg *config.Config, index int) (string, error) {
	fallback := fmt.Sprintf("bot-%d", len(cfg.Bots)+1)
	if index >= 0 {
		fallback = cfg.Bots[index].Name
	}
	for {
		name, err := w.readBotName(fallback)
		if err != nil {
			return "", err
		}
		duplicate := false
		for i, b := range cfg.Bots {
			if i != index && b.Name == name {
				duplicate = true
			}
		}
		if !duplicate {
			return name, nil
		}
		fmt.Fprintln(w.out, "该显示名已被其他机器人使用，请换一个。")
	}
}

func credentialSource(entry *yaml.Node) string {
	if file := botField(entry, "credentials_file"); file != nil && file.Value != "" {
		return "独立凭据文件"
	}
	for _, key := range []string{"bot_id", "bot_secret"} {
		if field := botField(entry, key); field != nil && strings.Contains(field.Value, "${") {
			return "环境变量"
		}
	}
	return "内联字段"
}

func (w *setupWizard) editStaticAdmin(path string, before []byte, cfg *config.Config, add bool) error {
	section, err := readBotSection(before, "admins")
	if err != nil || len(section.list.Content) != len(cfg.Admins) {
		return errEditYAML
	}
	fmt.Fprintln(w.out, "管理员对整个实例生效。请让目标用户私聊机器人发送 /whoami 获取 UserID，勿填昵称。")
	fmt.Fprintln(w.out, "若目标用户受机器人 allow_from 名单限制，请通过企微后台核对 UserID。")
	for {
		fmt.Fprint(w.out, "目标管理员 UserID，回车取消。 ")
		id, err := w.line()
		if err != nil || id == "" {
			return err
		}
		if !validAdminID(id) {
			fmt.Fprintln(w.out, "请填写单个企微 UserID，昵称、@选人或链接无法确认身份。可让本人私聊 /whoami 核对。")
			continue
		}
		matches := func(s string) bool { return strings.TrimSpace(s) == id }
		i := slices.IndexFunc(cfg.Admins, matches)
		if add {
			if i >= 0 {
				return errors.New("该用户已在静态管理员名单中，未修改。")
			}
			section.list.Content = append(section.list.Content, botString(id))
			fmt.Fprintln(w.out, "将授予该用户所有机器人的管理员权限，请核对刚才输入的 UserID。")
		} else {
			if i < 0 {
				return errors.New("该用户不在静态管理员名单中。此操作不管理配对记录。")
			}
			if section.list.Content[i].Value != id || slices.ContainsFunc(cfg.Admins[i+1:], matches) {
				return errors.New("该项由变量控制或重复配置，请直接核对 admins。")
			}
			section.list.Content = slices.Delete(section.list.Content, i, i+1)
			fmt.Fprintln(w.out, "将移除该用户的静态管理员权限。若该用户也已配对，仍有管理员权限。")
			if len(section.list.Content) == 0 {
				fmt.Fprintln(w.out, "静态名单将为空。若无配对管理员，请前台重启后在 15 分钟内私聊 /pair 完成配对。")
			}
		}
		break
	}
	fmt.Fprintln(w.out, "不改动配对记录。保存后需由现有管理员 /reload 或重启，撤权可能取消在途请求。")
	if err := w.confirm(cfg, cfg); err != nil {
		return err
	}
	if err := section.save(path, before); err != nil {
		return err
	}
	fmt.Fprintln(w.out, "✓ 静态管理员名单已保存。请先运行 check，再由现有管理员 /reload 或重启，用私聊 /whoami 核对。")
	return nil
}
