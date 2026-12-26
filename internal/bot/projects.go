package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

// mu serializes administrative read/modify/write and session commits. code
// protects a checkout for the duration of a turn, allowing concurrent readers.
// Never acquire mu while holding code.
type roomState struct {
	mu   sync.Mutex
	code sync.RWMutex
}

func (b *Bot) room(chat string) *roomState {
	v, _ := b.rooms.LoadOrStore(chat, &roomState{})
	return v.(*roomState)
}

func (b *Bot) cancelRoom(chat string) {
	b.sched.CancelChat(chat)
	b.engine.EvictChat(chat)
}

func (b *Bot) replaceWorkspace(g *store.Group) error {
	g.Epoch++
	if err := b.store.SaveGroup(g, true); err != nil {
		return err
	}
	b.cancelRoom(g.ChatID)
	return nil
}

func (b *Bot) saveAccess(g *store.Group) error {
	g.Epoch++
	if err := b.store.UpsertGroup(g); err != nil {
		return err
	}
	b.cancelRoom(g.ChatID)
	return nil
}

func (b *Bot) bindProject(ctx context.Context, chat, repo, branch string) (string, workspace.SyncResult, error) {
	room := b.room(chat)
	if !room.code.TryLock() {
		return "", workspace.SyncResult{}, errors.New("仍有排查任务使用代码，请先停止或稍后重试")
	}
	defer room.code.Unlock()
	return b.ws.EnsureWorktree(ctx, chat, repo, branch)
}

func projects(g *store.Group) []store.Project {
	var all []store.Project
	if g.WorktreePath != "" {
		all = append(all, store.Project{Alias: g.RepoAlias, Repo: g.RepoOriginPath, Branch: g.Branch, Dir: g.WorktreePath})
	}
	return append(all, g.Projects...)
}

func (b *Bot) handleProject(ctx context.Context, msg *wecom.IncomingMessage, arg string) string {
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "读取项目失败"
	}
	parts := strings.Fields(arg)
	if len(parts) == 0 || arg == "列表" || arg == "list" {
		var list []string
		for _, p := range projects(g) {
			list = append(list, p.Alias+" @ "+p.Branch)
		}
		if len(list) == 0 {
			return "尚未绑定分支。"
		}
		return strings.Join(list, "\n")
	}
	if arg == "同步" || arg == "sync" {
		return b.handleSyncCommand(ctx, msg)
	}
	if len(parts) != 3 || (parts[0] != "添加" && parts[0] != "add") {
		return "用法：/项目 添加 <仓库别名> <分支> | 列表 | 同步"
	}
	alias, branch := parts[1], parts[2]
	repo, ok := b.config().ResolveRepoAlias(alias)
	if !ok {
		return "未知仓库，未修改绑定"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	dir, info, err := b.bindProject(ctx, msg.ChatID, repo, branch)
	if err != nil {
		return "绑定失败：" + err.Error()
	}
	p := store.Project{Alias: alias, Repo: repo, Branch: branch, Dir: dir}
	if g.RepoOriginPath == "" || strings.EqualFold(g.RepoOriginPath, repo) {
		g.RepoAlias, g.RepoOriginPath, g.Branch, g.WorktreePath = alias, repo, branch, dir
	} else {
		found := false
		for i, other := range g.Projects {
			if strings.EqualFold(other.Repo, repo) {
				g.Projects[i] = p
				found = true
			}
		}
		if !found {
			g.Projects = append(g.Projects, p)
		}
	}
	g.RelatedDirs = removeString(g.RelatedDirs, repo)
	g.LastSyncAt = 0
	if err = b.replaceWorkspace(g); err != nil {
		return "保存绑定失败：" + err.Error()
	}
	return fmt.Sprintf("已绑定 %s @ %s (%s)，开关状态保持不变。", alias, branch, info.Commit)
}

func (b *Bot) syncProjects(ctx context.Context, g *store.Group) string {
	room := b.room(g.ChatID)
	if !room.code.TryLock() {
		return "有任务正在读取工作树，请稍后同步。"
	}
	defer room.code.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	refs, err := b.projectRefs(ctx, g, true)
	if err != nil {
		return "同步失败：" + err.Error()
	}
	return "同步完成：" + refs
}

func (b *Bot) projectRefs(ctx context.Context, g *store.Group, force bool) (string, error) {
	var refs []string
	for _, p := range projects(g) {
		var res workspace.SyncResult
		var err error
		if force {
			res, err = b.ws.SyncWorktree(ctx, g.ChatID, p.Repo, p.Dir, p.Branch, 0, 0, true)
		} else {
			res, err = b.ws.InspectWorktree(ctx, p.Repo, p.Dir, p.Branch)
		}
		if err != nil {
			return "", fmt.Errorf("%s @ %s：%w", p.Alias, p.Branch, err)
		}
		refs = append(refs, fmt.Sprintf("%s @ %s (%s)", p.Alias, p.Branch, res.Commit))
	}
	if force {
		if err := b.store.UpdateGroupLastSync(g.ChatID, time.Now().Unix()); err != nil {
			return "", err
		}
	}
	return strings.Join(refs, " · "), nil
}
