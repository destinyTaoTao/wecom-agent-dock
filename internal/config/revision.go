package config

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
)

// FileRevisions are hints for the local dashboard, never used to authorize
// an action. Only file metadata is compared. No contents, paths, IDs or
// credential-derived hashes are sent through the status endpoint.
type FileRevisions struct {
	Config      string `json:"config"`
	Credentials string `json:"credentials"`
}

func fileRevision(path string) string {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return fmt.Sprintf("%d/%d", info.ModTime().UnixNano(), info.Size())
}

func (c *Config) credentialRevision(dir string) string {
	h := sha256.New()
	for _, b := range c.Bots {
		if b.CredentialsFile != "" {
			fmt.Fprintln(h, fileRevision(b.CredentialsPath(dir)))
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (c *Config) CurrentFiles(path string) FileRevisions {
	return FileRevisions{Config: fileRevision(path), Credentials: c.credentialRevision(filepath.Dir(path))}
}
