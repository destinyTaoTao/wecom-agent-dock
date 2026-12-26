package bot

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

// mu serializes short administrative read/modify/write and session commits.
// code protects a checkout across Git syncs (write lock) and agent turns
// (read lock, allowing concurrent readers).
// Lock ordering: never acquire code or perform Git/network I/O while holding mu;
// mu and syncMu are always short leaf critical sections.
type roomState struct {
	mu   sync.Mutex
	code sync.RWMutex

	syncMu     sync.Mutex
	syncSeq    uint64
	syncUserID string
	syncCancel context.CancelFunc
}

func (r *roomState) registerSync(userID string, cancel context.CancelFunc) uint64 {
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	r.syncSeq++
	r.syncUserID = userID
	r.syncCancel = cancel
	return r.syncSeq
}

func (r *roomState) unregisterSync(seq uint64) {
	r.syncMu.Lock()
	if r.syncSeq == seq {
		r.syncUserID = ""
		r.syncCancel = nil
	}
	r.syncMu.Unlock()
}

// cancelSync cancels an active manual room Git sync when targetUser is empty
// (all users) or matches the initiator. Returns 1 if a sync was cancelled.
func (r *roomState) cancelSync(targetUser string) int {
	r.syncMu.Lock()
	cancel := r.syncCancel
	uid := r.syncUserID
	if cancel != nil && (targetUser == "" || uid == targetUser) {
		r.syncUserID = ""
		r.syncCancel = nil
		r.syncMu.Unlock()
		cancel()
		return 1
	}
	r.syncMu.Unlock()
	return 0
}

func (b *Bot) room(chat string) *roomState {
	v, _ := b.rooms.LoadOrStore(chat, &roomState{})
	return v.(*roomState)
}

func (b *Bot) cancelRoom(chat string) {
	b.sched.CancelChat(chat)
	b.room(chat).cancelSync("")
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

func (b *Bot) bindProject(ctx context.Context, chat, userID, repo, branch string) (string, workspace.SyncResult, error) {
	room := b.room(chat)
	if !room.code.TryLock() {
		return "", workspace.SyncResult{}, errors.New("仍有排查任务使用代码，请先停止或稍后重试")
	}
	defer room.code.Unlock()
	wtCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	seq := room.registerSync(userID, cancel)
	defer room.unregisterSync(seq)
	dir, res, err := b.ws.EnsureWorktree(wtCtx, chat, repo, branch)
	if err != nil && ctx.Err() == nil && errors.Is(wtCtx.Err(), context.Canceled) {
		return "", workspace.SyncResult{}, context.Canceled
	}
	return dir, res, err
}

func projects(g *store.Group) []store.Project {
	var all []store.Project
	if g.WorktreePath != "" {
		all = append(all, store.Project{Alias: g.RepoAlias, Repo: g.RepoOriginPath, Branch: g.Branch, Dir: g.WorktreePath})
	}
	return append(all, g.Projects...)
}

func (b *Bot) handleProject(ctx context.Context, msg *wecom.IncomingMessage, arg string) string {
	parts := strings.Fields(arg)
	if len(parts) == 0 || arg == "列表" || arg == "list" {
		room := b.room(msg.ChatID)
		room.mu.Lock()
		g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
		room.mu.Unlock()
		if err != nil {
			return "读取项目失败"
		}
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
	dir, info, err := b.bindProject(ctx, msg.ChatID, msg.UserID, repo, branch)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.Canceled) {
			return "⏹️ 绑定同步已取消。"
		}
		return "绑定失败：" + err.Error()
	}
	room := b.room(msg.ChatID)
	room.mu.Lock()
	defer room.mu.Unlock()
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "读取项目失败"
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

func (b *Bot) syncProjects(ctx context.Context, msg *wecom.IncomingMessage) string {
	room := b.room(msg.ChatID)
	room.mu.Lock()
	g, err := b.store.GetGroup(msg.ChatID)
	room.mu.Unlock()
	if err != nil || g == nil || len(projects(g)) == 0 {
		return "当前群未绑定分支。"
	}
	if !room.code.TryLock() {
		return "有任务正在读取工作树，请稍后同步。"
	}
	defer room.code.Unlock()

	room.mu.Lock()
	latest, err := b.store.GetGroup(msg.ChatID)
	room.mu.Unlock()
	if err != nil || latest == nil || len(projects(latest)) == 0 {
		return "当前群未绑定分支。"
	}
	capturedEpoch := latest.Epoch
	projs := projects(latest)

	syncCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	seq := room.registerSync(msg.UserID, cancel)
	defer room.unregisterSync(seq)

	refs, err := b.syncProjectList(syncCtx, msg.ChatID, projs, true)
	if err != nil {
		if ctx.Err() == nil && errors.Is(syncCtx.Err(), context.Canceled) {
			return "⏹️ 同步已取消。"
		}
		return "同步失败：" + err.Error()
	}

	room.mu.Lock()
	cur, gerr := b.store.GetGroup(msg.ChatID)
	if gerr == nil && cur != nil && cur.Epoch == capturedEpoch {
		err = b.store.UpdateGroupLastSync(msg.ChatID, time.Now().Unix())
	}
	room.mu.Unlock()
	if err != nil {
		return "同步失败：" + err.Error()
	}
	return "同步完成：" + refs
}

func normalizeRepoSyncKey(repo string) string {
	p := strings.TrimSpace(repo)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

func (b *Bot) syncProjectList(ctx context.Context, chatID string, list []store.Project, force bool) (string, error) {
	if len(list) == 0 {
		return "", nil
	}
	if !force || len(list) == 1 {
		refs := make([]string, 0, len(list))
		for _, p := range list {
			var res workspace.SyncResult
			var err error
			if force {
				res, err = b.ws.SyncWorktree(ctx, chatID, p.Repo, p.Dir, p.Branch, 0, 0, true)
			} else {
				res, err = b.ws.InspectWorktree(ctx, p.Repo, p.Dir, p.Branch)
			}
			if err != nil {
				return "", fmt.Errorf("%s @ %s：%w", p.Alias, p.Branch, err)
			}
			refs = append(refs, fmt.Sprintf("%s @ %s (%s)", p.Alias, p.Branch, res.Commit))
		}
		return strings.Join(refs, " · "), nil
	}

	// Parallelize force-sync across distinct repositories while keeping projects
	// sharing the same source repository strictly serial to avoid Git lock contention.
	type indexedProject struct {
		idx int
		p   store.Project
	}
	groups := make(map[string][]indexedProject, len(list))
	order := make([]string, 0, len(list))
	for i, p := range list {
		key := normalizeRepoSyncKey(p.Repo)
		if _, exists := groups[key]; !exists {
			order = append(order, key)
		}
		groups[key] = append(groups[key], indexedProject{idx: i, p: p})
	}

	refs := make([]string, len(list))
	syncCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var errMu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	for _, key := range order {
		items := groups[key]
		wg.Add(1)
		go func(batch []indexedProject) {
			defer wg.Done()
			for _, item := range batch {
				if syncCtx.Err() != nil {
					return
				}
				res, err := b.ws.SyncWorktree(syncCtx, chatID, item.p.Repo, item.p.Dir, item.p.Branch, 0, 0, true)
				if err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("%s @ %s：%w", item.p.Alias, item.p.Branch, err)
						cancel()
					}
					errMu.Unlock()
					return
				}
				refs[item.idx] = fmt.Sprintf("%s @ %s (%s)", item.p.Alias, item.p.Branch, res.Commit)
			}
		}(items)
	}
	wg.Wait()
	if firstErr != nil {
		return "", firstErr
	}
	return strings.Join(refs, " · "), nil
}
