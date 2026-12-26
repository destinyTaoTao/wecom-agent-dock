package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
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

// grantCodexWrites is the only place that expands a trusted group's write scope.
// It receives the actual mirror for this session, not the entire skill root.
func (r TurnRequest) grantCodexWrites(paths map[string]string, user, botDataDir, source, dir string, mirroredSkills map[string]string) {
	r.grantCodexWritesForOS(runtime.GOOS == "windows", paths, user, botDataDir, source, dir, mirroredSkills)
}

func (r TurnRequest) grantCodexWritesForOS(isWindows bool, paths map[string]string, user, botDataDir, source, dir string, mirroredSkills map[string]string) {
	pc := newPathCanonicalizer()

	// Parent/container roots may host legitimate writable subdirs (single
	// mirrored skills, configured runtime state, isolated CODEX_HOME), so block only
	// grants that equal or enclose these containers as a whole.
	noEncloseContainers := pc.expandVariants(
		user,
		botDataDir,
		source,
		filepath.Join(user, ".agents"),
		filepath.Join(user, ".agents", "skills"),
		filepath.Join(source, "skills"),
		filepath.Join(user, ".claude"),
		filepath.Join(user, ".claude", "skills"),
		filepath.Join(botDataDir, "private"),
	)
	// Strictly read-only core trees (all groups & their worktrees/docs, active
	// repos/worktrees, related business dirs, curated restricted skills, and all
	// ungranted hidden skills) must never be equal to, ancestors of, OR descendants
	// of any write grant — including isolated CODEX_HOME.
	hiddenSkillRaw := collectExcludedSkillPaths(user, source, r.skillPolicy())
	hiddenSkillVariants := pc.expandVariants(hiddenSkillRaw...)
	coreRaw := []string{
		filepath.Join(botDataDir, "groups"),
		r.GroupDir,
		r.WorkDir,
		filepath.Join(botDataDir, "skills"),
	}
	coreRaw = append(coreRaw, r.ExtraDirs...)
	coreRaw = append(coreRaw, hiddenSkillRaw...)
	coreReadOnlyTrees := pc.expandVariants(coreRaw...)

	// On macOS/Linux, explicitly mark every ungranted hidden skill path as "deny"
	// so even symlinks resolving outside user home stay physically unreadable.
	if !isWindows {
		for _, hp := range hiddenSkillVariants {
			paths[filepath.ToSlash(hp)] = "deny"
		}
	}

	// Business repository roots (bound/configured origins and ProjectRoot) must
	// ALWAYS stay protected even when botDataDir OR the user's home directory
	// sits inside a repository root. Only explicitly narrowed runtime targets
	// (this turn's non-symlink isolated CODEX_HOME under <botDataDir>/private,
	// real non-symlink runtime state directories, real non-redirected skills strictly
	// inside canonical user skill roots, and non-symlink standard user temp dir
	// when a repo encloses user home) may receive targeted write grants; business
	// subtrees and symlinks pointing into them are always denied.
	var repoRaw []string
	for _, pd := range r.ProtectedDirs {
		if pd = strings.TrimSpace(pd); pd != "" {
			repoRaw = append(repoRaw, pd)
		}
	}
	if pr := strings.TrimSpace(r.PromptInput.ProjectRoot); pr != "" {
		repoRaw = append(repoRaw, pr)
	}
	repoReadOnlyTrees := pc.expandVariants(repoRaw...)
	privateRootVariants := pc.expandVariants(filepath.Join(botDataDir, "private"))
	userReal, userRealOK := pc.canonical(user)
	userVariants := pc.expandVariants(user)

	isStrictDescendantOfAny := func(p string, roots []string) bool {
		normP := normalizePathForCompare(p)
		if normP == "" {
			return false
		}
		for _, root := range roots {
			normRoot := normalizePathForCompare(root)
			if normRoot != "" && normP != normRoot && isPathSameOrAncestor(normRoot, normP) {
				return true
			}
		}
		return false
	}
	isEqualToAny := func(p string, targets []string) bool {
		normP := normalizePathForCompare(p)
		if normP == "" {
			return false
		}
		for _, t := range targets {
			if normT := normalizePathForCompare(t); normT != "" && normP == normT {
				return true
			}
		}
		return false
	}

	var trustedUserSkillRoots []string
	var trustedUserStateDirs []string
	var trustedUserTempRoots []string
	if userRealOK {
		for _, rel := range [][]string{
			{".agents", "skills"},
			{".codex", "skills"},
			{".claude", "skills"},
		} {
			expected := filepath.Clean(filepath.Join(append([]string{userReal}, rel...)...))
			if realRoot, ok := pc.canonical(expected); ok && normalizePathForCompare(realRoot) == normalizePathForCompare(expected) {
				trustedUserSkillRoots = append(trustedUserSkillRoots, realRoot)
			}
		}
		if srcReal, ok := pc.canonical(source); ok && isPathSameOrAncestor(userReal, srcReal) {
			expected := filepath.Clean(filepath.Join(srcReal, "skills"))
			if realRoot, ok := pc.canonical(expected); ok && normalizePathForCompare(realRoot) == normalizePathForCompare(expected) {
				trustedUserSkillRoots = append(trustedUserSkillRoots, realRoot)
			}
		}
		for _, name := range r.StateDirs {
			expected := filepath.Clean(filepath.Join(userReal, name))
			if realState, ok := pc.canonical(expected); ok && normalizePathForCompare(realState) == normalizePathForCompare(expected) {
				trustedUserStateDirs = append(trustedUserStateDirs, realState)
			}
		}
		expectedUserTmp := filepath.Clean(filepath.Join(userReal, "AppData", "Local", "Temp"))
		if realTmp, ok := pc.canonical(expectedUserTmp); ok && normalizePathForCompare(realTmp) == normalizePathForCompare(expectedUserTmp) {
			trustedUserTempRoots = append(trustedUserTempRoots, realTmp)
		}
	}

	repoEnclosesUser := func(repo string) bool {
		for _, uv := range userVariants {
			if isPathSameOrAncestor(repo, uv) {
				return true
			}
		}
		return false
	}

	type writeCandidateKind int
	const (
		candKindPrivateHome writeCandidateKind = iota
		candKindTemp
		candKindUserState
		candKindSkill
	)

	violatesProtection := func(absWP, realWP string, kind writeCandidateKind) bool {
		for _, container := range noEncloseContainers {
			if isPathSameOrAncestor(absWP, container) || isPathSameOrAncestor(realWP, container) {
				return true
			}
		}
		for _, prot := range coreReadOnlyTrees {
			if pathsOverlap(absWP, prot) || pathsOverlap(realWP, prot) {
				return true
			}
		}
		for _, repo := range repoReadOnlyTrees {
			if !pathsOverlap(absWP, repo) && !pathsOverlap(realWP, repo) {
				continue
			}
			// Never grant write to a path equal to or enclosing any protected repo root.
			if isPathSameOrAncestor(absWP, repo) || isPathSameOrAncestor(realWP, repo) {
				return true
			}
			switch kind {
			case candKindPrivateHome:
				if !isStrictDescendantOfAny(absWP, privateRootVariants) || !isStrictDescendantOfAny(realWP, privateRootVariants) {
					return true
				}
			case candKindUserState:
				if !repoEnclosesUser(repo) || !isEqualToAny(realWP, trustedUserStateDirs) {
					return true
				}
			case candKindSkill:
				if !repoEnclosesUser(repo) || !isStrictDescendantOfAny(realWP, trustedUserSkillRoots) {
					return true
				}
			case candKindTemp:
				if !repoEnclosesUser(repo) || (!isEqualToAny(realWP, trustedUserTempRoots) && !isStrictDescendantOfAny(realWP, trustedUserTempRoots)) {
					return true
				}
				if info, err := os.Lstat(absWP); err != nil || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
					return true
				}
			default:
				return true
			}
		}
		return false
	}

	// Permit writes to runtime state/temp dirs AND every active mirrored
	// (allowed / granted) self-learning skill directory whose resolved real path
	// stays strictly outside all protected business trees.
	type writeCandidate struct {
		path          string
		kind          writeCandidateKind
		rejectSymlink bool
	}
	writeCandidates := []writeCandidate{
		{path: dir, kind: candKindPrivateHome, rejectSymlink: true},
	}
	// Unix temp directories may be shared by all users. The provider uses
	// its own <CODEX_HOME>/tmp there, covered by the private home grant.
	if isWindows {
		writeCandidates = append(writeCandidates, writeCandidate{path: os.TempDir(), kind: candKindTemp})
	}
	for _, name := range r.StateDirs {
		writeCandidates = append(writeCandidates, writeCandidate{path: filepath.Join(user, name), kind: candKindUserState, rejectSymlink: true})
	}
	skillNames := make([]string, 0, len(mirroredSkills))
	for name := range mirroredSkills {
		skillNames = append(skillNames, name)
	}
	slices.Sort(skillNames)
	for _, name := range skillNames {
		writeCandidates = append(writeCandidates, writeCandidate{
			path:          mirroredSkills[name],
			kind:          candKindSkill,
			rejectSymlink: false,
		})
	}
	for _, cand := range writeCandidates {
		wp := strings.TrimSpace(cand.path)
		if wp == "" {
			continue
		}
		absWP, aerr := filepath.Abs(wp)
		if aerr != nil {
			continue
		}
		absWP = filepath.Clean(absWP)
		if cand.rejectSymlink {
			info, statErr := os.Lstat(absWP)
			if statErr != nil || !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				continue
			}
		}
		realWP, ok := pc.canonical(absWP)
		if !ok {
			continue
		}
		if info, statErr := os.Stat(realWP); statErr != nil || !info.IsDir() {
			continue
		}
		if violatesProtection(absWP, realWP, cand.kind) {
			continue
		}
		paths[filepath.ToSlash(realWP)] = "write"
	}
}
