// Package testcli isolates installed CLI smoke tests from the developer's
// actual credentials, tools and settings. Only use in serial tests.
package testcli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func Isolate(t testing.TB, home string) {
	t.Helper()
	// Keep OS and executable paths, not the operator's model/MCP settings.
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		switch strings.ToUpper(k) {
		case "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY":
			// The model endpoint may require the same outbound proxy as the CLI.
			continue
		case "PATH", "PATHEXT", "SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "TEMP", "TMP", "TMPDIR", "COMSPEC", "LANG", "PROGRAMDATA", "PROGRAMFILES", "PROGRAMFILES(X86)", "PROCESSOR_ARCHITECTURE", "USERNAME", "USER", "CLAUDE_CODE_GIT_BASH_PATH", "TERM":
			continue
		}
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal("could not clear test environment")
		}
	}
	for _, k := range []string{"HOME", "USERPROFILE"} {
		t.Setenv(k, home)
	}
	for _, k := range []string{"APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		path := filepath.Join(home, k)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(k, path)
	}
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("NO_PROXY", "localhost,127.0.0.1,"+os.Getenv("NO_PROXY"))
	t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
}
