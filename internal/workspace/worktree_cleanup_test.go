package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func setupManagedSnapshot(t *testing.T) (*Manager, WorktreeBinding) {
	t.Helper()
	_, repo, data := setupTestRepoWithRemote(t, "feat/snapshot")
	m := NewManager(data, "owner")
	dir, _, err := m.EnsureWorktree(t.Context(), "room", repo, "feat/snapshot")
	if err != nil {
		t.Fatal(err)
	}
	return m, WorktreeBinding{Repo: repo, Dir: dir, Branch: "feat/snapshot"}
}

func TestManagedCleanupRequiresPositiveDirtyStatus(t *testing.T) {
	m, p := setupManagedSnapshot(t)
	ctx := t.Context()
	const original = "synthetic-change"
	file := filepath.Join(p.Dir, "a.txt")
	if err := os.WriteFile(file, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	meta, err := m.readWorktreeMeta(ctx, p.Repo, p.Dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, out string
		err       error
	}{
		{"status failure", "", errors.New("status unavailable")},
		{"attached", "# branch.oid " + meta.headSHA + "\n# branch.head main\n? data\n", nil},
		{"moved", "# branch.oid " + strings.Repeat("a", 40) + "\n# branch.head (detached)\n? data\n", nil},
		{"unrecognized", "# branch.oid " + meta.headSHA + "\n# branch.head (detached)\nunknown\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.gitRun = func(ctx context.Context, dir string, args ...string) (string, error) {
				if slices.Contains(args, "status") {
					return tc.out, tc.err
				}
				if slices.Contains(args, "reset") || slices.Contains(args, "clean") {
					t.Fatalf("unexpected mutation: %v", args)
				}
				return runGit(ctx, dir, args...)
			}
			if err := m.CleanManagedWorktree(ctx, "room", p.Repo, p.Dir, p.Branch); err == nil {
				t.Fatal("unknown worktree status accepted")
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != original {
				t.Fatalf("changed file on unknown status: %v", err)
			}
		})
	}
	m.gitRun = nil
	if got := m.PruneGroupWorktrees(ctx, "room", nil); got != 0 {
		t.Fatalf("pruned dirty checkout: %d", got)
	}
	if err := m.CleanManagedWorktree(ctx, "room", p.Repo, p.Dir, p.Branch); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.Repo, ".git", "info", "exclude"), []byte("*.aux\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ignored := filepath.Join(p.Dir, "sub", "ignored.aux")
	if err := os.WriteFile(ignored, []byte("temporary"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.CleanManagedWorktree(ctx, "room", p.Repo, p.Dir, p.Branch); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ignored); !os.IsNotExist(err) {
		t.Fatalf("ignored file survived: %v", err)
	}
}

func TestManagedCleanupChecksOwnershipLockAndRegistration(t *testing.T) {
	m, p := setupManagedSnapshot(t)
	ctx := t.Context()
	git := func(args ...string) string {
		t.Helper()
		out, err := runGit(ctx, p.Repo, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	extra := filepath.Join(t.TempDir(), "unrelated-checkout")
	git("worktree", "add", "--detach", extra, "HEAD")
	fake := filepath.Join(filepath.Dir(p.Dir), strings.Repeat("a", 24))
	git("worktree", "add", "--detach", fake, "HEAD")
	dotGit := filepath.Join(p.Dir, ".git")
	orig, err := os.ReadFile(dotGit)
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.ReadFile(filepath.Join(extra, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	reject := func() {
		t.Helper()
		if err := m.CleanManagedWorktree(ctx, "room", p.Repo, p.Dir, p.Branch); err == nil {
			t.Fatal("accepted invalid registration or locked tree")
		}
		if n := m.PruneGroupWorktrees(ctx, "room", nil); n != 0 {
			t.Fatalf("pruned %d protected trees", n)
		}
		if _, err := os.Stat(dotGit); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(dotGit, other, 0600); err != nil {
		t.Fatal(err)
	}
	reject()
	if err := os.WriteFile(dotGit, orig, 0600); err != nil {
		t.Fatal(err)
	}
	git("worktree", "lock", "--reason", "retain", p.Dir)
	reject()
	git("worktree", "unlock", p.Dir)

	// Simulate an unmounted worktree. Removing our checkout must preserve
	// unrelated Git registration, including its index, even while offline.
	if err := os.Rename(extra, extra+"-offline"); err != nil {
		t.Fatal(err)
	}
	if n := m.PruneGroupWorktrees(ctx, "room", nil); n != 1 {
		t.Fatalf("pruned %d, want exactly one", n)
	}
	if r, err := NewManager(m.dataDir, "owner").readSnapshot(p.Dir); err != nil || r.Head != "" {
		t.Fatalf("pruned snapshot left a record: %+v %v", r, err)
	}
	if _, err := os.Stat(fake); err != nil {
		t.Fatalf("unbound hash-shaped directory removed: %v", err)
	}
	list := git("worktree", "list", "--porcelain")
	if strings.Contains(list, filepath.Base(p.Dir)) || !strings.Contains(list, "unrelated-checkout") {
		t.Fatalf("wrong worktree registrations after targeted cleanup: %s", list)
	}
}

func TestManagedCheckoutHeadDriftAndCancelableRepoLock(t *testing.T) {
	m, p := setupManagedSnapshot(t)
	ctx := t.Context()
	if _, err := runGit(ctx, p.Dir, "commit", "--allow-empty", "-m", "unexpected-local-commit"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.InspectWorktree(ctx, p.Repo, p.Dir, p.Branch); err == nil {
		t.Fatal("unexpected HEAD presented as bound revision")
	}
	if n := m.PruneGroupWorktrees(ctx, "room", nil); n != 0 {
		t.Fatal("pruned unexpected HEAD")
	}
	cold := NewManager(m.dataDir, "owner")
	for _, mgr := range []*Manager{m, cold} {
		if _, err := mgr.InspectBoundWorktree(ctx, "room", p.Repo, p.Dir, p.Branch); err == nil {
			t.Fatal("adopted a divergent local commit")
		}
		if _, err := mgr.SyncWorktree(ctx, "room", p.Repo, p.Dir, p.Branch, 0, 0, true); err == nil {
			t.Fatal("overwrote divergent local commit during sync")
		}
		if n := mgr.PruneGroupWorktrees(ctx, "room", nil, p); n != 0 {
			t.Fatal("pruned divergent local commit")
		}
	}
	scratch := filepath.Join(p.Dir, "scratch.txt")
	if err := os.WriteFile(scratch, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cold.CleanManagedWorktree(ctx, "room", p.Repo, p.Dir, p.Branch); err == nil {
		t.Fatal("attempted cleanup of divergent cold snapshot")
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Fatal(err)
	}
	lock := m.lockForKey("repo:" + normalizeCachePath(filepath.Join(p.Repo, ".git")))
	if err := lock.lock(ctx); err != nil {
		t.Fatal(err)
	}
	defer lock.unlock()
	wait, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := lock.lock(wait); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting for shared repo lock: %v", err)
	}
}

func TestManagedCheckoutPinsCoreWorktreeAndAllowsForwardSync(t *testing.T) {
	m, p := setupManagedSnapshot(t)
	ctx := t.Context()
	external := t.TempDir()
	file := filepath.Join(external, "a.txt")
	if err := os.WriteFile(file, []byte("must survive"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"commit", "--allow-empty", "-m", "legitimate-update"}, {"push", "origin", p.Branch}, {"config", "extensions.worktreeConfig", "true"}} {
		if _, err := runGit(ctx, p.Repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runGit(ctx, p.Dir, "config", "--worktree", "core.worktree", external); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.Dir, "a.txt"), []byte("scratch"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.CleanManagedWorktree(ctx, "room", p.Repo, p.Dir, p.Branch); err != nil {
		t.Fatal(err)
	}
	cold := NewManager(m.dataDir, "owner")
	res, err := cold.SyncWorktree(ctx, "room", p.Repo, p.Dir, p.Branch, 0, 0, true)
	if err != nil || !res.Synced || res.Subject != "legitimate-update" {
		t.Fatalf("cold forward sync failed: %+v %v", res, err)
	}
	if raw, err := os.ReadFile(file); err != nil || string(raw) != "must survive" {
		t.Fatalf("core.worktree redirected cleanup: %q %v", raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(p.Dir, "a.txt")); err != nil || strings.TrimSpace(string(raw)) != "v1" {
		t.Fatalf("managed file not restored: %q %v", raw, err)
	}
}

func TestManagedCleanupDoesNotPruneOtherRepositoriesOnFailedAdd(t *testing.T) {
	m, p := setupManagedSnapshot(t)
	ctx := t.Context()
	m.gitRun = func(ctx context.Context, dir string, args ...string) (string, error) {
		if len(args) > 1 && args[0] == "worktree" {
			switch args[1] {
			case "add":
				if _, err := runGit(ctx, dir, args...); err != nil {
					t.Fatal(err)
				}
				return "", errors.New("simulated failure after registration")
			case "prune":
				t.Fatal("repository-wide prune is not allowed")
			}
		}
		return runGit(ctx, dir, args...)
	}
	other, _, err := m.EnsureWorktree(ctx, "other-room", p.Repo, p.Branch)
	if err == nil {
		t.Fatal("fault injection did not run")
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatalf("failed registration not removed: %v", err)
	}
	m.gitRun = nil
	if _, _, err = m.EnsureWorktree(ctx, "other-room", p.Repo, p.Branch); err != nil {
		t.Fatalf("clean retry failed: %v", err)
	}
}

func TestManagedCheckoutRecoversFromInterruptedVerification(t *testing.T) {
	m, p := setupManagedSnapshot(t)
	ctx := t.Context()
	for _, stage := range []string{"checkout", "log", "status"} {
		t.Run(stage, func(t *testing.T) {
			for _, args := range [][]string{{"commit", "--allow-empty", "-m", stage}, {"push", "origin", p.Branch}} {
				if _, err := runGit(ctx, p.Repo, args...); err != nil {
					t.Fatal(err)
				}
			}
			var checkedOut, injected bool
			m.gitRun = func(ctx context.Context, dir string, args ...string) (string, error) {
				if slices.Contains(args, "checkout") {
					if _, err := runGit(ctx, dir, args...); err != nil {
						t.Fatal(err)
					}
					checkedOut = true
					if stage != "checkout" {
						return "", nil
					}
				}
				if checkedOut && slices.Contains(args, stage) {
					injected = true
					return "", context.Canceled
				}
				return runGit(ctx, dir, args...)
			}
			_, err := m.SyncWorktree(ctx, "room", p.Repo, p.Dir, p.Branch, 0, 0, true)
			m.gitRun = nil
			if err == nil || !injected {
				t.Fatalf("post-checkout %s failure not exercised: %v", stage, err)
			}
			m = NewManager(m.dataDir, "owner")
			res, err := m.SyncWorktree(ctx, "room", p.Repo, p.Dir, p.Branch, 0, 0, true)
			if err != nil || res.Subject != stage || !res.Synced {
				t.Fatalf("checkout pinned to stale commit: %+v %v", res, err)
			}
		})
	}
}

func TestManagedSnapshotInvalidRecordProtectsCheckout(t *testing.T) {
	m, p := setupManagedSnapshot(t)
	ctx := t.Context()
	other, _, err := m.EnsureWorktree(ctx, "other", p.Repo, p.Branch)
	if err != nil {
		t.Fatal(err)
	}
	root, err := m.snapshotRoot(false)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	swapped, err := root.ReadFile(snapshotName(other))
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{swapped, []byte("{"), []byte("{}"), make([]byte, 1025)} {
		if err := replaceFile(root, snapshotName(p.Dir), data); err != nil {
			t.Fatal(err)
		}
		cold := NewManager(m.dataDir, "owner")
		if _, err := cold.InspectBoundWorktree(ctx, "room", p.Repo, p.Dir, p.Branch); err == nil {
			t.Fatal("read through invalid record")
		}
		if _, err := cold.SyncWorktree(ctx, "room", p.Repo, p.Dir, p.Branch, 0, 0, true); err == nil {
			t.Fatal("silently replaced invalid record")
		}
		if cold.PruneGroupWorktrees(ctx, "room", nil, p) != 0 {
			t.Fatal("pruned with invalid record")
		}
		file := filepath.Join(p.Dir, "scratch")
		if err := os.WriteFile(file, []byte("retain"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := cold.CleanManagedWorktree(ctx, "room", p.Repo, p.Dir, p.Branch); err == nil {
			t.Fatal("cleanup through invalid record")
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
}

func TestManagedSnapshotRechecksAfterFetch(t *testing.T) {
	m, p := setupManagedSnapshot(t)
	file := filepath.Join(p.Dir, "scratch")
	m.gitRun = func(ctx context.Context, dir string, args ...string) (string, error) {
		out, err := runGit(ctx, dir, args...)
		if err == nil && args[0] == "fetch" {
			err = os.WriteFile(file, []byte("unexpected"), 0600)
		}
		return out, err
	}
	if _, err := m.SyncWorktree(t.Context(), "room", p.Repo, p.Dir, p.Branch, 0, 0, true); !errors.Is(err, errDirtyWorktree) {
		t.Fatalf("accepted a checkout modified during fetch: %v", err)
	}
	if _, err := m.InspectBoundWorktree(t.Context(), "room", p.Repo, p.Dir, p.Branch); !errors.Is(err, errDirtyWorktree) {
		t.Fatalf("cached a dirty snapshot: %v", err)
	}
}

func TestManagedSnapshotWriteFailureStopsBeforeCheckout(t *testing.T) {
	m, p := setupManagedSnapshot(t)
	ctx := t.Context()
	for _, args := range [][]string{{"commit", "--allow-empty", "-m", "update"}, {"push", "origin", p.Branch}} {
		if _, err := runGit(ctx, p.Repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	// The warm manager knows the original HEAD. Simulate the private
	// directory becoming unavailable after startup but before checkout.
	records := filepath.Join(m.dataDir, "private", "worktrees")
	if err := os.Rename(records, records+"-saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(records, []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SyncWorktree(ctx, "room", p.Repo, p.Dir, p.Branch, 0, 0, true); !errors.Is(err, errSnapshotIO) {
		t.Fatalf("unexpected sync result: %v", err)
	}
	if got, err := runGit(ctx, p.Dir, "log", "-1", "--format=%s"); err != nil || strings.TrimSpace(got) != "initial v1" {
		t.Fatal("changed HEAD before persisting checkout target")
	}
	if err := os.Remove(records); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(records+"-saved", records); err != nil {
		t.Fatal(err)
	}
	cold := NewManager(m.dataDir, "owner")
	res, err := cold.SyncWorktree(ctx, "room", p.Repo, p.Dir, p.Branch, 0, 0, true)
	if err != nil || !res.Synced || res.Subject != "update" {
		t.Fatalf("retry after restoring private directory failed: %+v %v", res, err)
	}
}
