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
