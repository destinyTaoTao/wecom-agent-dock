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
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

const catalogKey = "local-projects-v1"

type projectSnapshot struct {
	Roots   []string
	Paths   []string
	Scanned int64
	Partial bool
}

type projectCatalog struct {
	mu       sync.Mutex
	cfg      *config.Config
	snapshot projectSnapshot
}

func (c projectSnapshot) fresh() bool {
	age := time.Since(time.Unix(c.Scanned, 0))
	return age >= 0 && age < 10*time.Minute
}

// Serialize refreshes, not queries against an agent. Persist only paths and
// scan metadata in the private state database, never source code or tokens.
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
		if err == nil && raw != "" && len(raw) <= 2<<20 && json.Unmarshal([]byte(raw), &saved) == nil && saved.fresh() && slices.Equal(roots, saved.Roots) && len(saved.Paths) <= 512 {
			valid := true
			for _, path := range saved.Paths {
				if !workspace.IsDiscoveredProject(roots, cfg.DataDir, path) {
					valid = false
					break
				}
			}
			if valid {
				c.cfg = cfg
				c.snapshot = saved
				return saved, nil
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	paths, partial := workspace.DiscoverProjects(ctx, roots, cfg.DataDir)
	next := projectSnapshot{Roots: roots, Paths: paths, Partial: partial, Scanned: time.Now().Unix()}
	c.snapshot = next
	c.cfg = cfg
	data, err := json.Marshal(next)
	if err == nil {
		err = b.store.SetKV(catalogKey, string(data))
	}
	if err != nil {
		slog.Warn("project discovery persistence failed", "count", len(paths))
	}
	return next, err
}

func (b *Bot) resolveProject(cfg *config.Config, alias string) (string, error) {
	alias = strings.TrimSpace(alias)
	if alias == "" || !filepath.IsLocal(alias) || strings.ContainsAny(alias, "/\\:") || strings.HasPrefix(alias, ".") {
		return "", errors.New("无效的仓库别名")
	}
	if path, ok := cfg.ResolveRepoAlias(alias); ok {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", errors.New("仓库路径无效")
		}
		if st, e := os.Stat(abs); e != nil || !st.IsDir() {
			return "", errors.New("配置的项目目录不存在")
		}
		if !safeProjectDir(cfg, abs) {
			return "", errors.New("项目目录与个人或机器人私有目录冲突")
		}
		return abs, nil
	}
	snap, _ := b.catalog(cfg, false)
	var found string
	for _, path := range snap.Paths {
		if !strings.EqualFold(filepath.Base(path), alias) || !workspace.IsDiscoveredProject(snap.Roots, cfg.DataDir, path) {
			continue
		}
		if found != "" && found != path {
			return "", fmt.Errorf("有多个同名仓库 %s，请在 repos 中指定唯一别名", alias)
		}
		found = path
	}
	if found == "" {
		return "", fmt.Errorf("未找到仓库别名 %s，可用 /project scan 刷新", alias)
	}
	if snap.Partial {
		return "", errors.New("项目扫描未完成，无法确认名称唯一，请配置 repos 别名")
	}
	return found, nil
}

func (s projectSnapshot) readPaths(cfg *config.Config) []string {
	// The scan TTL avoids directory enumeration. It must not extend a read
	// grant to a path that has stopped being a checkout in the meantime.
	var paths []string
	for _, path := range s.Paths {
		if workspace.IsDiscoveredProject(s.Roots, cfg.DataDir, path) {
			paths = append(paths, path)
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
func projectHints(paths []string, text string) []string {
	low := strings.ToLower(text)
	var first, rest []string
	for _, p := range paths {
		if strings.Contains(low, strings.ToLower(filepath.Base(p))) {
			first = append(first, p)
		} else {
			rest = append(rest, p)
		}
	}
	ordered := append(first, rest...)
	return ordered[:min(len(ordered), 60)]
}

func (b *Bot) projectSearch(cfg *config.Config, term string, refresh bool) string {
	snap, err := b.catalog(cfg, refresh)
	matched := 0
	var out strings.Builder
	for _, path := range snap.Paths {
		name := filepath.Base(path)
		if !strings.Contains(strings.ToLower(name), strings.ToLower(term)) {
			continue
		}
		matched++
		if matched <= 25 {
			label := name
			for _, root := range snap.Roots {
				if rel, e := filepath.Rel(root, path); e == nil && filepath.IsLocal(rel) && rel != "." {
					label = filepath.ToSlash(rel)
					break
				}
			}
			fmt.Fprintf(&out, "\n- %s", label)
		}
	}
	if matched > 25 {
		out.WriteString("\n仅列前 25 个，用 /project search 关键词 缩小范围。")
	}
	if snap.Partial {
		out.WriteString("\n有目录未扫描完，绑定时请使用配置中的明确别名。")
	}
	if err != nil {
		out.WriteString("\n索引暂时只保存在内存中，请检查状态库。")
	}
	if matched == 0 {
		out.WriteString("\n请核对项目根目录或配置 repos。没有代码也可以在群里提问。")
	}
	return fmt.Sprintf("📁 本机发现 %d 个 Git 项目，匹配 %d 个。%s", len(snap.Paths), matched, out.String())
}

func safeProjectDir(cfg *config.Config, path string) bool {
	if !filepath.IsAbs(path) || filepath.Dir(path) == path {
		return false
	}
	home, _ := os.UserHomeDir()
	target, err := filepath.EvalSymlinks(path)
	if err != nil || filepath.Dir(target) == target {
		return false
	}
	if strings.EqualFold(filepath.Clean(target), filepath.Clean(home)) || strings.EqualFold(filepath.Clean(target), filepath.Clean(cfg.DataDir)) {
		return false
	}
	var blocked []string
	for _, name := range []string{"groups", "private", "secrets", "skills"} {
		blocked = append(blocked, filepath.Join(cfg.DataDir, name))
	}
	for _, name := range []string{".ssh", ".gnupg", ".agents", ".codex", ".claude", ".aws", ".kube", ".config"} {
		blocked = append(blocked, filepath.Join(home, name))
	}
	for _, dir := range blocked {
		if rel, e := filepath.Rel(dir, target); e == nil && filepath.IsLocal(rel) {
			return false
		}
	}
	return true
}
