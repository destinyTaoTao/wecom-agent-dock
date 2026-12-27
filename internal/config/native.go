package config

import "strings"

// NativeMode applies only to group turns. It does not confer administrator
// status, change DM policy, or borrow the permission settings of a takeover.
type NativeMode string

const (
	Native     NativeMode = "native"
	NativeFull NativeMode = "native-full"
)

func (m NativeMode) Valid() bool { return m == Native || m == NativeFull }

func (c *Config) NativeGroupMode() NativeMode {
	if c == nil {
		return ""
	}
	m := NativeMode(strings.ToLower(strings.TrimSpace(c.GroupMode)))
	if m.Valid() {
		return m
	}
	return ""
}

// Disclosure remains a separate opt-in via access.raw_roles.
func (c *Config) GroupAllowsOriginal() bool {
	return c.IsTrustedGroupMode() || c.NativeGroupMode() != ""
}

// Notice is shown when granting group access. "native" can be as powerful
// as native-full if the local CLI already allows unattended writes.
func (m NativeMode) Notice() string {
	switch m {
	case Native:
		return "原生模式（native）直接使用运行账号的技能、MCP 和共享记忆。权限跟随本机 CLI，可能写入本地和远端。"
	case NativeFull:
		return "原生全权限（native-full）直接使用运行账号的技能、MCP 和共享记忆。群成员可触发本地及远端写入。"
	}
	return ""
}

// A native group does not use the gateway's skill catalog or remote servers.
// Drop unused endpoints entirely, before any validation or execution. Keep
// shared definitions whenever an ordinary DM or explicit admin injection can
// still reach them. Reload always re-reads and revalidates the original YAML.
func (c *Config) selectNativeTools() {
	c.TrustedSkillPacks, c.TrustedQueries, c.TrustedStateDirs = nil, nil, nil
	c.TrustedLarkDocsAs, c.TrustedLarkTables = "", ""
	if c.DMPolicy != DefaultDMPolicy {
		return
	}
	c.ReadOnlySkills, c.ReadOnlySkillTriggers = nil, nil
	c.TrustedSkillExcludePrefixes, c.PrivilegedSkills, c.DelegableSkills, c.TrustedDropEnvVars = nil, nil, nil, nil
	if !c.Agents.Claude.AdminInjectReadOnlyMCP {
		c.ReadOnlyMCP = nil
	}
}
