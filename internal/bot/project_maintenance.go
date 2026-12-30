package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// Keep the primary checkout first. RelatedDirs stores only paths, so use
// the same recoverable aliases as /context, including manual repo aliases.
func boundProjects(cfg *config.Config, g *store.Group) []store.Project {
	if g == nil {
		return nil
	}
	var bound []store.Project
	if g.RepoOriginPath != "" {
		name := g.RepoAlias
		if name == "" {
			name = filepath.Base(g.RepoOriginPath)
		}
		bound = append(bound, store.Project{Alias: name, Repo: g.RepoOriginPath, Dir: g.WorktreePath, Branch: g.Branch})
	}
	if len(g.RelatedDirs) > 0 {
		rev := contextRevision(cfg, g, "")
		bound = append(bound, rev.Projects[len(rev.Projects)-len(g.RelatedDirs):]...)
	}
	return append(bound, g.Projects...)
}

func setBindings(g *store.Group, remaining []store.Project) {
	g.RepoAlias, g.RepoOriginPath, g.Branch, g.WorktreePath = "", "", "", ""
	g.RelatedDirs, g.Projects = nil, nil
	for i, p := range remaining {
		switch {
		case i == 0:
			g.RepoAlias, g.RepoOriginPath, g.Branch, g.WorktreePath = p.Alias, p.Repo, p.Branch, p.Dir
		case p.Dir == "":
			g.RelatedDirs = append(g.RelatedDirs, p.Repo)
		default:
			g.Projects = append(g.Projects, p)
		}
	}
	if len(projects(g)) == 0 {
		g.LastSyncAt = 0
	}
}

func (b *Bot) removeProject(ctx context.Context, msg *wecom.IncomingMessage, target string, clear bool) string {
	room := b.room(msg.ChatID)
	var previous []store.Project
	defer func() {
		if len(previous) > 0 {
			b.tryPruneUnusedWorktrees(ctx, msg.ChatID, previous)
		}
	}()
	room.mu.Lock()
	defer room.mu.Unlock()
	cfg := b.config()
	g, err := b.store.GetGroup(msg.ChatID)
	if err != nil {
		return "读取项目失败，未修改绑定。"
	}
	bound := boundProjects(cfg, g)
	if len(bound) == 0 {
		return "尚未绑定项目。用 /project scan 发现本机仓库。"
	}
	if clear {
		if !strings.EqualFold(strings.TrimSpace(target), "confirm") {
			return fmt.Sprintf("将移除当前会话全部 %d 个项目绑定，恢复默认项目发现范围，保留业务背景和环境。确认请发 /project clear confirm。", len(bound))
		}
		bound = nil
	} else {
		alias, branch, hasBranch := strings.Cut(target, "@")
		alias, branch = strings.TrimSpace(alias), strings.TrimSpace(branch)
		if alias == "" || hasBranch && !validInitBranch(branch) || strings.ContainsAny(target, "\n\r") {
			return "用法：/project remove <repo> 或 /project remove <repo@branch>。"
		}
		match := -1
		for i, item := range bound {
			if !strings.EqualFold(item.Alias, alias) || (hasBranch && item.Branch != branch) {
				continue
			}
			if match >= 0 {
				return "匹配多个绑定，未修改。请用 /project list 核对，再发 /project remove <repo@branch> 指定分支。"
			}
			match = i
		}
		if match < 0 {
			return "未找到对应绑定，请用 /project list 核对项目和分支。"
		}
		bound = slices.Delete(bound, match, match+1)
	}
	if ctx.Err() != nil || cfg != b.config() || !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) {
		return "权限或配置已变化，未修改绑定。"
	}
	old := projects(g)
	setBindings(g, bound)
	if b.replaceWorkspace(g) != nil {
		return "保存项目绑定失败，请重新核对。"
	}
	previous = old
	notice := "已移除项目绑定，保留业务背景和环境。"
	if len(bound) == 0 {
		notice += "已恢复默认项目发现范围。"
	}
	return notice + workspaceSwitchNotice(msg.ChatType) + "\n" + contextSettings(contextRevision(cfg, g, ""))
}

// Only show summaries that still match the current project roots and
// repository origin. Never expose the path or remote used as the storage key.
func (b *Bot) listDescriptions(msg *wecom.IncomingMessage, arg string) string {
	cfg := b.config()
	snap, err := b.catalog(cfg, false)
	if err != nil {
		return "无法读取项目索引，请先执行 /project scan。"
	}
	notes := b.matchingDescriptions(snap, func(string, projectDescription) bool { return true })
	var lines []string
	for _, p := range snap.Projects {
		if note, ok := notes[p.Path]; ok {
			lines = append(lines, p.Alias+" · "+note.display())
		}
	}
	if cfg != b.config() || !b.IsAdmin(msg.UserID) {
		return "配置或权限已变化，请重新查询。"
	}
	if len(lines) == 0 {
		return "当前索引暂无项目摘要。可用 /project describe <repo> 生成。"
	}
	const size = 5
	start, end, ok := overviewPage(arg, len(lines), size)
	if !ok {
		return "用法：/project describe list [页码]，页码从 1 开始。"
	}
	out := fmt.Sprintf("本机项目摘要 · 共 %d 项\n", len(lines)) + strings.Join(lines[start:end], "\n")
	if end < len(lines) {
		out += fmt.Sprintf("\n下一页 /project describe list %d", end/size+1)
	}
	return out
}

func (b *Bot) clearDescription(ctx context.Context, msg *wecom.IncomingMessage, alias string) string {
	if !descriptionRepo.MatchString(alias) {
		return "用法：/project describe clear <repo>，只删除该仓库的本机共享摘要。"
	}
	cfg := b.config()
	p, _, err := b.descriptionTarget(cfg, alias)
	if err != nil {
		return err.Error()
	}
	b.projectIndex.mu.Lock()
	defer b.projectIndex.mu.Unlock()
	notes, err := b.projectDescriptions()
	if err != nil {
		return "无法读取项目摘要，未修改。"
	}
	if _, ok := notes[p.descriptionKey()]; !ok {
		return "此项目没有已保存的摘要。"
	}
	if ctx.Err() != nil || cfg != b.config() || !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) {
		return "配置或权限已变化，未删除摘要。"
	}
	delete(notes, p.descriptionKey())
	raw, err := json.Marshal(notes)
	if err != nil || b.store.SetKV(descriptionKey, string(raw)) != nil {
		return "项目摘要删除失败。"
	}
	return "已删除该项目的本机共享摘要，仓库和各群绑定未变。"
}
