package config

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Model IDs can be provider-qualified or include a context window such as
// sonnet[1m]. Never let a chat-supplied value become a separate CLI option.
var modelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/+@\[\]-]{0,159}$`)

// EffortLevels lists the adapter's allowed overrides, not a guarantee that a
// particular model or provider accepts every level.
func EffortLevels(name string) []string {
	switch name {
	case "codex":
		return []string{"none", "minimal", "low", "medium", "high", "xhigh"}
	case "pi":
		return []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
	case "workbuddy":
		return []string{"minimal", "low", "medium", "high", "xhigh", "max"}
	case "dsh":
		return []string{"off", "low", "high", "max"}
	case "claude":
		return []string{"low", "medium", "high", "xhigh", "max"}
	}
	return nil
}

// ZCode's headless mode always uses the local model selection.
func SupportsModelOverride(name string) bool { return name != "zcode" }

func ValidateModel(name, model, effort string) error {
	if strings.Contains(model, "://") || strings.HasPrefix(strings.ToLower(model), "sk-") || strings.Contains(strings.ToLower(model), "/sk-") {
		return errors.New("这里只填写模型 ID，请勿填写服务地址或密钥")
	}
	if !SupportsModelOverride(name) && (model != "" || effort != "") {
		return errors.New("ZCode 使用本机 CLI 的模型和推理设置，请在本机切换")
	}
	if name == "dsh" && (model != "" || effort != "") {
		provider, route, _ := strings.Cut(model, "/")
		if provider == "" || route == "" {
			return errors.New("DSH 覆盖模型或强度时需指定 provider/model")
		}
	}
	id := model
	if name == "opencode" {
		base, variant, hasVariant := strings.Cut(model, "#")
		if hasVariant {
			provider, route, _ := strings.Cut(base, "/")
			if provider == "" || route == "" || !modelID.MatchString(variant) || len(model) > 160 {
				return errors.New("OpenCode 变体格式为 provider/model#variant")
			}
			id = base
		}
	}
	if model != "" && !modelID.MatchString(id) {
		return errors.New("模型名无效，请填写模型 ID 或 default")
	}
	return ValidateEffort(name, effort)
}

func ValidateEffort(name, effort string) error {
	if effort == "" {
		return nil
	}
	levels := EffortLevels(name)
	if len(levels) == 0 {
		return errors.New("该引擎不支持设置推理强度")
	}
	if !slices.Contains(levels, effort) {
		return fmt.Errorf("推理强度无效，可选 %s", strings.Join(levels, " / "))
	}
	return nil
}

func (c AgentsConfig) validateModels() error {
	for _, spec := range []struct{ name, model, effort string }{
		{"codex", c.Codex.Model, c.Codex.Effort},
		{"claude", c.Claude.Model, c.Claude.Effort},
		{"opencode", c.OpenCode.Model, ""},
		{"pi", c.Pi.Model, c.Pi.Effort},
		{"workbuddy", c.WorkBuddy.Model, c.WorkBuddy.Effort},
		{"dsh", c.DSH.Model, c.DSH.Effort},
		{"zcode", c.ZCode.Model, c.ZCode.Effort},
	} {
		if err := ValidateModel(spec.name, spec.model, spec.effort); err != nil {
			return fmt.Errorf("agents.%s: %w", spec.name, err)
		}
	}
	return nil
}
