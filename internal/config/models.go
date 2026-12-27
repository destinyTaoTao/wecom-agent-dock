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

func ValidateModel(name, model, effort string) error {
	if model != "" && !modelID.MatchString(model) {
		return errors.New("模型名无效，请填写模型 ID 或 default")
	}
	if effort == "" {
		return nil
	}
	var levels []string
	switch name {
	case "codex":
		levels = []string{"none", "minimal", "low", "medium", "high", "xhigh"}
	case "claude":
		levels = []string{"low", "medium", "high", "xhigh", "max"}
	default:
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
