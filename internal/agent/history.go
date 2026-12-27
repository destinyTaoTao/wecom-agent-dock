package agent

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Only the project roots selected by the bot may invoke Git. Do not discover
// a repository above the root or follow .git pointers in scanned directories.
// The bot separately verifies the identity and revision of group checkouts.
func (s readScope) gitHistory(ctx context.Context, args map[string]string) (string, error) {
	root, rel, err := s.open(args["path"])
	if err != nil {
		return "", err
	}
	defer root.Close()
	dir := root.Name()
	if rel != "." || !slices.Contains(s.projects, dir) {
		return "", fs.ErrPermission
	}
	meta, err := root.Lstat(".git")
	if err != nil || !meta.IsDir() && !(meta.Mode().IsRegular() && filepath.Dir(dir) == s.worktrees) {
		return "", fs.ErrPermission
	}
	flags := []string{"--no-pager", "--no-optional-locks", "--no-replace-objects", "--no-lazy-fetch", "--literal-pathspecs",
		"--git-dir=" + filepath.Join(dir, ".git"), "--work-tree=" + dir,
		"-c", "core.fsmonitor=false", "-c", "log.showSignature=false",
		"log", "--max-count=20", "--format=%h %cs %s", "--no-color", "--no-decorate", "--no-notes",
		"--no-show-signature", "--no-ext-diff", "--no-textconv", "HEAD", "--"}
	if file := args["file"]; file != "" {
		if !filepath.IsLocal(file) {
			return "", fs.ErrPermission
		}
		target, name, err := s.open(filepath.Join(dir, file))
		if err != nil {
			return "", err
		}
		defer target.Close()
		st, err := target.Lstat(name)
		if err != nil || target.Name() != dir || !st.Mode().IsRegular() {
			return "", fs.ErrPermission
		}
		flags = append(flags, filepath.ToSlash(name))
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	text, err := runBoundedLookup(ctx, "git", dir, flags, nil, map[string]string{
		"GIT_TERMINAL_PROMPT": "0", "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull,
		"GIT_ALLOW_PROTOCOL": "", "GIT_NO_LAZY_FETCH": "1",
	})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" {
		return "当前提交历史里没有匹配记录。", nil
	}
	return text, nil
}
