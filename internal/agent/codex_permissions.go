package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type canonicalCacheResult struct {
	path string
	ok   bool
}

// pathCanonicalizer deduplicates expensive EvalSymlinks / Abs calls within a
// single Codex permission computation pass.
type pathCanonicalizer struct {
	cache map[string]canonicalCacheResult
}

func newPathCanonicalizer() *pathCanonicalizer {
	return &pathCanonicalizer{cache: make(map[string]canonicalCacheResult, 64)}
}

func (c *pathCanonicalizer) canonical(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", false
	}
	key := normalizePathForCompare(p)
	if res, hit := c.cache[key]; hit {
		return res.path, res.ok
	}
	resolved, ok := canonicalPath(p)
	c.cache[key] = canonicalCacheResult{path: resolved, ok: ok}
	if ok {
		c.cache[normalizePathForCompare(resolved)] = canonicalCacheResult{path: resolved, ok: true}
	}
	return resolved, ok
}

func (c *pathCanonicalizer) expandVariants(paths ...string) []string {
	seen := make(map[string]struct{}, len(paths)*2)
	out := make([]string, 0, len(paths)*2)
	add := func(p string) {
		norm := normalizePathForCompare(p)
		if norm == "" {
			return
		}
		if _, ok := seen[norm]; ok {
			return
		}
		seen[norm] = struct{}{}
		out = append(out, p)
	}
	for _, raw := range paths {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if abs, err := filepath.Abs(raw); err == nil {
			add(filepath.Clean(abs))
		} else {
			add(filepath.Clean(raw))
		}
		if realPath, ok := c.canonical(raw); ok {
			add(realPath)
		}
	}
	return out
}

// Native skill discovery never confers write access to executable skills,
// provider homes (which link to login credentials), repositories or OS temp.
func (r TurnRequest) grantCodexWrites(paths map[string]string, user, botDataDir, source, dir string, mirroredSkills map[string]string) {
	r.grantCodexWritesForOS(runtime.GOOS == "windows", paths, user, botDataDir, source, dir, mirroredSkills)
}

func (r TurnRequest) grantCodexWritesForOS(isWindows bool, paths map[string]string, user, botDataDir, source, dir string, mirroredSkills map[string]string) {
	pc := newPathCanonicalizer()
	hidden := pc.expandVariants(collectExcludedSkillPaths(user, source, r.skillPolicy())...)
	if !isWindows {
		for _, active := range mirroredSkills {
			paths[filepath.ToSlash(active)] = "read"
		}
		for _, path := range hidden {
			paths[filepath.ToSlash(path)] = "deny"
		}
	}
	if len(r.StateDirs) == 0 {
		return
	}
	protected := []string{botDataDir, dir, r.WorkDir, r.GroupDir, source,
		filepath.Join(user, ".agents"), filepath.Join(user, ".claude"), filepath.Join(user, ".codex")}
	protected = append(protected, r.ExtraDirs...)
	protected = append(protected, r.SkillDirs...)
	protected = append(protected, hidden...)
	for _, active := range mirroredSkills {
		protected = append(protected, active)
	}
	protected = pc.expandVariants(protected...)
	home, ok := pc.canonical(user)
	if !ok {
		return
	}
	// A development root may contain the entire home. In that one case
	// preserve the explicit dedicated state directory under the real home.
	for _, repo := range pc.expandVariants(append([]string{r.PromptInput.ProjectRoot}, r.ProtectedDirs...)...) {
		if !isPathSameOrAncestor(repo, home) {
			protected = append(protected, repo)
		}
	}
	for _, name := range r.StateDirs {
		if !strings.HasPrefix(name, ".") || name == "." || name == ".." || filepath.Base(name) != name || !filepath.IsLocal(name) {
			continue
		}
		state := filepath.Join(home, name)
		info, err := os.Lstat(state)
		if err != nil || !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			continue
		}
		actual, ok := pc.canonical(state)
		if !ok || normalizePathForCompare(actual) != normalizePathForCompare(state) {
			continue
		}
		safe := true
		for _, root := range protected {
			if pathsOverlap(actual, root) {
				safe = false
				break
			}
		}
		if safe {
			paths[filepath.ToSlash(actual)] = "write"
		}
	}
}
