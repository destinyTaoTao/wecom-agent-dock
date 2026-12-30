package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"gopkg.in/yaml.v3"
)

func (w *setupWizard) editDMUsers(path string, before []byte, cfg *config.Config) error {
	section, err := readBotSection(before, "allowed_dm_users")
	if err != nil {
		return err
	}
	fmt.Fprintf(w.out, "私聊白名单 · 当前策略 %s。管理员不受此名单限制。\n", cfg.DMPolicy)
	if cfg.DMPolicy != "allowlist" {
		fmt.Fprintln(w.out, "仅保存名单不会改变私聊策略。请另在管理中心 7 → 3 选 allowlist，或用 configure 第 6 项。")
	}
	return w.editAdmissionList(path, before, cfg, section, section.list, -1)
}

func (w *setupWizard) editBotAdmission(path string, before []byte, cfg *config.Config, section *botSection, i int) error {
	entry := section.list.Content[i]
	list := botField(entry, "allow_from")
	if list == nil {
		list = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		entry.Content = append(entry.Content, botString("allow_from"), list)
	} else if list.Kind == yaml.ScalarNode && list.ShortTag() == "!!null" {
		list.Kind, list.Tag, list.Value = yaml.SequenceNode, "!!seq", ""
	}
	fmt.Fprintf(w.out, "机器人 #%d 准入 · allow_from 同时限制群聊、私聊、管理员和配对。空名单允许所有可见成员通过此机器人。\n", i+1)
	return w.editAdmissionList(path, before, cfg, section, list, i)
}

func localPairedAdmins(cfg *config.Config) ([]string, error) {
	path := filepath.Join(cfg.DataDir, "bot.db")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("无法确认配对记录，请检查本机状态库。")
	}
	return parsePairedIDs(store.ReadKV(path, pairedAdminsKey))
}

// Keep at least one path for a known administrator across all bots. A first
// pairing has no UserID yet and may intentionally be restricted to one account.
func (w *setupWizard) verifyAdmission(cfg *config.Config, i int, draft []string) error {
	paired, err := localPairedAdmins(cfg)
	if err != nil {
		return err
	}
	admins := append(slices.Clone(cfg.Admins), paired...)
	if len(admins) == 0 {
		fmt.Fprintln(w.out, "尚无管理员。请确保首次配对使用的 UserID 在准入名单内。")
		return nil
	}
	accessible := 0
	for j, b := range cfg.Bots {
		ids := b.AllowFrom
		if i == j {
			ids = draft
		}
		if len(ids) == 0 || slices.Contains(ids, "*") || slices.ContainsFunc(admins, func(id string) bool { return slices.Contains(ids, strings.TrimSpace(id)) }) {
			accessible++
		} else if i == j {
			fmt.Fprintln(w.out, "⚠ 本机器人将没有可通过准入的管理员。请保留其他可用于管理的机器人。")
		}
	}
	if accessible == 0 {
		return errors.New("将导致所有机器人均无法接收管理员命令。请先将至少一位管理员加入名单。")
	}
	return nil
}

// Update only literal IDs. Preserve comments on retained items and never
// materialize values expanded from other users' environment variables.
func (w *setupWizard) editAdmissionList(path string, before []byte, cfg *config.Config, section *botSection, list *yaml.Node, botIndex int) error {
	if list.Kind != yaml.SequenceNode {
		return errEditYAML
	}
	bot := botIndex >= 0
	var ids []string
	for _, n := range list.Content {
		if n.Kind != yaml.ScalarNode || (!validAdminID(n.Value) && !(bot && n.Value == "*")) || slices.Contains(ids, n.Value) {
			return errors.New("名单含环境变量、重复项或特殊值，请在原配置中核对。未修改。")
		}
		ids = append(ids, n.Value)
	}
	beforeIDs := slices.Clone(ids)
	fmt.Fprintln(w.out, "用 add UserID 添加，remove UserID 移除，clear 清空。先用 /whoami 或企微后台核对账号。")
	for {
		fmt.Fprintf(w.out, "当前草稿 %d 项", len(ids))
		for _, id := range ids {
			if id == "*" {
				fmt.Fprint(w.out, "  *（不限制）")
			} else {
				fmt.Fprint(w.out, "  ", adminHint(id))
			}
		}
		fmt.Fprint(w.out, "。回车核对保存，q 取消。 ")
		input, err := w.line()
		if err != nil {
			return err
		}
		if input == "q" || input == "back" {
			return nil
		}
		if input == "clear" {
			list.Content = nil
			ids = nil
			continue
		}
		if input != "" {
			fields := strings.Fields(input)
			if len(fields) != 2 || !validAdminID(fields[1]) || (fields[0] != "add" && fields[0] != "remove") {
				fmt.Fprintln(w.out, "请填写 add UserID、remove UserID 或 clear，不接受昵称、@选人和通配符。")
				continue
			}
			id := fields[1]
			idx := slices.Index(ids, id)
			switch {
			case slices.Contains(ids, "*"):
				fmt.Fprintln(w.out, "请先用 clear 移除原通配符，再逐人添加。")
			case fields[0] == "add" && idx == -1:
				ids = append(ids, id)
				list.Content = append(list.Content, botString(id))
			case fields[0] == "remove" && idx != -1:
				ids = slices.Delete(ids, idx, idx+1)
				list.Content = slices.Delete(list.Content, idx, idx+1)
			default:
				fmt.Fprintln(w.out, "该操作未改变名单，请核对 UserID。")
			}
			continue
		}
		if slices.Equal(ids, beforeIDs) {
			fmt.Fprintln(w.out, "未修改名单。")
			return nil
		}
		if bot {
			if err := w.verifyAdmission(cfg, botIndex, ids); err != nil {
				fmt.Fprintln(w.out, err)
				continue
			}
		}
		if bot && len(ids) == 0 {
			fmt.Fprint(w.out, "⚠ 清空 allow_from 将允许所有企微可见成员通过此机器人，仍受群和私聊策略约束。请输入 open 确认，其他输入取消。 ")
			answer, e := w.line()
			if e != nil || answer != "open" {
				return e
			}
		} else {
			if !bot && cfg.DMPolicy == "allowlist" && len(ids) == 0 {
				fmt.Fprintln(w.out, "白名单将为空，普通成员均无法私聊提问。")
			}
			if e := w.confirmEdit(cfg, cfg); errors.Is(e, errWizardBack) {
				continue
			} else if e != nil {
				return e
			}
		}
		if err := section.save(path, before); err != nil {
			return err
		}
		w.saved = true
		fmt.Fprintln(w.out, "✓ 名单已保存。请先自检，再由管理员 /reload 或重启。撤权可能取消在途任务。")
		return nil
	}
}
