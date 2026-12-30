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
	case "claude":
		return []string{"low", "medium", "high", "xhigh", "max"}
	}
	return nil
}

func ValidateModel(name, model, effort string) error {
	if strings.Contains(model, "://") || strings.HasPrefix(strings.ToLower(model), "sk-") || strings.Contains(strings.ToLower(model), "/sk-") {
		return errors.New("这里只填写模型 ID，请勿填写服务地址或密钥")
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
	} {
		if err := ValidateModel(spec.name, spec.model, spec.effort); err != nil {
			return fmt.Errorf("agents.%s: %w", spec.name, err)
		}
	}
	return nil
}
