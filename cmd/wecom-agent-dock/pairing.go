package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/observability"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
)

const pairedAdminsKey = "paired_admins"

func pairedIDs(db *store.Store) ([]string, error) {
	return parsePairedIDs(db.GetKV(pairedAdminsKey))
}

func parsePairedIDs(raw string, err error) ([]string, error) {
	var ids []string
	if err != nil || (raw != "" && json.Unmarshal([]byte(raw), &ids) != nil) {
		return nil, errors.New("无法读取配对记录，请检查状态库。")
	}
	return ids, nil
}

func (w *setupWizard) showAdmins(static, paired []string) {
	fmt.Fprintln(w.out, "管理员对本实例全部机器人生效。标识已隐藏部分字符，编号仅对应本次列表。")
	for _, item := range []struct {
		label string
		ids   []string
	}{{"静态管理员", static}, {"配对管理员", paired}} {
		fmt.Fprintf(w.out, "%s %d 人\n", item.label, len(item.ids))
		for i, id := range item.ids {
			fmt.Fprintf(w.out, "  #%d  %s\n", i+1, adminHint(id))
		}
	}
}

func pairedTarget(ids []string, input string) (string, error) {
	if !strings.HasPrefix(input, "#") {
		return strings.TrimPrefix(input, "id:"), nil
	}
	i, err := strconv.Atoi(input[1:])
	if err != nil || i < 1 || i > len(ids) || input != "#"+strconv.Itoa(i) {
		return "", errors.New("请使用配对管理员列表中的编号，例如 #1。")
	}
	target := strings.TrimSpace(ids[i-1])
	for j, id := range ids {
		if j != i-1 && adminHint(strings.TrimSpace(id)) == adminHint(target) {
			return "", errors.New("多位配对管理员的隐藏标识相同。请通过企业微信后台核对后输入完整 UserID，未修改配对。")
		}
	}
	return target, nil
}

func adminHint(id string) string {
	r := []rune(strings.Map(func(c rune) rune {
		if c < ' ' || c > 126 {
			return '*'
		}
		return c
	}, id))
	if len(r) < 5 {
		return "***"
	}
	return string(r[:2]) + "***" + string(r[len(r)-2:])
}

// The running bot owns its in-memory admin set. Never race it by editing
// SQLite while it is online. Read-only inspection needs no instance lock.
func (w *setupWizard) managePairing(path, op string, cfg *config.Config) error {
	dbPath := filepath.Join(cfg.DataDir, "bot.db")
	if info, err := os.Lstat(dbPath); err != nil || !info.Mode().IsRegular() {
		return errors.New("找不到本实例的状态库，请先核对 data_dir 并在前台启动。")
	}
	before, err := os.ReadFile(path)
	if err != nil {
		return errEditChanged
	}
	current, err := config.Parse(before)
	if err != nil || current.DataDir != cfg.DataDir || !slices.Equal(current.Admins, cfg.Admins) {
		return errEditChanged
	}
	if op == "7" {
		ids, err := parsePairedIDs(store.ReadKV(dbPath, pairedAdminsKey))
		if err != nil {
			return err
		}
		w.showAdmins(cfg.Admins, ids)
		fmt.Fprintln(w.out, "撤销前先核对目标身份。可在停机前私聊 /whoami 获取 UserID，或通过企微后台核对。")
		return nil
	}
	lock, e := observability.AcquireInstanceLock(filepath.Join(cfg.DataDir, "wecom-agent-dock.lock"))
	if e != nil {
		return errors.New("请先核对目标身份，再停止当前实例并在本机管理配对。停机前可用 /whoami 核对 UserID。")
	}
	defer lock.Release()
	db, err := store.Open(dbPath)
	if err != nil {
		return errors.New("无法打开当前实例状态库。")
	}
	defer db.Close()
	ids, err := pairedIDs(db)
	if err != nil {
		return err
	}
	w.showAdmins(cfg.Admins, ids)
	var next []string
	var word string
	switch op {
	case "8":
		if len(ids) == 0 {
			return errors.New("当前没有配对管理员。")
		}
		fmt.Fprint(w.out, "输入配对管理员编号（如 #1）或完整 UserID。数字账号直接输入，不确定请回车取消。 ")
		input, e := w.line()
		if e != nil || input == "" {
			return e
		}
		id, e := pairedTarget(ids, input)
		if e != nil {
			return e
		}
		match := func(s string) bool { return strings.TrimSpace(s) == id }
		if !slices.ContainsFunc(ids, match) {
			return errors.New("该 UserID 没有配对记录。")
		}
		if slices.ContainsFunc(cfg.Admins, match) {
			fmt.Fprintln(w.out, "此人仍有静态管理员权限。如需彻底撤权，还要用管理中心 5 → 2 移除静态配置。")
		}
		next = slices.DeleteFunc(slices.Clone(ids), match)
		fmt.Fprintf(w.out, "将撤销配对管理员 #%d（%s）的配对权限。\n", slices.IndexFunc(ids, match)+1, adminHint(id))
		word = "revoke"
	case "9":
		if len(cfg.Admins) > 0 {
			return errors.New("存在静态管理员。请先核对并用管理中心 5 → 2 移除全部静态管理员，再重新开启配对。")
		}
		if len(ids) == 0 {
			fmt.Fprintln(w.out, "当前没有管理员。请在前台启动，订阅成功后 15 分钟内私聊发送 /pair 六位码。")
			return nil
		}
		next = []string{}
		fmt.Fprintln(w.out, "将撤销全部配对管理员，下次启动时首位成功配对者将获得本实例管理权限。")
		word = "pair"
	default:
		return errors.New("未知的管理员操作。")
	}
	fmt.Fprintf(w.out, "输入 %s 确认，其他输入取消。 ", word)
	confirm, err := w.line()
	if err != nil {
		return err
	}
	if confirm != word {
		fmt.Fprintln(w.out, "未修改配对。")
		return nil
	}
	guard, err := os.OpenFile(path+".edit-lock", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errEditChanged
	}
	defer os.Remove(guard.Name())
	defer guard.Close()
	now, e := os.ReadFile(path)
	if e != nil || !bytes.Equal(now, before) {
		return errEditChanged
	}
	if current, e := pairedIDs(db); e != nil || !slices.Equal(current, ids) {
		return errors.New("配对记录已变化，未修改。请重新核对配对管理员列表。")
	}
	data, err := json.Marshal(next)
	if err != nil || db.SetKV(pairedAdminsKey, string(data)) != nil {
		return errors.New("撤销配对失败，请检查状态库。")
	}
	fmt.Fprintln(w.out, "已撤销配对。未修改静态管理员、群配置或会话。")
	if len(next) == 0 && len(cfg.Admins) == 0 {
		fmt.Fprintln(w.out, "请在前台启动，订阅成功后 15 分钟内私聊配对。请勿将配对码发到群里。")
	}
	return nil
}
