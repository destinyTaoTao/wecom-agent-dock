package bot

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

// mu serializes short administrative read/modify/write and session commits.
// code protects a checkout across Git syncs and native turns (write lock)
// and scoped turns (read lock, allowing concurrent readers).
// Lock ordering: never acquire code or perform Git/network I/O while holding mu;
// mu and syncMu are always short leaf critical sections.
type roomState struct {
	mu          sync.Mutex
	code        sync.RWMutex
	memberTurns map[*memberTurn]struct{} // ordinary group requests, guarded by mu

	syncMu     sync.Mutex
	syncSeq    uint64
	syncUserID string
	syncCancel context.CancelFunc
	pins       map[*wecom.IncomingMessage]context.CancelFunc // guarded by syncMu, independent of the Git sync
}

// sync.RWMutex has no cancellable wait. Avoid a helper goroutine that would
// outlive /stop and potentially acquire an abandoned lock later.
func (r *roomState) waitForCheckout(ctx context.Context, exclusive bool) error {
	try := r.code.TryRLock
	if exclusive {
		try = r.code.TryLock
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if try() {
		return nil
	}
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			if try() {
				return nil
			}
		}
	}
}

func (r *roomState) registerSync(userID string, cancel context.CancelFunc) uint64 {
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	r.syncSeq++
	r.syncUserID = userID
	r.syncCancel = cancel
	return r.syncSeq
}

func (r *roomState) unregisterSync(seq uint64) bool {
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	if r.syncSeq != seq || r.syncCancel == nil {
		return false
	}
	r.syncUserID = ""
	r.syncCancel = nil
	return true
}

// hasSyncForUser reports whether userID currently owns an active manual sync in this room.
func (r *roomState) hasSyncForUser(userID string) bool {
	if userID == "" {
		return false
	}
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	return r.syncCancel != nil && r.syncUserID == userID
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

const workspaceUpdateNotice = "原线程可用时保留原会话，下次提问会带上最新设置。"

func workspaceSwitchNotice(chatType string) string {
	notice := "下次提问将使用新设置。本次切换会停止当前私聊"
	if chatType == "group" {
		notice = workspaceUpdateNotice + "本次切换会停止本群"
	}
	return notice + "中正在执行和排队的任务。`/last` 不再补发旧答案，`/continue` 不再续接旧任务。"
}

func (b *Bot) replaceWorkspace(g *store.Group) error {
	g.Epoch++
	if err := b.store.SaveGroup(g, true); err != nil {
		return err
	}
	b.cancelRoom(g.ChatID)
	return nil
}

// A list edit has no effect on an administrator's workspace operation.
// Each commit reads the current group again under room.mu, so the latest
// membership is kept without allowing unrelated edits to be overwritten.
func sameWorkspace(current, before *store.Group) bool {
	if current == nil || before == nil {
		return current == before
	}
	copy := *current
	copy.Allowlist, copy.AllowedUsers, copy.BlockedUsers = before.Allowlist, before.AllowedUsers, before.BlockedUsers
	copy.UpdatedAt = before.UpdatedAt
	return reflect.DeepEqual(&copy, before)
}

func cloneGroup(g *store.Group) *store.Group {
	if g == nil {
		return nil
	}
	cp := *g
	cp.Projects = slices.Clone(g.Projects)
	cp.RelatedDirs = slices.Clone(g.RelatedDirs)
	cp.AllowedUsers = slices.Clone(g.AllowedUsers)
	cp.BlockedUsers = slices.Clone(g.BlockedUsers)
	return &cp
}

func samePinWorkspace(current, before *store.Group) bool {
	if current == nil || before == nil {
		return current == before
	}
	cp := *current
	cp.ContextHash = before.ContextHash
	cp.LastSyncAt = before.LastSyncAt
	cp.Agent, cp.Model, cp.Effort, cp.Role = before.Agent, before.Model, before.Effort, before.Role
	return sameWorkspace(&cp, before)
}

// One cancellation covers an entire manual operation, including the gaps
// between projects. The WebSocket sender may issue /stop as soon as it is
// registered. A later /off, policy reload or group change wins over slow Git.
type projectSync struct {
	ctx    context.Context
	cancel context.CancelFunc
	room   *roomState
	before *store.Group
	cfg    *config.Config
	seq    uint64
}

func (b *Bot) beginProjectSync(ctx context.Context, msg *wecom.IncomingMessage, cfg *config.Config) (*projectSync, error) {
	room := b.room(msg.ChatID)
	if !room.code.TryLock() {
		return nil, errors.New("仍有任务正在读取工作树或同步代码，请稍后重试。")
	}
	room.mu.Lock()
	before, err := b.store.GetGroup(msg.ChatID)
	if err != nil || cfg != b.config() || !b.IsAdmin(msg.UserID) {
		room.mu.Unlock()
		room.code.Unlock()
		return nil, errors.New("无法核实群配置或管理权限，请重试。")
	}
	syncCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	op := &projectSync{ctx: syncCtx, cancel: cancel, room: room, cfg: cfg, before: before}
	op.seq = room.registerSync(msg.UserID, cancel)
	room.mu.Unlock()
	msg.Admitted()
	return op, nil
}

func (s *projectSync) close() {
	s.room.unregisterSync(s.seq)
	s.cancel()
	s.room.code.Unlock()
}

// Called with room.mu held immediately before committing a change.
func (s *projectSync) verify(b *Bot, msg *wecom.IncomingMessage) error {
	if !s.room.unregisterSync(s.seq) || s.ctx.Err() != nil {
		return errors.New("同步已取消或超时，未应用绑定。")
	}
	current, err := b.store.GetGroup(msg.ChatID)
	if err != nil || s.cfg != b.config() || !b.IsAdmin(msg.UserID) || !sameWorkspace(current, s.before) {
		return errors.New("同步期间群配置或权限已变化，未覆盖最新配置，请重新确认。")
	}
	return nil
}

func projects(g *store.Group) []store.Project {
	var all []store.Project
	if g.WorktreePath != "" {
		all = append(all, store.Project{Alias: g.RepoAlias, Repo: g.RepoOriginPath, Branch: g.Branch, Dir: g.WorktreePath})
	}
	return append(all, g.Projects...)
}

// A source directory and a detached snapshot for the same checkout would
// expose two incompatible views of the code. Distinct branches are fine.
type projectBranches map[string]map[string]bool

// Older bindings and /dir may name a symlink to the same checkout.
// Resolve it for comparison only. Existing worktree IDs depend on the
// original spelling of the stored repository path.
func projectBindingKey(repo string) string {
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		repo = real
	}
	return normalizeRepoSyncKey(repo)
}

func (seen projectBranches) add(repo, branch string) error {
	key := projectBindingKey(repo)
	branches := seen[key]
	if branches == nil {
		branches = make(map[string]bool)
		seen[key] = branches
	}
	if branches[branch] {
		return errors.New("重复绑定，请检查 /project list。更新已绑定分支请用 /sync。")
	}
	if len(branches) != 0 && (branch == "" || branches[""]) {
		return errors.New("同一仓库不能混用本地目录和分支，请用 /init 明确列出需要的分支。")
	}
	branches[branch] = true
	return nil
}

func (seen projectBranches) keepsRepositories(prior []store.Project) bool {
	for _, p := range prior {
		if seen[projectBindingKey(p.Repo)] == nil {
			return false
		}
	}
	return true
}

func checkProjectAddition(g *store.Group, alias, repo, branch string) error {
	if g == nil {
		return nil
	}
	seen := make(projectBranches)
	prior := projects(g)
	if g.RepoOriginPath != "" && g.WorktreePath == "" {
		prior = append(prior, store.Project{Alias: g.RepoAlias, Repo: g.RepoOriginPath})
	}
	for _, dir := range g.RelatedDirs {
		prior = append(prior, store.Project{Repo: dir})
	}
	for _, p := range prior {
		if strings.EqualFold(p.Alias, alias) && projectBindingKey(p.Repo) != projectBindingKey(repo) {
			return errors.New("该别名已经指向不同的仓库，请核对 /project list 并用 /init 重新绑定。")
		}
		if err := seen.add(p.Repo, p.Branch); err != nil {
			return err
		}
	}
	return seen.add(repo, branch)
}

func (b *Bot) handleProject(ctx context.Context, msg *wecom.IncomingMessage, arg string) string {
	parts := strings.Fields(arg)
	if len(parts) > 0 {
		cmd, term := splitFirstToken(arg)
		switch strings.ToLower(cmd) {
		case "remove", "移除", "clear", "清空":
			return b.removeProject(ctx, msg, term, strings.EqualFold(cmd, "clear") || cmd == "清空")
		case "describe":
			return b.handleProjectDescription(ctx, msg, term)
		case "scan", "扫描", "刷新":
			return b.projectSearch(b.config(), term, true)
		case "search", "查找", "发现":
			return b.projectSearch(b.config(), term, false)
		}
	}
	if len(parts) == 0 || arg == "列表" || arg == "list" {
		g, err := b.store.GetGroup(msg.ChatID)
		if err != nil {
			return "读取项目失败"
		}
		var list []string
		for i, p := range boundProjects(b.config(), g) {
			switch {
			case p.Branch != "":
				list = append(list, p.Alias+" @ "+p.Branch)
			case i == 0:
				list = append(list, p.Alias+"（本地目录）")
			default:
				list = append(list, p.Alias+"（关联目录）")
			}
		}
		if len(list) == 0 {
			return "尚未绑定项目。用 /project scan 发现本机仓库。"
		}
		return strings.Join(list, "\n")
	}
	if arg == "同步" || arg == "sync" {
		return b.handleSyncCommand(ctx, msg)
	}
	const usage = "用法：/project add <repo> <branch> 或 /project add <repo>@<branch>。查看绑定用 /project list，更新分支用 /sync。移除一项用 /project remove <repo@branch>，清空前发 /project clear。查项目用 /project scan，摘要用 /project describe list。"
	cmd, binding := splitFirstToken(arg)
	if cmd != "添加" && !strings.EqualFold(cmd, "add") {
		return usage
	}
	alias, branch, at := strings.Cut(binding, "@")
	if !at && len(parts) == 3 {
		alias, branch = parts[1], parts[2]
	}
	alias, branch = strings.TrimSpace(alias), strings.TrimSpace(branch)
	if alias == "" || strings.ContainsAny(alias, ",，、;；\r\n") || !validInitBranch(branch) {
		return usage
	}
	cfg := b.config()
	repo, err := b.resolveProject(cfg, alias)
	if err != nil {
		return err.Error() + "，未修改绑定。"
	}
	op, err := b.beginProjectSync(ctx, msg, cfg)
	if err != nil {
		return err.Error()
	}
	defer op.close()
	if err := checkProjectAddition(op.before, alias, repo, branch); err != nil {
		return err.Error()
	}
	if cfg.NativeGroupMode() != "" {
		if err := b.ws.CleanBranchWorktree(op.ctx, msg.ChatID, repo, branch); err != nil {
			return "绑定失败，无法确认工作树状态：" + err.Error()
		}
	}
	dir, info, err := b.ws.EnsureWorktree(op.ctx, msg.ChatID, repo, branch)
	if err != nil {
		if errors.Is(op.ctx.Err(), context.Canceled) {
			return "⏹️ 绑定同步已取消。"
		}
		return "绑定失败：" + err.Error()
	}
	room := b.room(msg.ChatID)
	room.mu.Lock()
	if err := op.verify(b, msg); err != nil {
		room.mu.Unlock()
		return err.Error()
	}
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		room.mu.Unlock()
		return "读取项目失败"
	}
	if g.RepoOriginPath == "" {
		g.RepoAlias, g.RepoOriginPath, g.Branch, g.WorktreePath = alias, repo, branch, dir
	} else {
		g.Projects = append(g.Projects, store.Project{Alias: alias, Repo: repo, Branch: branch, Dir: dir})
	}
	// The first snapshot is current. Adding another branch does not
	// refresh existing snapshots, so keep their last common sync time.
	if len(projects(g)) == 1 {
		g.LastSyncAt = time.Now().Unix()
	}
	if err = b.replaceWorkspace(g); err != nil {
		room.mu.Unlock()
		return "保存绑定失败：" + err.Error()
	}
	room.mu.Unlock()
	reply := fmt.Sprintf("已绑定 %s @ %s (%s)。%s\n%s", alias, branch, info.Commit, workspaceSwitchNotice(msg.ChatType), contextSettings(contextRevision(cfg, g, "")))
	if msg.ChatType == "group" && !g.Enabled {
		reply += "\n发 /on 开启成员提问。"
	}
	return reply
}

func (b *Bot) syncProjects(ctx context.Context, msg *wecom.IncomingMessage) string {
	op, err := b.beginProjectSync(ctx, msg, b.config())
	if err != nil {
		return err.Error()
	}
	defer op.close()
	if op.before == nil || len(projects(op.before)) == 0 {
		return "当前群未绑定分支。"
	}
	refs, err := b.syncProjectListMode(op.ctx, msg.ChatID, projects(op.before), true, op.cfg.NativeGroupMode() != "")
	if err != nil {
		if errors.Is(op.ctx.Err(), context.Canceled) {
			return "⏹️ 同步已取消。"
		}
		return "同步失败：" + err.Error()
	}
	op.room.mu.Lock()
	defer op.room.mu.Unlock()
	if err = op.verify(b, msg); err != nil {
		return err.Error()
	}
	if err = b.store.UpdateGroupLastSync(msg.ChatID, time.Now().Unix()); err != nil {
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

func (b *Bot) pruneUnusedWorktrees(ctx context.Context, chatID string, g *store.Group, previous []store.Project) {
	if g == nil {
		return
	}
	keep := append([]string{g.RepoOriginPath}, g.RelatedDirs...)
	for _, p := range projects(g) {
		if p.Dir != "" {
			keep = append(keep, p.Dir)
		}
	}
	var old []workspace.WorktreeBinding
	for _, p := range previous {
		old = append(old, workspace.WorktreeBinding{Repo: p.Repo, Dir: p.Dir, Branch: p.Branch})
	}
	b.ws.PruneGroupWorktrees(ctx, chatID, keep, old...)
}

func (b *Bot) tryPruneUnusedWorktrees(ctx context.Context, chatID string, previous []store.Project) {
	room := b.room(chatID)
	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	waitCtx, cancel := context.WithTimeout(baseCtx, 2*time.Second)
	defer cancel()
	if err := room.waitForCheckout(waitCtx, true); err != nil {
		return
	}
	defer room.code.Unlock()
	room.mu.Lock()
	g, err := b.store.GetGroup(chatID)
	room.mu.Unlock()
	if err != nil || g == nil {
		return
	}
	b.pruneUnusedWorktrees(ctx, chatID, g, previous)
}

func (b *Bot) syncProjectList(ctx context.Context, chatID string, list []store.Project, force bool) (string, error) {
	return b.syncProjectListMode(ctx, chatID, list, force, false)
}

func (b *Bot) syncProjectListMode(ctx context.Context, chatID string, list []store.Project, force, native bool) (string, error) {
	if len(list) == 0 {
		return "", nil
	}
	prepare := func(ctx context.Context, p store.Project) (workspace.SyncResult, error) {
		if native {
			if err := b.ws.CleanManagedWorktree(ctx, chatID, p.Repo, p.Dir, p.Branch); err != nil {
				return workspace.SyncResult{}, err
			}
		}
		if force {
			return b.ws.SyncWorktree(ctx, chatID, p.Repo, p.Dir, p.Branch, 0, 0, true)
		}
		return b.ws.InspectBoundWorktree(ctx, chatID, p.Repo, p.Dir, p.Branch)
	}
	if !force || len(list) == 1 {
		refs := make([]string, 0, len(list))
		for _, p := range list {
			res, err := prepare(ctx, p)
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
				res, err := prepare(syncCtx, item.p)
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
