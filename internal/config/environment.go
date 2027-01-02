package config

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// Only names are retained, including previously configured names across reloads.
// Child processes must not inherit credentials for this or a sibling bot.
var privateBotKeys sync.Map

func rememberBotKeys(n *yaml.Node) bool {
	usesEnv := false
	if n.Kind == yaml.MappingNode {
		for i := 0; i < len(n.Content); i += 2 {
			k, v := n.Content[i].Value, n.Content[i+1]
			if k == "bot_id" || k == "bot_secret" {
				if v.Kind == yaml.AliasNode {
					v = v.Alias
				}
				for _, m := range envPattern.FindAllStringSubmatch(v.Value, -1) {
					usesEnv = true
					privateBotKeys.Store(strings.ToUpper(m[1]), struct{}{})
				}
			}
		}
	}
	for _, v := range n.Content {
		if rememberBotKeys(v) {
			usesEnv = true
		}
	}
	return usesEnv
}

func expandValues(n *yaml.Node) {
	if n.Kind == yaml.ScalarNode && n.ShortTag() == "!!str" && strings.Contains(n.Value, "${") {
		n.Value = string(ExpandEnvVars([]byte(n.Value)))
		// Preserve unquoted boolean and number placeholders for typed config.
		if n.Style == 0 {
			n.Tag = ""
		}
	}
	for i, v := range n.Content {
		if n.Kind != yaml.MappingNode || i%2 == 1 {
			expandValues(v)
		}
	}
}

// FilterBotEnv filters a fresh child environment in place.
func FilterBotEnv(env []string) []string {
	out := env[:0]
	for _, item := range env {
		k, _, _ := strings.Cut(item, "=")
		k = strings.ToUpper(k)
		if strings.HasPrefix(k, "WECOM_") && (strings.HasSuffix(k, "_BOT_ID") || strings.HasSuffix(k, "_BOT_SECRET")) {
			continue
		}
		if _, secret := privateBotKeys.Load(k); secret {
			continue
		}
		out = append(out, item)
	}
	return out
}

// CredentialsPath anchors relative paths to the selected YAML's directory,
// even when the launcher has a different working directory.
func (b BotConfig) CredentialsPath(dir string) string {
	path := ExpandHome(b.CredentialsFile)
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	return path
}

// ValidateCredentialRepair is only for local recovery. The caller supplies the
// other missing files it saw before prompting. Validate every available ID,
// endpoint and policy without returning a partial config to runtime callers.
func (c Config) ValidateCredentialRepair(dir string, missing []int) error {
	c.Bots = slices.Clone(c.Bots)
	pending := make(map[int]bool, len(missing))
	for _, i := range missing {
		if i < 0 || i >= len(c.Bots) {
			return errors.New("invalid credential index")
		}
		b := c.Bots[i]
		if b.BotID != "" || b.BotSecret != "" || b.CredentialsFile == "" || strings.Contains(b.CredentialsFile, "${") {
			return errors.New("invalid credential reference")
		}
		if _, err := os.Lstat(b.CredentialsPath(dir)); !errors.Is(err, os.ErrNotExist) {
			return errors.New("credential file changed during repair")
		}
		pending[i] = true
	}
	for i := range c.Bots {
		if !pending[i] {
			if err := c.Bots[i].loadCredentials(dir); err != nil {
				return err
			}
		}
	}
	return c.validateForRun(pending)
}

// A credential file contains literal values.
func (b *BotConfig) loadCredentials(dir string) error {
	if b.CredentialsFile == "" {
		return nil
	}
	if b.BotID != "" || b.BotSecret != "" {
		return errors.New("credentials_file 与内联 bot_id/bot_secret 只能选一种")
	}
	f, err := os.Open(b.CredentialsPath(dir))
	if err != nil {
		return errors.New("无法打开 credentials_file，请核对文件路径和权限")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil || len(raw) > 65536 {
		return errors.New("无法读取 credentials_file，文件上限 64 KiB")
	}
	var pair struct {
		ID     string `yaml:"bot_id"`
		Secret string `yaml:"bot_secret"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if dec.Decode(&pair) != nil || dec.Decode(&struct{}{}) != io.EOF || strings.TrimSpace(pair.ID) == "" || strings.TrimSpace(pair.Secret) == "" {
		return errors.New("credentials_file 请仅填写非空 bot_id 和 bot_secret")
	}
	b.BotID, b.BotSecret = pair.ID, pair.Secret
	return nil
}
