package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

var (
	errSkillChanged  = errors.New("skill code differs from reviewed version")
	errQueryTooLarge = errors.New("query result exceeds limit")
)

// InspectSkillCode reads executable material without importing it. Directory
// selection is identical to the native skill mirror. Never resolve arbitrary
// user-provided paths or use pack contents as a source of code.
func InspectSkillCode(c *config.Config, name string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || !config.ValidSkillPattern(name) || strings.Contains(name, "*") {
		return "", fs.ErrInvalid
	}
	all, entries := scanLiveSkillsCached(home, c.Agents.Codex.CodexHome)
	dir := scopedSkillPolicy(c, []string{name}).visibleSkills(all, entries)[name]
	if dir == "" {
		return "", fs.ErrNotExist
	}
	return skillCodeHash(dir)
}

// Pin helpers too, including new files shadowing Python imports. Bytecode
// caches are redirected to a fresh directory on every pinned invocation.
// The host, interpreter, dependencies and skill configuration remain trusted.
func skillCodeHash(dir string) (string, error) {
	real, ok := canonicalPath(dir)
	if !ok || normalizePathForCompare(real) != normalizePathForCompare(dir) {
		return "", errSkillChanged
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", errSkillChanged
	}
	defer root.Close()
	h := sha256.New()
	left := int64(32 << 20)
	files, entries := 0, 0
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, e error) error {
		entries++
		if e != nil || entries > 12000 || d.Type()&os.ModeSymlink != 0 {
			return errSkillChanged
		}
		if d.IsDir() {
			if d.Name() == "__pycache__" {
				return fs.SkipDir
			}
			return nil
		}
		switch strings.ToLower(filepath.Ext(name)) {
		case ".pyc", ".pyo":
			return errSkillChanged
		case ".py", ".pyw", ".pyd", ".so", ".dll", ".exe", ".cmd", ".bat", ".sh", ".ps1", ".js", ".mjs", ".cjs":
		default:
			return nil
		}
		info, e := d.Info()
		if e != nil || !info.Mode().IsRegular() || info.Size() > left {
			return errSkillChanged
		}
		f, e := root.Open(filepath.FromSlash(name))
		if e != nil {
			return errSkillChanged
		}
		defer f.Close()
		fmt.Fprintf(h, "%d:%s:%d:", len(name), name, info.Size())
		n, e := io.Copy(h, io.LimitReader(f, info.Size()+1))
		if e != nil || n != info.Size() {
			return errSkillChanged
		}
		left -= n
		files++
		return nil
	})
	if err != nil || files == 0 {
		return "", errSkillChanged
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func queryScopes(mcp map[string]config.ReadOnlyServer) map[string]bool {
	allowed := map[string]bool{}
	for _, s := range mcp {
		if len(s.Scopes) > 0 {
			allowed[strings.ToLower(strings.TrimSpace(s.Scopes[0]))] = true
		}
	}
	return allowed
}

// Do not advertise environments excluded by the current question or previous
// turn routing. Enforce the same boundary at call time even on warm sessions.
func queryParams(q config.TrustedQuery, scopes map[string]bool) (map[string]config.QueryParam, bool) {
	params := maps.Clone(q.Params)
	for k, p := range params {
		if p.Type != "environment" {
			continue
		}
		p.Values = slices.DeleteFunc(slices.Clone(p.Values), func(v string) bool { return !scopes[strings.ToLower(v)] })
		if len(p.Values) == 0 {
			return nil, false
		}
		params[k] = p
	}
	return params, true
}
func (t *turnFiles) allowsQuery(q config.TrustedQuery, values map[string]string) bool {
	if t == nil || !t.trusted || q.AdminOnly && !t.admin {
		return false
	}
	for key, p := range q.Params {
		if p.Type == "environment" && !t.scopes[strings.ToLower(values[key])] {
			return false
		}
	}
	return true
}

func skillEntry(dir string, q config.TrustedQuery) (string, error) {
	entry := filepath.Join(dir, filepath.FromSlash(q.Script))
	real, ok := canonicalPath(entry)
	info, err := os.Lstat(entry)
	if !ok || err != nil || !info.Mode().IsRegular() || normalizePathForCompare(real) != normalizePathForCompare(entry) || !isPathSameOrAncestor(dir, real) {
		return "", errQueryUnavailable
	}
	return real, nil
}

func runSkillQuery(ctx context.Context, id [32]byte, tool, dir string, q config.TrustedQuery, values map[string]string, drop []string) (text string, err error) {
	defer auditLookup(id, tool, &err)()
	binary, args, err := skillCommand(dir, q, values)
	if err != nil {
		return "", err
	}
	if q.CodeSHA256 == "" {
		return runBoundedLookup(ctx, binary, dir, args, drop, nil)
	}
	hash, err := skillCodeHash(dir)
	if err != nil || hash != q.CodeSHA256 {
		return "", errSkillChanged
	}
	work, err := os.MkdirTemp("", "dock-lookup-")
	if err != nil {
		return "", errQueryUnavailable
	}
	defer func() {
		if e := os.RemoveAll(work); e != nil && err == nil {
			text, err = "", errQueryUnavailable
		}
	}()
	output := ""
	if q.OutputJSON {
		output = filepath.Join(work, "evidence.json")
		// Global options must precede argparse subcommands.
		args = slices.Insert(args, 4, "--out", output)
	}
	args = append([]string{"-E", "-X", "pycache_prefix=" + filepath.Join(work, "cache")}, args...)
	return lookupProcess(ctx, binary, dir, args, drop, nil, lookupOptions{output: output, reportStatus: q.ReportStatus})
}

func readEvidence(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errQueryUnavailable
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errQueryUnavailable
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if len(data) > 1<<20 {
		return nil, errQueryTooLarge
	}
	if err != nil || !json.Valid(data) {
		return nil, errQueryUnavailable
	}
	return data, nil
}
