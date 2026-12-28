package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/manageddir"
)

// Keep the evidence outside the disposable checkout. Its identity covers both
// sides of Git's linked-worktree registration as well as the configured branch.
type snapshotRecord struct {
	Identity string
	Head     string
	Pending  string `json:",omitempty"`
}

func snapshotIdentity(repo, dir, branch string, meta worktreeMeta) string {
	key := strings.Join([]string{normalizeCachePath(repo), normalizeCachePath(dir), branch,
		normalizeCachePath(meta.repoCommonDir), normalizeCachePath(meta.gitDir)}, "\x00")
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

func snapshotName(dir string) string {
	return fmt.Sprintf("%x.json", sha256.Sum256([]byte(normalizeCachePath(dir))))
}

func (m *Manager) snapshotRoot(create bool) (*os.Root, error) {
	return manageddir.Open(m.dataDir, filepath.Join(m.dataDir, "private", "worktrees"), create)
}

var (
	errSnapshotIO      = errors.New("工作树同步记录不可用，请管理员检查私有状态目录")
	errUnknownSnapshot = errors.New("无法确认工作树对应的分支提交，请重新同步")
)

func (m *Manager) readSnapshot(dir string) (snapshotRecord, error) {
	key := normalizeCachePath(dir)
	m.mu.Lock()
	binding, ok := m.bindings[key]
	m.mu.Unlock()
	if ok {
		return binding.record, nil
	}
	var empty snapshotRecord
	root, err := m.snapshotRoot(false)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return empty, errSnapshotIO
	}
	defer root.Close()
	name := snapshotName(dir)
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	const maxSize = 1024
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSize {
		return empty, errSnapshotIO
	}
	f, err := root.Open(name)
	if err != nil {
		return empty, errSnapshotIO
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !os.SameFile(info, st) {
		return empty, errSnapshotIO
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	var r snapshotRecord
	if err != nil || len(raw) > maxSize || json.Unmarshal(raw, &r) != nil || !isHexSHA(r.Head) ||
		(r.Pending != "" && !isHexSHA(r.Pending)) {
		return empty, errSnapshotIO
	}
	return r, nil
}

func (m *Manager) cacheSnapshot(repo, dir, branch string, record snapshotRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bindings == nil {
		m.bindings = make(map[string]WorktreeBinding)
	}
	m.bindings[normalizeCachePath(dir)] = WorktreeBinding{Repo: repo, Dir: dir, Branch: branch, record: record}
}

// Caller holds the directory lock. Persist before publishing the in-memory
// entry so an I/O error can never look like a successful sync.
func (m *Manager) saveSnapshot(repo, dir, branch string, meta worktreeMeta, pending string) error {
	r := snapshotRecord{Identity: snapshotIdentity(repo, dir, branch, meta), Head: meta.headSHA, Pending: pending}
	raw, err := json.Marshal(r)
	if err != nil {
		return errSnapshotIO
	}
	root, err := m.snapshotRoot(true)
	if err != nil {
		return errSnapshotIO
	}
	defer root.Close()
	if replaceFile(root, snapshotName(dir), raw) != nil {
		return errSnapshotIO
	}
	m.cacheSnapshot(repo, dir, branch, r)
	return nil
}

func (m *Manager) forgetSnapshot(dir string) {
	m.mu.Lock()
	delete(m.bindings, normalizeCachePath(dir))
	m.mu.Unlock()
	if root, err := m.snapshotRoot(false); err == nil {
		defer root.Close()
		_ = root.Remove(snapshotName(dir))
	}
}

// BootstrapSnapshot records an existing group binding only if its registration
// and local ref match. Never fetch, clean, or change the checkout at startup.
func (m *Manager) BootstrapSnapshot(ctx context.Context, chatID, repo, dir, branch string) error {
	if dir != m.branchDir(chatID, repo, branch) && dir != m.WorktreeDir(chatID) {
		return errors.New("工作树路径与项目绑定不符")
	}
	lock := m.lockForKey("dir:" + normalizeCachePath(dir))
	if err := lock.lock(ctx); err != nil {
		return err
	}
	defer lock.unlock()
	if r, err := m.readSnapshot(dir); err != nil || r.Head != "" {
		return err
	}
	root, err := manageddir.Open(m.dataDir, dir, false)
	if err != nil {
		return err
	}
	defer root.Close()
	meta, err := m.readWorktreeMeta(ctx, repo, dir)
	if err != nil {
		return err
	}
	return m.verifySnapshot(ctx, repo, dir, branch, meta)
}

// Only a previously verified snapshot (or the precise target of an interrupted
// checkout) may survive a rewritten ref. For pre-upgrade checkouts bootstrap
// from the local ref before any fetch changes it.
func (m *Manager) verifySnapshot(ctx context.Context, repo, dir, branch string, meta worktreeMeta) error {
	r, err := m.readSnapshot(dir)
	if err != nil {
		return err
	}
	if r.Head != "" {
		if r.Identity != snapshotIdentity(repo, dir, branch, meta) || (meta.headSHA != r.Head && meta.headSHA != r.Pending) {
			return errors.New("工作树偏离已同步提交，请管理员先核对本地提交")
		}
		if r.Pending != "" {
			return m.saveSnapshot(repo, dir, branch, meta, "")
		}
		m.cacheSnapshot(repo, dir, branch, r)
		return nil
	}
	ref := "refs/heads/" + branch
	remotes, err := m.execGit(ctx, repo, "remote")
	if err != nil {
		return err
	}
	for _, remote := range strings.Fields(remotes) {
		if remote == "origin" {
			ref = "refs/remotes/origin/" + branch
			break
		}
	}
	raw, err := m.execGit(ctx, repo, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil || !strings.EqualFold(strings.TrimSpace(raw), meta.headSHA) {
		return errUnknownSnapshot
	}
	return m.saveSnapshot(repo, dir, branch, meta, "")
}
