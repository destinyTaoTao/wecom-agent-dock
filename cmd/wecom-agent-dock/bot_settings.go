package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// Focused menus have consecutive local numbers. The standalone bots command
// retains its original operation numbers.
func (w *setupWizard) botOperation(choice string) (string, error) {
	var ops []string
	switch choice {
	case "4":
		fmt.Fprintln(w.out, "1 修改本机显示名   2 更新凭据   3 新增机器人   4 移除机器人   5 机器人准入")
		ops = []string{"1", "2", "3", "6", "10"}
	case "5":
		fmt.Fprintln(w.out, "1 添加静态管理员   2 移除静态管理员   3 查看管理员来源   4 撤销配对   5 重新开启首次配对")
		ops = []string{"4", "5", "7", "8", "9"}
	default:
		fmt.Fprintln(w.out, "1 修改本机显示名   2 更新凭据   3 新增机器人   4 添加静态管理员   5 移除静态管理员")
		fmt.Fprintln(w.out, "6 移除机器人   7 查看管理员来源   8 撤销配对   9 重新开启首次配对   10 机器人准入")
		ops = []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10"}
	}
	for {
		fmt.Fprint(w.out, "输入操作序号，回车取消。 ")
		input, err := w.line()
		if err != nil || input == "" || input == "q" || input == "back" {
			return "", err
		}
		if n, e := strconv.Atoi(input); e == nil && n > 0 && n <= len(ops) {
			return ops[n-1], nil
		}
		fmt.Fprintf(w.out, "请输入当前菜单中的序号 1 至 %d。\n", len(ops))
	}
}

func (w *setupWizard) botMenu(path, choice string) error {
	for {
		err := w.editBot(path, choice)
		if !errors.Is(err, errWizardBack) {
			return err
		}
	}
}

func (w *setupWizard) editBot(path, choice string) error {
	before, err := os.ReadFile(path)
	if err != nil {
		return errors.New("无法读取配置，首次安装请运行 setup。")
	}
	cfg, err := config.Parse(before)
	if err != nil || len(cfg.Bots) == 0 {
		return errors.New("未找到有效的机器人配置，请先用 check 核对。")
	}
	section, err := readBotSection(before, "bots")
	if err != nil {
		return err
	}
	if len(section.list.Content) != len(cfg.Bots) {
		return errEditYAML
	}
	fmt.Fprintf(w.out, "本机机器人管理 · %s\n所有机器人共享管理员、群模式 %s 和数据目录。静态管理员 %d 人，配对管理员单独保存。\n", path, cfg.GroupMode, len(cfg.Admins))
	var missing []int
	for i, entry := range section.list.Content {
		label := cfg.Bots[i].Name
		if name := botField(entry, "name"); name != nil && strings.Contains(name.Value, "${") {
			label = "由环境变量指定"
		}
		source := credentialSource(entry)
		if file := cfg.Bots[i].CredentialsFile; file != "" && !strings.Contains(file, "${") {
			if _, e := os.Lstat(cfg.Bots[i].CredentialsPath(filepath.Dir(path))); errors.Is(e, os.ErrNotExist) {
				source += "缺失"
				missing = append(missing, i)
			}
		}
		fmt.Fprintf(w.out, "  #%d  %q · %s\n", i+1, label, source)
	}
	op, err := w.botOperation(choice)
	if err != nil {
		return err
	}
	switch op {
	case "":
		fmt.Fprintln(w.out, "未修改配置。")
		return nil
	case "4", "5":
		return w.editStaticAdmin(path, before, cfg, op == "4")
	case "7", "8", "9":
		return w.managePairing(path, op, cfg)
	}
	index := 0
	if op != "3" && len(cfg.Bots) > 1 {
		for {
			fmt.Fprint(w.out, "选择机器人编号（如 1 或 #1），回车取消。 ")
			s, err := w.line()
			if err != nil || s == "" || s == "q" {
				return err
			}
			n, err := strconv.Atoi(strings.TrimPrefix(s, "#"))
			if err == nil && n > 0 && n <= len(cfg.Bots) {
				index = n - 1
				break
			}
			fmt.Fprintln(w.out, "请输入列表中的编号。")
		}
	}
	entry := section.list.Content[index]
	switch op {
	case "10":
		return w.editBotAdmission(path, before, cfg, section, index)
	case "1":
		field := botField(entry, "name")
		if field != nil && strings.Contains(field.Value, "${") {
			return errors.New("显示名引用了环境变量，请在运行账号下更新原变量并重启。")
		}
		name, err := w.uniqueBotName(cfg, index, cfg.Bots[index].Name)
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
		pending := slices.DeleteFunc(missing, func(i int) bool { return i == index })
		if err := w.rotateBotCredentials(path, before, cfg, index, pending); err != nil {
			return err
		}
		if len(pending) > 0 {
			fmt.Fprintf(w.out, "已重建 #%d 的凭据。仍缺少 %s 的凭据。请继续在管理中心选 4 → 2，按编号逐个恢复。全部完成并通过 check 后再重启。\n", index+1, botNumbers(pending))
			return nil
		}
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
		if err := w.confirmEdit(cfg, cfg); err != nil {
			return err
		}
		err = section.save(path, before)
	}
	if err != nil {
		return err
	}
	w.saved = true
	fmt.Fprintln(w.out, "✓ 已保存。运行 check 后重启，/reload 不会更新连接。请用本机 /status 逐个核对在线状态。")
	return nil
}

func (w *setupWizard) uniqueBotName(cfg *config.Config, index int, fallback string) (string, error) {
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

// Keep only freshly entered credentials when revisiting the draft. An ID
// change invalidates the matching secret, even before anything is saved.
func (w *setupWizard) credentialDraft(cfg *config.Config, add bool, oldID string) (draft config.BotConfig, err error) {
	if add {
		draft.Name = fmt.Sprintf("bot-%d", len(cfg.Bots)+1)
	}
	for {
		if add {
			draft.Name, err = w.uniqueBotName(cfg, -1, draft.Name)
			if err != nil {
				return draft, err
			}
		}
		previous := draft.BotID
		draft.BotID, err = w.credentialInput("Bot ID", previous)
		if err != nil {
			return draft, err
		}
		if previous != draft.BotID {
			draft.BotSecret = ""
		}
		draft.BotSecret, err = w.credentialInput("Bot Secret", draft.BotSecret)
		if err != nil {
			return draft, err
		}
		prior := cfg
		if add {
			fmt.Fprintf(w.out, "将新增 %q，使用全局引擎 %s、%s 群模式和 %s 私聊策略。新机器人未设 allow_from，不继承其他机器人的名单。请先限制企微可见范围。\n", draft.Name, cfg.DefaultAgent, cfg.GroupMode, cfg.DMPolicy)
			prior = nil
		} else {
			fmt.Fprintln(w.out, "只更新本机凭据，不修改企微后台，需重启生效。")
			if oldID != draft.BotID {
				fmt.Fprintf(w.out, "Bot ID 已变化或无法核对。新身份将沿用本实例的群数据、全局管理员、原 allow_from 准入设置、%s 群模式和 %s 私聊策略。跨组织请取消，改用独立实例和数据目录。\n", cfg.GroupMode, cfg.DMPolicy)
				prior = nil
			}
		}
		err = w.confirmEdit(cfg, prior)
		if !errors.Is(err, errWizardBack) {
			return draft, err
		}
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

func (w *setupWizard) previewAdminAdmission(cfg *config.Config, id string) {
	var details strings.Builder
	allowed := 0
	for i, b := range cfg.Bots {
		if len(b.AllowFrom) == 0 || slices.Contains(b.AllowFrom, "*") || slices.Contains(b.AllowFrom, id) {
			allowed++
			fmt.Fprintf(&details, "  #%d 可用\n", i+1)
		} else {
			fmt.Fprintf(&details, "  #%d 受 allow_from 限制\n", i+1)
		}
	}
	fmt.Fprintf(w.out, "机器人准入 %d/%d（按本机配置，仍需企微可见）\n%s", allowed, len(cfg.Bots), details.String())
	if allowed == 0 {
		fmt.Fprintln(w.out, "⚠ 该用户目前无法通过任何机器人管理本实例。请核对 UserID 和对应机器人的 allow_from。保存不会修改准入名单。")
	}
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
			fmt.Fprintln(w.out, "将授予该用户实例管理员权限，请核对刚才输入的 UserID。")
			w.previewAdminAdmission(cfg, id)
		} else {
			if i < 0 {
				return errors.New("该用户不在静态管理员名单中。此操作不管理配对记录。")
			}
			if section.list.Content[i].Value != id || slices.ContainsFunc(cfg.Admins[i+1:], matches) {
				return errors.New("该项由变量控制或重复配置，请直接核对 admins。")
			}
			fmt.Fprintln(w.out, "将移除该用户的静态管理员权限。若该用户也已配对，仍有管理员权限。彻底撤权还需在管理中心 5 → 4 撤销配对。")
			if len(section.list.Content) == 1 {
				fmt.Fprintln(w.out, "静态名单将为空。若无配对管理员，请前台重启后在 15 分钟内私聊 /pair 完成配对。")
			}
		}
		fmt.Fprintln(w.out, "不改动配对记录。保存后需由现有管理员 /reload 或重启，撤权可能取消在途请求。")
		if err := w.confirmEdit(cfg, cfg); errors.Is(err, errWizardBack) {
			continue
		} else if err != nil {
			return err
		}
		if add {
			section.list.Content = append(section.list.Content, botString(id))
		} else {
			section.list.Content = slices.Delete(section.list.Content, i, i+1)
		}
		break
	}
	if err := section.save(path, before); err != nil {
		return err
	}
	w.saved = true
	fmt.Fprintln(w.out, "✓ 静态管理员名单已保存。请先运行 check，再由现有管理员 /reload 或重启，用私聊 /whoami 核对。")
	return nil
}
