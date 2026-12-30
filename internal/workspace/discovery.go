package workspace

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

const (
	maxProjectDepth   = 4
	maxProjectDirs    = 3000
	maxProjectEntries = 40000
	maxProjects       = 512
)

// ProjectDirectory checks both the supplied path and its filesystem target.
// The profile and its hidden state trees (including other bot instances) are
// never project locations, even when selected through an ancestor symlink.
func ProjectDirectory(path string) (string, bool) {
	allowed := func(path, home string) bool {
		if !filepath.IsAbs(path) || filepath.Dir(path) == path {
			return false
		}
		rel, err := filepath.Rel(home, path)
		return err != nil || !filepath.IsLocal(rel) || !strings.HasPrefix(rel, ".")
	}
	home, _ := os.UserHomeDir()
	path = filepath.Clean(path)
	if !allowed(path, home) {
		return "", false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	return real, allowed(real, home)
}

// ProjectSearchRoots returns only conventional local development directories
// when project_root is unset. Never start a scan at a drive or profile root.
func ProjectSearchRoots(explicit string) []string {
	var candidates []string
	if explicit != "" {
		candidates = []string{explicit}
	} else {
		if home, e := os.UserHomeDir(); e == nil {
			for _, name := range []string{"projects", "project", "code", "workspace", "repos", "src", "source/repos", "go/src"} {
				candidates = append(candidates, filepath.Join(home, filepath.FromSlash(name)))
			}
		}
		for _, volume := range fixedVolumes() {
			for _, name := range []string{"project", "projects", "code", "workspace", "repos"} {
				candidates = append(candidates, filepath.Join(volume, name))
			}
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, candidate := range candidates {
		abs, err := filepath.Abs(candidate)
		if err != nil {
			continue
		}
		real, ok := ProjectDirectory(abs)
		if !ok || !regularDir(abs) || seen[normalizeCachePath(real)] {
			continue
		}
		seen[normalizeCachePath(real)] = true
		out = append(out, real)
	}
	slices.Sort(out)
	return out
}

func regularDir(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.IsDir() && st.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0
}

func projectNameAllowed(name string) bool {
	if len(name) == 0 || len(name) > 160 || strings.HasPrefix(name, ".") || strings.TrimSpace(name) != name {
		return false
	}
	for _, r := range name {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(" ._()+-", r)) {
			return false
		}
	}
	switch strings.ToLower(name) {
	case "node_modules", "vendor", "dist", "build", "out", "target", "bin", "obj", "tmp", "temp", "private", "secrets", "groups", "credentials", "__pycache__", "venv", "cache", "appdata", "programdata", "windows":
		return false
	}
	return true
}

func gitMarker(dir string) bool {
	st, e := os.Lstat(filepath.Join(dir, ".git"))
	return e == nil && st.Mode()&(os.ModeIrregular|os.ModeSymlink) == 0 && (st.IsDir() || st.Mode().IsRegular())
}

func withinDir(dir, path string) bool {
	rel, e := filepath.Rel(dir, path)
	return e == nil && filepath.IsLocal(rel)
}

// IsDiscoveredProject revalidates a cached candidate before it can be bound.
// Treat a redirected directory, removed checkout or changed root as stale.
func IsDiscoveredProject(roots []string, dataDir, path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || withinDir(dataDir, path) || withinDir(path, dataDir) {
		return false
	}
	for _, root := range roots {
		rel, err := filepath.Rel(root, path)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		if _, ok := ProjectDirectory(root); !ok || !regularDir(root) {
			continue
		}
		if rel != "." {
			parts := strings.Split(filepath.ToSlash(rel), "/")
			if len(parts) > maxProjectDepth {
				continue
			}
			dir := root
			for _, part := range parts {
				dir = filepath.Join(dir, part)
				if !projectNameAllowed(part) || !regularDir(dir) {
					return false
				}
			}
		}
		return projectNameAllowed(filepath.Base(path)) && gitMarker(path)
	}
	return false
}

// DiscoverProjects performs a bounded breadth-first scan. No Git process,
// hooks, remote operations or repository file contents are needed.
func DiscoverProjects(ctx context.Context, roots []string, dataDir string) (paths []string, partial bool) {
	type node struct {
		dir   string
		depth int
	}
	queue := make([]node, 0, len(roots))
	for _, root := range roots {
		if _, ok := ProjectDirectory(root); ok {
			queue = append(queue, node{dir: root})
		}
	}
	seen := map[string]bool{}
	entries := 0
	for len(queue) > 0 {
		if ctx.Err() != nil || len(seen) >= maxProjectDirs || len(paths) >= maxProjects || entries >= maxProjectEntries {
			partial = true
			break
		}
		item := queue[0]
		queue = queue[1:]
		key := normalizeCachePath(item.dir)
		if seen[key] || withinDir(dataDir, item.dir) || !regularDir(item.dir) {
			continue
		}
		seen[key] = true
		if gitMarker(item.dir) {
			if projectNameAllowed(filepath.Base(item.dir)) && !withinDir(item.dir, dataDir) {
				paths = append(paths, item.dir)
			}
			continue
		}
		if item.depth == maxProjectDepth {
			continue
		}
		dir, err := os.Open(item.dir)
		if err != nil {
			partial = true
			continue
		}
		for entries < maxProjectEntries {
			if ctx.Err() != nil {
				partial = true
				break
			}
			page, e := dir.ReadDir(128)
			entries += len(page)
			for _, entry := range page {
				if !entry.IsDir() || entry.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 || !projectNameAllowed(entry.Name()) {
					continue
				}
				if len(seen)+len(queue) >= maxProjectDirs {
					partial = true
					break
				}
				queue = append(queue, node{filepath.Join(item.dir, entry.Name()), item.depth + 1})
			}
			if e != nil {
				partial = partial || e != io.EOF
				break
			}
		}
		_ = dir.Close()
		if entries >= maxProjectEntries {
			partial = true
		}
	}
	slices.Sort(paths)
	return paths, partial
}
