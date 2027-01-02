package config

import (
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// AccessConfig governs response visibility, never bot admission or administrator rights.
type AccessConfig struct {
	WeComCLI       string            `yaml:"wecom_cli"`
	LookupKeywords map[string]string `yaml:"lookup_keywords"`
	Positions      map[string]string `yaml:"positions"`
	Users          map[string]string `yaml:"users"`
	RawRoles       []string          `yaml:"raw_roles"`
}

func ValidMemberRole(role string) bool {
	switch role {
	case "dev", "qa", "pm", "member":
		return true
	}
	return false
}

func (a AccessConfig) ShowOriginal(role string, group, trusted bool) bool {
	return (!group || trusted) && slices.Contains(a.RawRoles, role)
}

var stateName = regexp.MustCompile(`^\.[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)

func (c *Config) validateAccess() error {
	a := c.Access
	for _, m := range []map[string]string{a.Users, a.Positions} {
		for k, v := range m {
			if k == "" || strings.TrimSpace(k) != k || envPattern.MatchString(k) || !ValidMemberRole(v) {
				return errors.New("config: access.users and access.positions require an exact key and dev, qa, pm or member")
			}
		}
	}
	for id, kw := range a.LookupKeywords {
		if strings.TrimSpace(id) == "" || strings.TrimSpace(kw) == "" || len(kw) > 256 || envPattern.MatchString(kw) {
			return errors.New("config: invalid access.lookup_keywords")
		}
	}
	for _, role := range a.RawRoles {
		if role != "admin" && !ValidMemberRole(role) {
			return errors.New("config: invalid access.raw_roles")
		}
	}
	if a.WeComCLI != "" && a.WeComCLI != "wecom-cli" && !filepath.IsAbs(a.WeComCLI) {
		return errors.New("config: access.wecom_cli must be wecom-cli or an absolute path")
	}
	forbiddenStateDirs := []string{
		".ssh", ".gnupg", ".git", ".agents", ".codex", ".claude", ".config",
		".aws", ".kube", ".azure", ".docker", ".npm", ".local", ".cache", ".wecom-cli",
		".gcloud", ".aliyun", ".tencentcloud", ".terraform.d", ".helm", ".m2", ".gradle", ".cargo",
		".netrc", ".git-credentials", ".password-store", ".1password",
		".cursor", ".windsurf", ".gemini", ".opencode",
		".pi", ".dsh", ".codebuddy", ".workbuddy", ".zcode",
		".wecom-agent-dock", ".wecom-agent-bot",
	}
	dataDirBase := ""
	if trimmedDataDir := strings.TrimSpace(c.DataDir); trimmedDataDir != "" {
		dataDirBase = strings.ToLower(filepath.Base(filepath.Clean(trimmedDataDir)))
	}
	for _, name := range c.TrustedStateDirs {
		low := strings.ToLower(name)
		if !stateName.MatchString(name) || slices.Contains(forbiddenStateDirs, low) || (dataDirBase != "" && low == dataDirBase) {
			return errors.New("config: trusted_state_dirs requires dedicated hidden skill state directories under home")
		}
	}
	return nil
}
