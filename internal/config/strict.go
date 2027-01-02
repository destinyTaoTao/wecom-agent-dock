package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// The YAML decoder's KnownFields option is not applied by Node.Decode.
// Keep the original line numbers and expanded scalar types, and do not
// include arbitrary keys or private values in a diagnostic.
func checkFields(doc *yaml.Node) error {
	type target struct {
		node *yaml.Node
		typ  reflect.Type
	}
	seen := make(map[target]bool)
	var walk func(*yaml.Node, reflect.Type) error
	walk = func(n *yaml.Node, typ reflect.Type) error {
		if n == nil || seen[target{n, typ}] {
			return nil
		}
		seen[target{n, typ}] = true
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		switch n.Kind {
		case yaml.DocumentNode, yaml.SequenceNode:
			if typ.Kind() == reflect.Slice {
				typ = typ.Elem()
			}
			for _, child := range n.Content {
				if err := walk(child, typ); err != nil {
					return err
				}
			}
		case yaml.AliasNode:
			return walk(n.Alias, typ)
		case yaml.MappingNode:
			for i := 0; i < len(n.Content); i += 2 {
				key, val := n.Content[i], n.Content[i+1]
				var field reflect.Type
				switch {
				case key.ShortTag() == "!!merge":
					field = typ
				case typ.Kind() == reflect.Map:
					field = typ.Elem()
				case typ.Kind() == reflect.Struct:
					for j := 0; j < typ.NumField(); j++ {
						f := typ.Field(j)
						name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
						if name != "" && name != "-" && name == key.Value && f.IsExported() {
							field = f.Type
							break
						}
					}
				}
				if field == nil {
					return fmt.Errorf("config: 第 %d 行有未知配置项，请核对字段名与缩进", key.Line)
				}
				if err := walk(val, field); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(doc, reflect.TypeFor[Config]())
}

func (c *Config) checkModes() error {
	if c.NativeDevSIT < 0 {
		return errors.New("config: native_dev_sit 应填写正整数，0 表示未设置")
	}
	for _, opt := range []struct {
		name, value string
		options     []string
	}{
		{"dm_policy", c.DMPolicy, []string{"open", "allowlist", "admin_only"}},
		{"group_mode", c.GroupMode, []string{"trusted", "restricted", string(Native), string(NativeFull)}},
		{"mention_mode", c.MentionMode, []string{"always", "detached", "never"}},
		{"agents.codex.sandbox_mode", c.Agents.Codex.SandboxMode, []string{"read-only", "workspace-write", "danger-full-access", "yolo"}},
	} {
		if v := strings.ToLower(strings.TrimSpace(opt.value)); v != "" && !slices.Contains(opt.options, v) {
			return fmt.Errorf("config: %s 只能填写 %s", opt.name, strings.Join(opt.options, " / "))
		}
	}
	if strings.TrimSpace(c.DefaultRole) != "" && NormalizeRole(c.DefaultRole) == "" {
		return errors.New("config: default_role 无效")
	}
	return nil
}

// Allow a local development server or loopback MCP without TLS. Outside
// loopback require an encrypted channel even when no bearer is configured.
func validEndpoint(raw, scheme string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || strings.HasSuffix(u.Host, ":") || envPattern.MatchString(raw) {
		return false
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	return u.Scheme == scheme+"s" || u.Scheme == scheme && (strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback())
}
