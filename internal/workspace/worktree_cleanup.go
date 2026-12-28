package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/manageddir"
)

// WorktreeBinding describes a previously bound snapshot, not a path discovered
// by enumerating the data directory.
type WorktreeBinding struct {
	Repo, Dir, Branch string
	record            snapshotRecord
}

func (m *Manager) InspectBoundWorktree(ctx context.Context, chatID, repo, dir, branch string) (SyncResult, error) {
	if dir != m.branchDir(chatID, repo, branch) && dir != m.WorktreeDir(chatID) {
		return SyncResult{}, errors.New("工作树路径与项目绑定不符")
	}
	return m.InspectWorktree(ctx, repo, dir, branch)
}

// A linked checkout and its registration must point to each other. Matching
// only commondir would accept another checkout of the same repository.
func checkWorktreeRegistration(gitFile, gitDir, commonDir string) error {
	bad := errors.New("工作树登记与目录不符，拒绝操作")
	registry := filepath.Join(commonDir, "worktrees")
	if normalizeCachePath(filepath.Dir(gitDir)) != normalizeCachePath(registry) {
		return bad
	}
	for _, dir := range []string{registry, gitDir} {
		if st, err := os.Lstat(dir); err != nil || st.Mode().Type() != os.ModeDir {
			return bad
		}
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "locked")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("工作树已锁定或锁状态未知，拒绝操作")
	}
	link := filepath.Join(gitDir, "gitdir")
	st, err := os.Lstat(link)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 64*1024 {
		return bad
	}
	raw, err := os.ReadFile(link)
	if err != nil {
		return bad
	}
	target := filepath.FromSlash(strings.TrimRight(string(raw), "\r\n"))
	if !filepath.IsAbs(target) {
		target = filepath.Join(gitDir, target)
	}
	if normalizeCachePath(target) != normalizeCachePath(gitFile) {
		return bad
	}
	return nil
}

// The caller holds both locks. Remove only the same directory we reserved,
// never prune registrations belonging to other users or offline drives.
func (m *Manager) cleanupFailedNewWorktree(repo, dir string, reserved os.FileInfo) {
	m.InvalidateWorktreeCache(dir)
	parent, err := manageddir.Open(m.dataDir, filepath.Dir(dir), false)
	if err != nil {
		return
	}
	defer parent.Close()
	name := filepath.Base(dir)
	st, err := parent.Lstat(name)
	if err != nil || st.Mode().Type() != os.ModeDir || !os.SameFile(reserved, st) {
		return
	}
	if _, err = parent.Lstat(filepath.Join(name, ".git")); errors.Is(err, os.ErrNotExist) {
		_ = parent.RemoveAll(name)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err = m.validateWorktreeFull(ctx, repo, dir); err == nil {
		_, _ = m.execGit(ctx, repo, "worktree", "remove", "--", dir)
	}
}

func (m *Manager) CleanBranchWorktree(ctx context.Context, chatID, repo, branch string) error {
	return m.CleanManagedWorktree(ctx, chatID, repo, m.branchDir(chatID, repo, branch), branch)
}

// CleanManagedWorktree only discards changes in the bot's verified, disposable
// branch snapshot. A missing path is normal before the first sync.
func (m *Manager) CleanManagedWorktree(ctx context.Context, chatID, repo, dir, branch string) error {
	if dir != m.branchDir(chatID, repo, branch) {
		return errors.New("仅允许清理托管 detached worktree")
	}
	lock := m.lockForKey("dir:" + normalizeCachePath(dir))
	if err := lock.lock(ctx); err != nil {
		return err
	}
	defer lock.unlock()
	m.InvalidateWorktreeCache(dir)
	root, err := manageddir.Open(m.dataDir, dir, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	meta, err := m.readWorktreeMeta(ctx, repo, dir)
	if err != nil {
		return err
	}
	if err = m.validateWorktreeStatus(ctx, dir, meta); !errors.Is(err, errDirtyWorktree) {
		return err
	}
	if err := m.verifySnapshot(ctx, repo, dir, branch, meta); err != nil {
		return err
	}
	// A status probe can take a while. Recheck the registration, HEAD and
	// lock immediately before each mutation.
	for _, args := range [][]string{{"reset", "--hard", "--quiet", "HEAD"}, {"clean", "-fdx", "-q"}} {
		current, err := m.readWorktreeMeta(ctx, repo, dir)
		if err != nil {
			return err
		}
		if current.headSHA != meta.headSHA || current.gitDir != meta.gitDir {
			return errors.New("工作树已变化，拒绝清理")
		}
		// Pin the work tree to the verified working directory even when
		// core.worktree redirects ordinary Git commands elsewhere.
		if _, err = m.execGit(ctx, dir, append([]string{"--work-tree=."}, args...)...); err != nil {
			return err
		}
	}
	return m.validateWorktreeStatus(ctx, dir, meta)
}

// PruneGroupWorktrees considers only snapshots we synced or the caller loaded
// from the previous group binding. Unknown, locked and dirty trees stay put.
func (m *Manager) PruneGroupWorktrees(ctx context.Context, chatID string, keepDirs []string, previous ...WorktreeBinding) int {
	candidates := make(map[string]WorktreeBinding)
	for _, p := range previous {
		candidates[normalizeCachePath(p.Dir)] = p
	}
	m.mu.Lock()
	for key, p := range m.bindings {
		if filepath.Dir(p.Dir) == filepath.Join(m.GroupDir(chatID), "worktrees") {
			candidates[key] = p
		}
	}
	m.mu.Unlock()
	for _, dir := range keepDirs {
		delete(candidates, normalizeCachePath(dir))
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	removed := 0
	for key, p := range candidates {
		if ctx.Err() != nil {
			break
		}
		if p.Dir != m.branchDir(chatID, p.Repo, p.Branch) {
			continue
		}
		if m.removeSnapshot(ctx, p, key) {
			removed++
		}
	}
	return removed
}

func (m *Manager) removeSnapshot(ctx context.Context, p WorktreeBinding, key string) bool {
	dirLock := m.lockForKey("dir:" + key)
	if err := dirLock.lock(ctx); err != nil {
		return false
	}
	defer dirLock.unlock()
	root, err := manageddir.Open(m.dataDir, p.Dir, false)
	if err != nil {
		return false
	}
	_ = root.Close()
	common, _, err := m.resolveRepoCommonDir(ctx, p.Repo)
	if err != nil {
		return false
	}
	repoLock := m.lockForKey("repo:" + normalizeCachePath(common))
	if err := repoLock.lock(ctx); err != nil {
		return false
	}
	defer repoLock.unlock()
	meta, err := m.validateWorktreeFull(ctx, p.Repo, p.Dir)
	if err != nil || m.verifySnapshot(ctx, p.Repo, p.Dir, p.Branch, meta) != nil {
		return false
	}
	m.InvalidateWorktreeCache(p.Dir)
	if _, err = m.execGit(ctx, p.Repo, "worktree", "remove", "--", p.Dir); err != nil {
		return false
	}
	m.forgetSnapshot(p.Dir)
	return true
}
