package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

const catalogKey = "local-projects-v2"

var errProjectNotFound = errors.New("未找到仓库别名")
var errPartialNoCandidate = errors.New("项目扫描未完成，暂未找到匹配仓库，请配置 repos 别名")

// ProjectInfo is private installation metadata. Only Alias may be listed in chat.
type ProjectInfo struct {
	Alias  string `json:"alias"`
	Path   string `json:"path"`
	Remote string `json:"remote,omitempty"`
}

type projectSnapshot struct {
	Roots    []string
	Projects []ProjectInfo
	Scanned  int64
	Partial  bool
}

type projectCatalog struct {
	mu       sync.Mutex
	cfg      *config.Config
	snapshot projectSnapshot
	drafts   map[descriptionOwner]*descriptionDraft
}

func (c projectSnapshot) fresh() bool {
	age := time.Since(time.Unix(c.Scanned, 0))
	return age >= 0 && age < 10*time.Minute
}

func projectAlias(path string) string {
	return strings.Join(strings.Fields(filepath.Base(path)), "-")
}

// ScanProjects refreshes the same private catalog used by /project scan.
// No group, account or CLI connection is needed for local setup.
func ScanProjects(ctx context.Context, cfg *config.Config, st *store.Store) ([]ProjectInfo, bool, error) {
	if cfg == nil || st == nil {
		return nil, false, errors.New("缺少项目扫描配置或状态库")
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	next, err := scanCatalog(ctx, cfg, st, workspace.ProjectSearchRoots(cfg.ProjectRoot))
	return next.Projects, next.Partial, err
}

func scanCatalog(ctx context.Context, cfg *config.Config, st *store.Store, roots []string) (projectSnapshot, error) {
	scanCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	paths, partial := workspace.DiscoverProjects(scanCtx, roots, cfg.DataDir)
	next := projectSnapshot{Roots: roots, Partial: partial || cfg.ProjectRoot != "" && len(roots) == 0}
	for _, path := range paths {
		project := ProjectInfo{Alias: projectAlias(path), Path: path}
		// Keep paths already found if the budget runs out. Origin is optional.
		if scanCtx.Err() == nil {
			project.Remote = workspace.ProjectOrigin(roots, path)
		}
		next.Projects = append(next.Projects, project)
	}
	// A cancelled setup must not replace a usable index with a partial one.
	if err := ctx.Err(); err != nil {
		next.Partial = true
		return next, err
	}
	next.Scanned = time.Now().Unix()
	if next.Partial {
		// A partial first scan is useful. A later one must not evict a
		// complete private index, even when the other process wrote it.
		raw, err := st.GetKV(catalogKey)
		var saved projectSnapshot
		if err != nil || raw != "" && len(raw) <= 2<<20 && json.Unmarshal([]byte(raw), &saved) == nil && !saved.Partial {
			return next, err
		}
	}
	data, err := json.Marshal(next)
	if err == nil {
		err = st.SetKV(catalogKey, string(data))
	}
	return next, err
}

func (s projectSnapshot) valid(roots []string, dataDir string) bool {
	if !s.fresh() || !slices.Equal(roots, s.Roots) || len(s.Projects) > 512 {
		return false
	}
	for _, project := range s.Projects {
		if project.Alias != projectAlias(project.Path) || project.Remote != workspace.SafeProjectOrigin(project.Remote) ||
			!workspace.IsDiscoveredProject(roots, dataDir, project.Path) {
			return false
		}
	}
	return true
}

// Serialize refreshes, not queries against an agent.
func (b *Bot) catalog(cfg *config.Config, force bool) (projectSnapshot, error) {
	c := &b.projectIndex
	c.mu.Lock()
	defer c.mu.Unlock()
	if !force && c.cfg == cfg && c.snapshot.fresh() {
		return c.snapshot, nil
	}
	roots := workspace.ProjectSearchRoots(cfg.ProjectRoot)
	if c.cfg == nil && !force {
		var saved projectSnapshot
		raw, err := b.store.GetKV(catalogKey)
		if err == nil && raw != "" && len(raw) <= 2<<20 && json.Unmarshal([]byte(raw), &saved) == nil && saved.valid(roots, cfg.DataDir) {
			c.cfg = cfg
			c.snapshot = saved
			return saved, nil
		}
	}
	next, err := scanCatalog(context.Background(), cfg, b.store, roots)
	if next.Partial && c.cfg == cfg && c.snapshot.fresh() && slices.Equal(c.snapshot.Roots, roots) {
		// Keep the previous paths until expiry, but uniqueness is no longer
		// established. Explicit aliases remain usable.
		c.snapshot.Partial = true
	} else {
		c.snapshot = next
	}
	c.cfg = cfg
	if err != nil {
		slog.Warn("project discovery persistence failed", "count", len(next.Projects))
	}
	return next, err
}

func configuredProject(cfg *config.Config, path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", errors.New("仓库路径无效")
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", errors.New("配置的项目目录不存在")
	}
	if st, e := os.Stat(real); e != nil || !st.IsDir() {
		return "", errors.New("配置的项目目录不存在")
	}
	if !safeProjectDir(cfg, abs) {
		return "", errors.New("项目目录与个人或机器人私有目录冲突")
	}
	return real, nil
}

func (b *Bot) resolveProject(cfg *config.Config, alias string) (string, error) {
	alias = strings.TrimSpace(alias)
	if alias == "" || !filepath.IsLocal(alias) || strings.ContainsAny(alias, "/\\:") || strings.HasPrefix(alias, ".") {
		return "", errors.New("无效的仓库别名")
	}
	// Only explicit mappings can override a duplicate or incomplete index.
	var explicit string
	for name, path := range cfg.Repos {
		if strings.EqualFold(name, alias) {
			if explicit != "" {
				return "", errors.New("repos 存在同名别名，忽略大小写后必须唯一")
			}
			explicit = path
		}
	}
	if explicit != "" {
		return configuredProject(cfg, explicit)
	}
	snap, _ := b.catalog(cfg, false)
	var found string
	// Account for the previous root/alias or repo_patterns choice. Discovery
	// must never silently move an existing alias to a different project.
	if path, ok := cfg.ResolveRepoAlias(alias); ok {
		var err error
		if found, err = configuredProject(cfg, path); err != nil {
			return "", err
		}
	}
	for _, project := range snap.Projects {
		if !strings.EqualFold(project.Alias, alias) && !strings.EqualFold(filepath.Base(project.Path), alias) {
			continue
		}
		if !workspace.IsDiscoveredProject(snap.Roots, cfg.DataDir, project.Path) {
			return "", errors.New("项目目录已变化，请用 /project scan 刷新")
		}
		if found != "" && normalizeRepoSyncKey(found) != normalizeRepoSyncKey(project.Path) {
			return "", fmt.Errorf("有多个同名仓库 %s，请在 repos 中指定唯一别名", alias)
		}
		found = project.Path
	}
	if snap.Partial {
		if found == "" {
			return "", errPartialNoCandidate
		}
		return "", errors.New("项目扫描未完成，无法确认名称唯一，请配置 repos 别名")
	}
	if found == "" {
		return "", fmt.Errorf("%w %s，可用 /project scan 刷新", errProjectNotFound, alias)
	}
	return found, nil
}

func (s projectSnapshot) readPaths(cfg *config.Config) []string {
	// The scan TTL avoids directory enumeration. It must not extend a read
	// grant to a path that has stopped being a checkout in the meantime.
	var paths []string
	for _, project := range s.Projects {
		if workspace.IsDiscoveredProject(s.Roots, cfg.DataDir, project.Path) {
			paths = append(paths, project.Path)
		}
	}
	// Explicitly configured non-Git projects inside the selected root
	// remain usable. An alias outside it requires a deliberate binding.
	if cfg.ProjectRoot != "" {
		for _, p := range cfg.Repos {
			if rel, e := filepath.Rel(cfg.ProjectRoot, p); e == nil && filepath.IsLocal(rel) && !slices.Contains(paths, p) {
				if st, err := os.Stat(p); err == nil && st.IsDir() && safeProjectDir(cfg, p) {
					paths = append(paths, p)
				}
			}
		}
		slices.Sort(paths)
	}
	return paths
}

// Keep the visible list short. Projects explicitly named in a question or
// the group's notes take priority without changing the session's read scope.
func (b *Bot) projectHints(paths []string, text string, group bool) ([]string, []string) {
	low := strings.ToLower(text)
	mentioned := func(p string) bool {
		return strings.Contains(low, strings.ToLower(filepath.Base(p))) || strings.Contains(low, strings.ToLower(projectAlias(p)))
	}
	var notes map[string]projectDescription
	if group && len(paths) > 0 {
		b.projectIndex.mu.Lock()
		snap := b.projectIndex.snapshot
		b.projectIndex.mu.Unlock()
		notes = b.matchingDescriptions(snap, func(p string, note projectDescription) bool {
			return mentioned(p) || note.matches(low)
		})
	}
	var first, rest, summaries []string
	for _, p := range paths {
		if note, ok := notes[p]; ok || mentioned(p) {
			first = append(first, p)
			if len(first) <= 60 && len(summaries) < 3 && note.Summary != "" {
				summaries = append(summaries, projectAlias(p)+" "+note.display())
			}
		} else {
			rest = append(rest, p)
		}
	}
	ordered := append(first, rest...)
	return ordered[:min(len(ordered), 60)], summaries
}

func (b *Bot) projectSearch(cfg *config.Config, term string, refresh bool) string {
	snap, err := b.catalog(cfg, refresh)
	term = strings.ToLower(term)
	matchesName := func(p string) bool {
		return strings.Contains(strings.ToLower(projectAlias(p)), term) || strings.Contains(strings.ToLower(filepath.Base(p)), term)
	}
	var notes map[string]projectDescription
	if term != "" {
		notes = b.matchingDescriptions(snap, func(p string, note projectDescription) bool {
			return matchesName(p) || strings.Contains(strings.ToLower(note.display()), term)
		})
	}
	matched := 0
	stale := false
	var out strings.Builder
	counts := make(map[string]int)
	for _, project := range snap.Projects {
		counts[strings.ToLower(project.Alias)]++
	}
	for _, project := range snap.Projects {
		key := strings.ToLower(project.Alias)
		note, ok := notes[project.Path]
		if !ok && !matchesName(project.Path) {
			continue
		}
		if !workspace.IsDiscoveredProject(snap.Roots, cfg.DataDir, project.Path) {
			stale = true
			continue
		}
		matched++
		if matched <= 25 {
			fmt.Fprintf(&out, "\n- %s", project.Alias)
			if counts[key] > 1 {
				out.WriteString("（同名，请在 repos 中指定唯一别名）")
			}
			if term != "" && note.Summary != "" {
				out.WriteString(" " + note.display())
			}
		}
	}
	if matched > 25 {
		out.WriteString("\n仅列前 25 个，用 /project search <keyword> 缩小范围。")
	}
	if stale {
		out.WriteString("\n部分项目目录已变化，请用 /project scan 刷新。")
	}
	if snap.Partial {
		out.WriteString("\n有目录未扫描完，绑定时请使用配置中的明确别名。")
	}
	if err != nil {
		out.WriteString("\n索引暂时只保存在内存中，请检查状态库。")
	}
	if matched == 0 && !stale {
		out.WriteString("\n请核对项目根目录或配置 repos。没有代码也可以在群里提问。")
	}
	return fmt.Sprintf("📁 本机发现 %d 个 Git 项目，匹配 %d 个。%s", len(snap.Projects), matched, out.String())
}

func safeProjectDir(cfg *config.Config, path string) bool {
	target, ok := workspace.ProjectDirectory(path)
	if !ok || strings.EqualFold(filepath.Clean(target), filepath.Clean(cfg.DataDir)) {
		return false
	}
	for _, name := range []string{"groups", "private", "secrets", "skills"} {
		dir := filepath.Join(cfg.DataDir, name)
		if rel, e := filepath.Rel(dir, target); e == nil && filepath.IsLocal(rel) {
			return false
		}
	}
	return true
}
