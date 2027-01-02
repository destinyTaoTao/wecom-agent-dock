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

var profileAgents = agent.BuiltinNames()

var modelKeys = func() []string {
	var keys []string
	for _, name := range profileAgents {
		if !config.SupportsModelOverride(name) {
			continue
		}
		prefix := "agents." + name + "."
		keys = append(keys, prefix+"model")
		if len(config.EffortLevels(name)) > 0 {
			keys = append(keys, prefix+"effort")
		}
	}
	return keys
}()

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
	if name, field, ok := strings.Cut(strings.TrimPrefix(key, "agents."), "."); ok {
		if cli := c.Agents.NativeCLI(name); cli != nil {
			switch field {
			case "model":
				return cli.Model
			case "effort":
				return cli.Effort
			}
		}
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
		name, _, _ := strings.Cut(strings.TrimPrefix(key, "agents."), ".")
		if c.NativeGroupMode() == "" && c.Agents.NativeCLI(name) == nil {
			return "受控会话默认"
		}
		return "CLI 默认"
	}
	if _, err := modelSetting(key, s); err != nil {
		return "请检查配置"
	}
	return s
}

func (w *setupWizard) profileSummary(cfg *config.Config) {
	for _, name := range profileAgents {
		if !config.SupportsModelOverride(name) {
			fmt.Fprintf(w.out, "  %-13s 使用本机 CLI 设置\n", name)
			continue
		}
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
	name, field, _ := strings.Cut(strings.TrimPrefix(key, "agents."), ".")
	if id, ok := strings.CutPrefix(s, "id "); field == "model" && ok {
		s = strings.TrimSpace(id)
		if s == "" {
			return "", errors.New("请在 id 后填写完整的模型 ID。")
		}
	} else if strings.EqualFold(s, "default") || s == "默认" {
		s = ""
	}
	if field == "effort" {
		s = strings.ToLower(s)
		return s, config.ValidateEffort(name, s)
	}
	return s, config.ValidateModel(name, s, "")
}

func (w *setupWizard) promptModelField(c *config.Config, key string) (string, error) {
	name, _, _ := strings.Cut(strings.TrimPrefix(key, "agents."), ".")
	return w.readModelField(c, key, agent.LocalModelHints(c, name), nil)
}

func (w *setupWizard) readModelField(c *config.Config, key string, hints agent.ModelHints, pending map[string]any) (string, error) {
	name, field, _ := strings.Cut(strings.TrimPrefix(key, "agents."), ".")
	levels := config.EffortLevels(name)
	label := "模型 ID（可填第三方模型或路由名）"
	if field == "effort" {
		if hints.Effort != "" {
			fmt.Fprintf(w.out, "%s 中的思考强度为 %s，仅供参考。\n", hints.EffortSource, hints.Effort)
		}
		var options []string
		for i, level := range levels {
			options = append(options, fmt.Sprintf("%d. %s", i+1, level))
		}
		label = "思考强度 " + strings.Join(options, " / ")
	} else if name == "dsh" {
		label = "模型 provider/model（指定推理强度时需同时指定模型）"
	} else if name == "opencode" {
		label = "模型 provider/model 或 provider/model#variant（按供应商选择变体，无独立思考强度）"
	}
	if field == "model" && len(hints.Models) > 0 {
		fmt.Fprintln(w.out, "本机设置中的模型仅供参考。输入 1 或 #1 选择第一项，也可直接填模型 ID。纯数字 ID 或同名模型请填 id 1 或 id default。")
		for i, hint := range hints.Models {
			fmt.Fprintf(w.out, "  #%d  %s  · %s\n", i+1, hint, hints.Sources[hint])
		}
	} else if field == "model" && name != "opencode" {
		fmt.Fprintln(w.out, "如模型 ID 本身是 default，请输入 id default。")
	}
	current := currentSetting(c, key).(string)
	display := w.modelLabel(c, key)
	if v, ok := pending[key].(string); ok && v != current {
		current, display = v, v
		if v == "" {
			display = "无覆盖"
		}
	}
	for {
		fmt.Fprintf(w.out, "%s %s [回车保留 %s，default 清除此项覆盖] ", name, label, display)
		s, err := w.line()
		if err != nil {
			return "", err
		}
		if field == "model" && s != "" && (strings.HasPrefix(s, "#") || len(hints.Models) > 0 && strings.Trim(s, "0123456789") == "") {
			n, err := strconv.Atoi(strings.TrimPrefix(s, "#"))
			if err != nil || n < 1 || n > len(hints.Models) {
				fmt.Fprintln(w.out, "候选序号无效。请输入列表中的序号，纯数字模型 ID 请用 id 加空格和数字。")
				continue
			}
			// A selected ID is always literal, even if the route is called default.
			s = "id " + hints.Models[n-1]
		}
		if field == "effort" {
			if n, err := strconv.Atoi(s); err == nil && n > 0 && n <= len(levels) {
				s = levels[n-1]
			}
		}
		value := current
		if s != "" {
			value, err = modelSetting(key, s)
		}
		// Validate the pair once both fields are known, including when Enter
		// keeps an old effort or a single setting was edited by key.
		if err == nil && field == "effort" {
			modelKey := "agents." + name + ".model"
			model, ok := pending[modelKey].(string)
			if !ok {
				model, _ = currentSetting(c, modelKey).(string)
			}
			err = config.ValidateModel(name, model, value)
		} else if err == nil && pending == nil {
			effort, _ := currentSetting(c, "agents."+name+".effort").(string)
			err = config.ValidateModel(name, value, effort)
		}
		if err == nil {
			return value, nil
		}
		fmt.Fprintln(w.out, err, "请重填，或输入 back 返回。")
	}
}

func (w *setupWizard) promptProfile(c *config.Config, name string) (map[string]any, error) {
	return w.readProfile(c, name, false)
}

func (w *setupWizard) readProfile(c *config.Config, name string, initial bool) (map[string]any, error) {
	if !config.SupportsModelOverride(name) {
		fmt.Fprintln(w.out, "该引擎使用本机 CLI 的模型和推理设置。")
		return nil, nil
	}
	fmt.Fprintln(w.out, "回车保留当前设置，default 清除此项覆盖。输入 back 返回上一步。候选仅供参考，模型权限与强度由供应商决定。")
	if c.NativeGroupMode() == "" {
		switch name {
		case "claude":
			fmt.Fprintln(w.out, "受控 Claude 不继承个人 settings.json 顶层模型、强度或 CLAUDE_CONFIG_DIR。需要指定时请显式选择。")
			if !c.Agents.Claude.UseModelSettings {
				fmt.Fprintln(w.out, "需要 ~/.claude/settings.json 中允许的模型和认证环境变量时，可在管理中心 6 → 3（或 configure 选择 12）开启。")
			}
		case "codex":
			fmt.Fprintln(w.out, "受控 Codex 未覆盖时仅继承 codex_home（默认 ~/.codex）顶层模型，不继承个人强度、CODEX_HOME 或自定义供应商设置。")
		case "opencode":
			fmt.Fprintln(w.out, "受控 OpenCode 使用隔离目录，未覆盖时由隔离的 CLI 选模型。个人自定义供应商设置和密钥不会导入。")
		}
	} else {
		fmt.Fprintln(w.out, "未覆盖时由原生 CLI 按运行账号和当前环境选择。候选不会自动保存。")
		fmt.Fprintln(w.out, "AI 整理使用隔离会话，不会自动带入原生 CLI 的第三方供应商配置。")
	}
	hints := agent.LocalModelHints(c, name)
	fields := []string{"model"}
	if len(config.EffortLevels(name)) > 0 {
		fields = append(fields, "effort")
	}
	if initial && name == "claude" && c.NativeGroupMode() == "" && agent.HasClaudeModelSettings() {
		fields = append(fields, "use_model_settings")
	}
	values := make(map[string]any)
	for i := 0; i < len(fields); {
		field := fields[i]
		key := "agents." + name + "." + field
		var v any
		var err error
		if field == "use_model_settings" {
			fmt.Fprintln(w.out, "检测到 ~/.claude/settings.json 中的模型认证。仅在允许受控会话使用该服务和账号时开启，凭据不会写入网关配置。")
			v, err = w.promptSetting(c, key)
		} else {
			v, err = w.readModelField(c, key, hints, values)
		}
		if errors.Is(err, errWizardBack) && i > 0 {
			i--
			continue
		}
		if err != nil {
			return nil, err
		}
		values[key] = v
		i++
	}
	return values, nil
}

func (w *setupWizard) setupProfile(c *config.Config) error {
	values, err := w.readProfile(c, c.DefaultAgent, true)
	if err != nil || len(values) == 0 {
		return err
	}
	switch c.DefaultAgent {
	case "codex":
		c.Agents.Codex.Model = values["agents.codex.model"].(string)
		c.Agents.Codex.Effort = values["agents.codex.effort"].(string)
	case "claude":
		c.Agents.Claude.Model = values["agents.claude.model"].(string)
		c.Agents.Claude.Effort = values["agents.claude.effort"].(string)
		if consent, ok := values["agents.claude.use_model_settings"].(bool); ok {
			c.Agents.Claude.UseModelSettings = consent
		}
	case "opencode":
		c.Agents.OpenCode.Model = values["agents.opencode.model"].(string)
	default:
		if cli := c.Agents.NativeCLI(c.DefaultAgent); cli != nil {
			prefix := "agents." + c.DefaultAgent + "."
			cli.Model = values[prefix+"model"].(string)
			if effort, ok := values[prefix+"effort"].(string); ok {
				cli.Effort = effort
			}
		}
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
