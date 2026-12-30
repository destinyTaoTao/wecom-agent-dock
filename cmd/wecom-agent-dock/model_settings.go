package main

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"gopkg.in/yaml.v3"
)

var profileAgents = []string{"codex", "claude", "opencode"}

func currentSetting(c *config.Config, key string) any {
	switch key {
	case "default_agent":
		return c.DefaultAgent
	case "default_role":
		return c.DefaultRole
	case "group_mode":
		return c.GroupMode
	case "project_root":
		return c.ProjectRoot
	case "sync.ttl_minutes":
		return c.Sync.TTLMinutes
	case "dm_policy":
		return c.DMPolicy
	case "concurrency.turn_timeout_seconds":
		return c.Concurrency.TurnTimeoutSeconds
	case "concurrency.queue_timeout_seconds":
		return c.Concurrency.QueueTimeoutSeconds
	case "agents.codex.model":
		return c.Agents.Codex.Model
	case "agents.codex.effort":
		return c.Agents.Codex.Effort
	case "agents.claude.model":
		return c.Agents.Claude.Model
	case "agents.claude.effort":
		return c.Agents.Claude.Effort
	case "agents.claude.use_model_settings":
		return c.Agents.Claude.UseModelSettings
	case "agents.opencode.model":
		return c.Agents.OpenCode.Model
	case "access.wecom_cli":
		return c.Access.WeComCLI
	}
	return nil
}

// Never display an expanded environment variable as a model or effort.
func (w *setupWizard) noteModelReferences(raw []byte) {
	w.modelReferences = nil
	if !bytes.Contains(raw, []byte("${")) {
		return
	}
	var literal config.Config
	err := yaml.Unmarshal(raw, &literal)
	w.modelReferences = make(map[string]bool)
	for _, key := range settingKeys {
		if strings.HasPrefix(key, "agents.") {
			s, _ := currentSetting(&literal, key).(string)
			w.modelReferences[key] = err != nil || strings.Contains(s, "${")
		}
	}
}

func (w *setupWizard) modelLabel(c *config.Config, key string) string {
	if w.modelReferences[key] {
		return "环境变量"
	}
	s, _ := currentSetting(c, key).(string)
	if s == "" {
		return "CLI 默认"
	}
	if _, err := modelSetting(key, s); err != nil {
		return "请检查配置"
	}
	return s
}

func (w *setupWizard) profileSummary(cfg *config.Config) {
	for _, name := range profileAgents {
		key := "agents." + name + "."
		fmt.Fprintf(w.out, "  %-13s 模型 %s", name, w.modelLabel(cfg, key+"model"))
		if len(config.EffortLevels(name)) > 0 {
			fmt.Fprintf(w.out, " · 思考强度 %s", w.modelLabel(cfg, key+"effort"))
		}
		fmt.Fprintln(w.out)
	}
	if cfg.Agents.Claude.UseModelSettings {
		fmt.Fprintln(w.out, "  受控 Claude   已开启本机模型与认证设置")
	} else {
		fmt.Fprintln(w.out, "  受控 Claude   已关闭本机模型与认证设置")
	}
}

func modelSetting(key, s string) (string, error) {
	if strings.EqualFold(s, "default") || s == "默认" {
		s = ""
	}
	name, field, _ := strings.Cut(strings.TrimPrefix(key, "agents."), ".")
	if field == "effort" {
		s = strings.ToLower(s)
		return s, config.ValidateModel(name, "", s)
	}
	return s, config.ValidateModel(name, s, "")
}

func (w *setupWizard) promptModelField(c *config.Config, key string) (string, error) {
	name, field, _ := strings.Cut(strings.TrimPrefix(key, "agents."), ".")
	levels := config.EffortLevels(name)
	label := "模型 ID（可填第三方模型或路由名）"
	hints, localEffort := agent.LocalModelHints(c.Agents, name)
	if field == "effort" {
		if localEffort != "" {
			fmt.Fprintf(w.out, "本机配置中的思考强度为 %s，仅供参考。\n", localEffort)
		}
		var options []string
		for i, level := range levels {
			options = append(options, fmt.Sprintf("%d. %s", i+1, level))
		}
		label = "思考强度 " + strings.Join(options, " / ")
	} else if name == "opencode" {
		label = "模型 provider/model 或 provider/model#variant（按供应商选择变体，无独立思考强度）"
	}
	if field == "model" && len(hints) > 0 {
		fmt.Fprintln(w.out, "本机设置中的模型（仅供参考，输入 #序号 选用，也可直接填 ID）")
		for i, hint := range hints {
			fmt.Fprintf(w.out, "  #%d  %s\n", i+1, hint)
		}
	}
	for {
		fmt.Fprintf(w.out, "%s %s [回车保留 %s，default 恢复 CLI 默认] ", name, label, w.modelLabel(c, key))
		s, err := w.line()
		if err != nil {
			return "", err
		}
		if s == "" {
			return currentSetting(c, key).(string), nil
		}
		if field == "model" && strings.HasPrefix(s, "#") {
			n, err := strconv.Atoi(strings.TrimPrefix(s, "#"))
			if err != nil || n < 1 || n > len(hints) {
				fmt.Fprintln(w.out, "请填写上面列出的 #序号 或完整的模型 ID。")
				continue
			}
			s = hints[n-1]
		}
		if field == "effort" {
			if n, err := strconv.Atoi(s); err == nil && n > 0 && n <= len(levels) {
				s = levels[n-1]
			}
		}
		value, err := modelSetting(key, s)
		if err == nil {
			return value, nil
		}
		fmt.Fprintln(w.out, err)
	}
}

func (w *setupWizard) promptProfile(c *config.Config, name string) (map[string]any, error) {
	fmt.Fprintln(w.out, "回车保留当前设置，default 取消覆盖。第三方模型请确认已在对应引擎配置服务和认证。可用模型与强度由供应商决定。")
	if c.NativeGroupMode() == "" {
		switch name {
		case "claude":
			if !c.Agents.Claude.UseModelSettings {
				fmt.Fprintln(w.out, "受控 Claude 默认隔离个人设置。需要 ~/.claude/settings.json 中的模型和认证时，可在 configure 选择 12 开启。")
			}
		case "codex", "opencode":
			fmt.Fprintln(w.out, "受控会话使用隔离目录，不会导入个人配置中的自定义服务地址和密钥。")
		}
	}
	fields := []string{"model"}
	if len(config.EffortLevels(name)) > 0 {
		fields = append(fields, "effort")
	}
	values := make(map[string]any)
	for _, field := range fields {
		key := "agents." + name + "." + field
		v, err := w.promptModelField(c, key)
		if err != nil {
			return nil, err
		}
		values[key] = v
	}
	return values, nil
}

func (w *setupWizard) setupProfile(c *config.Config) error {
	values, err := w.promptProfile(c, c.DefaultAgent)
	if err != nil {
		return err
	}
	switch c.DefaultAgent {
	case "codex":
		c.Agents.Codex.Model = values["agents.codex.model"].(string)
		c.Agents.Codex.Effort = values["agents.codex.effort"].(string)
	case "claude":
		c.Agents.Claude.Model = values["agents.claude.model"].(string)
		c.Agents.Claude.Effort = values["agents.claude.effort"].(string)
		if c.NativeGroupMode() == "" && agent.HasClaudeModelSettings() {
			fmt.Fprintln(w.out, "检测到本机 Claude 模型认证。仅在允许受控会话使用该服务和账号时开启，凭据不会写入网关配置。")
			value, err := w.promptSetting(c, "agents.claude.use_model_settings")
			if err != nil {
				return err
			}
			c.Agents.Claude.UseModelSettings = value.(bool)
		}
	case "opencode":
		c.Agents.OpenCode.Model = values["agents.opencode.model"].(string)
	}
	return nil
}

func wecomCLISetting(s string) (string, error) {
	if s == "" || strings.EqualFold(s, "off") {
		return "", nil
	}
	s = strings.Trim(s, `"'`)
	if s == "wecom-cli" || filepath.IsAbs(s) && !strings.Contains(s, "${") && strings.IndexFunc(s, unicode.IsControl) < 0 {
		return s, nil
	}
	return "", errors.New("请输入 wecom-cli、可执行程序绝对路径或 off。")
}

func (w *setupWizard) promptWeComCLI(current string) (string, error) {
	fmt.Fprintln(w.out, "普通问答无需企微工具。私聊 /auth 扫码仅限管理员，按职务识别还需配置 access.positions。此处不登录或发起授权。")
	for {
		fmt.Fprint(w.out, "输入 wecom-cli 或可执行程序绝对路径，off 关闭，回车保留现值。 ")
		s, err := w.line()
		if err != nil || s == "" {
			return current, err
		}
		v, err := wecomCLISetting(s)
		if err == nil {
			return v, nil
		}
		fmt.Fprintln(w.out, err)
	}
}
