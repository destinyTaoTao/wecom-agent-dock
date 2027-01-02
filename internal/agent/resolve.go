package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

var (
	reCmdDirectExe  = regexp.MustCompile(`"%dp0%\\([^"]+\.exe)"\s+%\*`)
	reCmdNodeScript = regexp.MustCompile(`"%_prog%"\s+"%dp0%\\([^"]+(?:\.(?:js|mjs|cjs)|\\codebuddy))"\s+%\*`)
)

// A node.cmd shim can precede the real runtime on PATH. Resolve the executable
// directly so help probes and actual turns use the same shell-free invocation.
func nodeExecutable() (string, error) {
	if runtime.GOOS == "windows" {
		return exec.LookPath("node.exe")
	}
	return exec.LookPath("node")
}

// ResolveCommand resolves a CLI binary and, on Windows, unwraps npm .cmd shims
// directly to their underlying .exe or [node.exe, script.js] to avoid cmd.exe
// quoting bugs, 8191-char command line limits, and orphan child processes.
func ResolveCommand(binary string) (exe string, prefixArgs []string, err error) {
	// A desktop bundle may provide a Node entry point without a PATH shim.
	if filepath.IsAbs(binary) && strings.EqualFold(filepath.Ext(binary), ".cjs") {
		if info, err := os.Stat(binary); err != nil {
			return "", nil, err
		} else if !info.Mode().IsRegular() {
			return "", nil, os.ErrInvalid
		}
		node, err := nodeExecutable()
		return node, []string{binary}, err
	}
	path, err := exec.LookPath(binary)
	if err != nil {
		return "", nil, err
	}
	if runtime.GOOS != "windows" {
		return path, nil, nil
	}
	ext := strings.ToLower(filepath.Ext(path))
	if ext != ".cmd" && ext != ".bat" {
		return path, nil, nil
	}
	raw, readErr := os.ReadFile(path)
	if readErr != nil {
		return path, nil, nil
	}
	content := string(raw)
	dir := filepath.Dir(path)

	if m := reCmdDirectExe.FindStringSubmatch(content); len(m) == 2 {
		candidate := filepath.Join(dir, m[1])
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			return candidate, nil, nil
		}
	}
	if m := reCmdNodeScript.FindStringSubmatch(content); len(m) == 2 {
		script := filepath.Join(dir, m[1])
		if info, statErr := os.Stat(script); statErr == nil && !info.IsDir() {
			nodeBin := filepath.Join(dir, "node.exe")
			if _, statErr := os.Stat(nodeBin); statErr != nil {
				if looked, lookErr := nodeExecutable(); lookErr == nil {
					nodeBin = looked
				} else {
					return path, nil, nil
				}
			}
			return nodeBin, []string{script}, nil
		}
	}
	return path, nil, nil
}

// MergeEnv merges extra key=value pairs onto baseEnv (case-insensitive on Windows),
// treating the security deny list as case-insensitive on every platform.
func MergeEnv(baseEnv []string, dropKeys []string, overrides map[string]string) []string {
	drop := make(map[string]bool, len(dropKeys))
	for _, k := range dropKeys {
		drop[strings.ToUpper(k)] = true
	}
	over := make(map[string]string, len(overrides))
	for k, v := range overrides {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			continue
		}
		over[envKeyNorm(k)] = k + "=" + v
	}

	out := make([]string, 0, len(baseEnv)+len(overrides))
	seen := make(map[string]bool, len(baseEnv))
	for _, entry := range baseEnv {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		nk := envKeyNorm(k)
		if drop[strings.ToUpper(nk)] {
			continue
		}
		if repl, has := over[nk]; has {
			out = append(out, repl)
			seen[nk] = true
			continue
		}
		out = append(out, entry)
		seen[nk] = true
	}
	for nk, kv := range over {
		if !seen[nk] && !drop[strings.ToUpper(nk)] {
			out = append(out, kv)
		}
	}
	return out
}

func envKeyNorm(k string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(k)
	}
	return k
}
