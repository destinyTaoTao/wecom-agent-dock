package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type gitCall struct {
	dir  string
	args []string
}

type gitSpy struct {
	mu    sync.Mutex
	calls []gitCall
}

func (s *gitSpy) run(ctx context.Context, dir string, args ...string) (string, error) {
	s.mu.Lock()
	s.calls = append(s.calls, gitCall{dir: dir, args: slices.Clone(args)})
	s.mu.Unlock()
	return runGit(ctx, dir, args...)
}

func (s *gitSpy) reset() {
	s.mu.Lock()
	s.calls = nil
	s.mu.Unlock()
}

func (s *gitSpy) snapshot() []gitCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]gitCall, len(s.calls))
	copy(out, s.calls)
	return out
}

func (s *gitSpy) countSubcmd(sub string) int {
	n := 0
	for _, c := range s.snapshot() {
		for _, a := range c.args {
			if a == sub {
				n++
				break
			}
		}
	}
	return n
}

func setupTestRepoWithRemote(t *testing.T, branch string) (remote, origin, dataDir string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	remote = filepath.Join(tmp, "remote.git")
	origin = filepath.Join(tmp, "origin")
	dataDir = filepath.Join(tmp, "botdata")

	if _, err := runGit(ctx, tmp, "init", "--bare", remote); err != nil {
		t.Skipf("git not available: %v", err)
	}
	if _, err := runGit(ctx, tmp, "clone", remote, origin); err != nil {
		t.Fatal(err)
	}
	_, _ = runGit(ctx, origin, "config", "user.email", "test@example.com")
	_, _ = runGit(ctx, origin, "config", "user.name", "Test")
	if _, err := runGit(ctx, origin, "checkout", "-b", branch); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(origin, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "sub", "b.txt"), []byte("nested-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, origin, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, origin, "commit", "-m", "initial v1"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, origin, "push", "-u", "origin", branch); err != nil {
		t.Fatal(err)
	}
	return remote, origin, dataDir
}

func TestInspectWorktreeCacheHitAndDirtyDetection(t *testing.T) {
	ctx := context.Background()
	_, origin, dataDir := setupTestRepoWithRemote(t, "feat/demo")

	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	mgr := NewManager(dataDir, "负责人")
	mgr.nowFunc = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	spy := &gitSpy{}
	mgr.gitRun = spy.run

	wtDir, res1, err := mgr.EnsureWorktree(ctx, "chat-inspect", origin, "feat/demo")
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}

	// A. Cache hit immediately after EnsureWorktree -> 0 git subprocesses.
	spy.reset()
	insp1, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo")
	if err != nil {
		t.Fatalf("InspectWorktree cache hit failed: %v", err)
	}
	if insp1.Commit != res1.Commit || insp1.Ref != "feat/demo" {
		t.Fatalf("unexpected cached inspect result: %+v (want commit %q)", insp1, res1.Commit)
	}
	if got := len(spy.snapshot()); got != 0 {
		t.Fatalf("expected 0 git subprocesses on cache hit, got %d: %+v", got, spy.snapshot())
	}

	// Still within 15s TTL -> 0 git subprocesses.
	advance(10 * time.Second)
	insp2, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo")
	if err != nil || insp2.Commit != res1.Commit {
		t.Fatalf("InspectWorktree within TTL failed: %+v %v", insp2, err)
	}
	if got := len(spy.snapshot()); got != 0 {
		t.Fatalf("expected 0 git subprocesses within TTL, got %d", got)
	}

	// B. Top-level untracked file changes worktree dir mtime -> immediate cache miss + dirty rejection.
	untracked := filepath.Join(wtDir, "untracked.tmp")
	if err := os.WriteFile(untracked, []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Ensure mtime strictly moves even on coarse-tick filesystems.
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(wtDir, future, future)

	spy.reset()
	if _, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo"); err == nil || !strings.Contains(err.Error(), "本地改动") {
		t.Fatalf("expected dirty worktree rejection on untracked file, got err=%v", err)
	}
	if got := len(spy.snapshot()); got != 1 || spy.countSubcmd("status") != 1 {
		t.Fatalf("expected exactly 1 git status call on cache miss, got %+v", spy.snapshot())
	}

	// Clean up untracked file -> re-validates with 1 git status (shortCommit cached), then caches again.
	if err := os.Remove(untracked); err != nil {
		t.Fatal(err)
	}
	spy.reset()
	inspClean, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo")
	if err != nil || inspClean.Commit != res1.Commit {
		t.Fatalf("InspectWorktree after cleanup failed: %+v %v", inspClean, err)
	}
	if got := len(spy.snapshot()); got != 1 {
		t.Fatalf("expected 1 git subprocess on re-validation with cached shortCommit, got %d: %+v", got, spy.snapshot())
	}
	spy.reset()
	if _, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo"); err != nil {
		t.Fatalf("InspectWorktree cached retry failed: %v", err)
	}
	if got := len(spy.snapshot()); got != 0 {
		t.Fatalf("expected 0 git subprocesses after re-cache, got %d", got)
	}

	// C. Staging a change updates .git/index mtime/size -> immediate detection within TTL.
	if err := os.WriteFile(filepath.Join(wtDir, "a.txt"), []byte("staged-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wtDir, "add", "a.txt"); err != nil {
		t.Fatal(err)
	}
	spy.reset()
	if _, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo"); err == nil || !strings.Contains(err.Error(), "本地改动") {
		t.Fatalf("expected dirty rejection after git add, got err=%v", err)
	}
	if _, err := runGit(ctx, wtDir, "reset", "--hard", "HEAD"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo"); err != nil {
		t.Fatalf("InspectWorktree after reset failed: %v", err)
	}

	// D. Deep nested file modified in-place (top-level dir mtime & index unchanged):
	//    1) SyncWorktree MUST immediately detect dirty and refuse to overwrite (bypasses inspect cache).
	//    2) InvalidateWorktreeCache + InspectWorktree MUST immediately detect dirty.
	//    3) Expired TTL MUST detect dirty without explicit invalidation.
	nested := filepath.Join(wtDir, "sub", "b.txt")
	nestedOrig, err := os.ReadFile(nested)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nested, []byte("nested-dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SyncWorktree(ctx, "chat-inspect", origin, wtDir, "feat/demo", 0, 0, true); err == nil || !strings.Contains(err.Error(), "本地改动") {
		t.Fatalf("SyncWorktree must reject in-place nested dirty file immediately, got err=%v", err)
	}
	// Restore temporarily to re-warm cache, then test explicit invalidation & TTL expiry.
	if err := os.WriteFile(nested, nestedOrig, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo"); err != nil {
		t.Fatalf("re-warm failed: %v", err)
	}
	if err := os.WriteFile(nested, []byte("nested-dirty-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr.InvalidateWorktreeCache(wtDir)
	if _, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo"); err == nil || !strings.Contains(err.Error(), "本地改动") {
		t.Fatalf("InspectWorktree after InvalidateWorktreeCache must catch nested dirty file, got err=%v", err)
	}
	// Re-warm clean, modify nested file, advance clock past 15s TTL -> must catch dirty.
	if err := os.WriteFile(nested, nestedOrig, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo"); err != nil {
		t.Fatalf("re-warm before TTL test failed: %v", err)
	}
	if err := os.WriteFile(nested, []byte("nested-dirty-ttl\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	advance(16 * time.Second)
	if _, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo"); err == nil || !strings.Contains(err.Error(), "本地改动") {
		t.Fatalf("InspectWorktree after TTL expiry must catch nested dirty file, got err=%v", err)
	}
	if err := os.WriteFile(nested, nestedOrig, 0o644); err != nil {
		t.Fatal(err)
	}

	// E. Pure-Go structural safety rejections require 0 git subprocesses even with warm cache.
	if _, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo"); err != nil {
		t.Fatalf("re-warm before structural checks failed: %v", err)
	}
	otherRepo := filepath.Join(t.TempDir(), "other")
	if _, err := runGit(ctx, filepath.Dir(otherRepo), "init", "-b", "main", otherRepo); err != nil {
		t.Fatal(err)
	}
	spy.reset()
	if _, err := mgr.InspectWorktree(ctx, otherRepo, wtDir, "feat/demo"); err == nil || !strings.Contains(err.Error(), "源仓库不匹配") {
		t.Fatalf("expected mismatched repo error, got err=%v", err)
	}
	if got := len(spy.snapshot()); got != 0 {
		t.Fatalf("expected 0 git subprocesses for mismatched repo rejection, got %d", got)
	}

	// Normal repo directory (.git is a dir, not a regular file) -> 0 git subprocesses.
	spy.reset()
	if _, err := mgr.InspectWorktree(ctx, origin, origin, "feat/demo"); err == nil || !strings.Contains(err.Error(), "非独立 worktree") {
		t.Fatalf("expected non-worktree rejection for origin repo, got err=%v", err)
	}
	if got := len(spy.snapshot()); got != 0 {
		t.Fatalf("expected 0 git subprocesses for non-worktree rejection, got %d", got)
	}

	// Cancelled context returns immediately with 0 git subprocesses.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	spy.reset()
	if _, err := mgr.InspectWorktree(cancelled, origin, wtDir, "feat/demo"); err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if got := len(spy.snapshot()); got != 0 {
		t.Fatalf("expected 0 git subprocesses on cancelled context, got %d", got)
	}

	// Switching worktree to a named branch (non-detached HEAD) -> rejected in 0 git subprocesses.
	if _, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo"); err != nil {
		t.Fatalf("warm cache before branch switch failed: %v", err)
	}
	if _, err := runGit(ctx, wtDir, "checkout", "-b", "non-detached-test"); err != nil {
		t.Fatal(err)
	}
	spy.reset()
	if _, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/demo"); err == nil || !strings.Contains(err.Error(), "detached HEAD") {
		t.Fatalf("expected detached HEAD rejection, got err=%v", err)
	}
	if got := len(spy.snapshot()); got != 0 {
		t.Fatalf("expected 0 git subprocesses for non-detached HEAD rejection, got %d", got)
	}

	// F. Cold Manager (simulating restart) validates with <= 2 calls on first inspect,
	//    0 calls within TTL, and only 1 call (status) on TTL expiry.
	if _, err := runGit(ctx, wtDir, "checkout", "--detach", "HEAD"); err != nil {
		t.Fatal(err)
	}
	coldNow := now
	coldMgr := NewManager(dataDir, "负责人")
	coldMgr.nowFunc = func() time.Time { return coldNow }
	coldSpy := &gitSpy{}
	coldMgr.gitRun = coldSpy.run

	coldRes, err := coldMgr.InspectWorktree(ctx, origin, wtDir, "feat/demo")
	if err != nil || coldRes.Commit != res1.Commit {
		t.Fatalf("cold InspectWorktree failed: %+v %v", coldRes, err)
	}
	if got := len(coldSpy.snapshot()); got != 2 {
		t.Fatalf("expected 2 git calls on cold start (status + rev-parse --short), got %d: %+v", got, coldSpy.snapshot())
	}
	coldSpy.reset()
	if _, err := coldMgr.InspectWorktree(ctx, origin, wtDir, "feat/demo"); err != nil {
		t.Fatalf("coldMgr cached hit failed: %v", err)
	}
	if got := len(coldSpy.snapshot()); got != 0 {
		t.Fatalf("expected 0 git calls on warm hit, got %d", got)
	}
	coldNow = coldNow.Add(20 * time.Second)
	coldSpy.reset()
	if _, err := coldMgr.InspectWorktree(ctx, origin, wtDir, "feat/demo"); err != nil {
		t.Fatalf("coldMgr post-TTL refresh failed: %v", err)
	}
	if got := len(coldSpy.snapshot()); got != 1 || coldSpy.countSubcmd("status") != 1 {
		t.Fatalf("expected 1 git status call on post-TTL refresh, got %d: %+v", got, coldSpy.snapshot())
	}
}

func TestSyncWorktreeSkipsCheckoutWhenCommitUnchanged(t *testing.T) {
	ctx := context.Background()
	_, origin, dataDir := setupTestRepoWithRemote(t, "feat/skip")

	mgr := NewManager(dataDir, "负责人")
	spy := &gitSpy{}
	mgr.gitRun = spy.run

	wtDir, res1, err := mgr.EnsureWorktree(ctx, "chat-sync", origin, "feat/skip")
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}

	// 1. Force sync when remote is unchanged -> MUST skip `git checkout --detach`,
	//    return Synced: true, and refresh inspect cache.
	spy.reset()
	resSame, err := mgr.SyncWorktree(ctx, "chat-sync", origin, wtDir, "feat/skip", 0, 0, true)
	if err != nil {
		t.Fatalf("SyncWorktree unchanged failed: %v", err)
	}
	if !resSame.Synced || resSame.Commit != res1.Commit || resSame.Subject != "initial v1" {
		t.Fatalf("unexpected unchanged sync result: %+v (want commit %q)", resSame, res1.Commit)
	}
	if got := spy.countSubcmd("checkout"); got != 0 {
		t.Fatalf("expected 0 checkout commands when HEAD == target hash, got %d: %+v", got, spy.snapshot())
	}

	// InspectWorktree immediately after unchanged sync hits refreshed cache (0 git calls).
	spy.reset()
	insp, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/skip")
	if err != nil || insp.Commit != res1.Commit {
		t.Fatalf("InspectWorktree after unchanged sync failed: %+v %v", insp, err)
	}
	if got := len(spy.snapshot()); got != 0 {
		t.Fatalf("expected 0 git calls on InspectWorktree after unchanged sync, got %d", got)
	}

	// 2. Push new commit v2 -> SyncWorktree MUST execute checkout --detach and update files.
	if err := os.WriteFile(filepath.Join(origin, "a.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, origin, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, origin, "commit", "-m", "update v2"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, origin, "push", "origin", "feat/skip"); err != nil {
		t.Fatal(err)
	}

	spy.reset()
	resUpdated, err := mgr.SyncWorktree(ctx, "chat-sync", origin, wtDir, "feat/skip", 0, 0, true)
	if err != nil {
		t.Fatalf("SyncWorktree updated failed: %v", err)
	}
	if !resUpdated.Synced || resUpdated.Subject != "update v2" || resUpdated.Commit == res1.Commit {
		t.Fatalf("unexpected updated sync result: %+v", resUpdated)
	}
	if got := spy.countSubcmd("checkout"); got != 1 {
		t.Fatalf("expected 1 checkout command when commit changed, got %d: %+v", got, spy.snapshot())
	}
	raw, err := os.ReadFile(filepath.Join(wtDir, "a.txt"))
	if err != nil || strings.TrimSpace(string(raw)) != "v2" {
		t.Fatalf("worktree file not updated to v2: %q %v", string(raw), err)
	}

	// InspectWorktree immediately after checkout hits refreshed cache with v2 commit (0 git calls).
	spy.reset()
	insp2, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/skip")
	if err != nil || insp2.Commit != resUpdated.Commit {
		t.Fatalf("InspectWorktree after checkout failed: %+v %v", insp2, err)
	}
	if got := len(spy.snapshot()); got != 0 {
		t.Fatalf("expected 0 git calls after updated sync, got %d", got)
	}

	// 3. Even when remote is unchanged at v2, dirty worktree MUST still be rejected by SyncWorktree.
	if err := os.WriteFile(filepath.Join(wtDir, "a.txt"), []byte("local-hack\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if resDirty, err := mgr.SyncWorktree(ctx, "chat-sync", origin, wtDir, "feat/skip", 0, 0, true); err == nil || resDirty.Synced {
		t.Fatalf("SyncWorktree must reject dirty worktree even on same commit, got res=%+v err=%v", resDirty, err)
	}
}

func TestReadContextBundleAndDocsHash(t *testing.T) {
	mgr := NewManager(t.TempDir(), "负责人")
	chatID := "group_bundle_1"

	// Empty state before layout creation.
	emptyBundle := mgr.ReadContextBundle(chatID)
	if emptyBundle.ContextMD != "" || emptyBundle.FAQMD != "" || len(emptyBundle.DocNames) != 0 {
		t.Fatalf("unexpected empty bundle: %+v", emptyBundle)
	}
	if emptyBundle.Hash != mgr.ContextHash(chatID) || len(emptyBundle.Hash) != 16 {
		t.Fatalf("bundle hash mismatch: bundle=%q hash=%q", emptyBundle.Hash, mgr.ContextHash(chatID))
	}

	if _, err := mgr.EnsureGroupLayout(chatID); err != nil {
		t.Fatal(err)
	}
	hCtx, err := mgr.WriteContext(chatID, "# 群背景\n- 环境说明：SIT3")
	if err != nil {
		t.Fatal(err)
	}
	hFAQ, err := mgr.AppendFAQ(chatID, "超时原因", "下游网关超时 5s", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if hCtx == hFAQ {
		t.Fatal("expected ContextHash to change after AppendFAQ")
	}

	b0 := mgr.ReadContextBundle(chatID)
	if b0.Hash != hFAQ || b0.Hash != mgr.ContextHash(chatID) {
		t.Fatalf("hash mismatch: bundle=%q faq=%q ctxHash=%q", b0.Hash, hFAQ, mgr.ContextHash(chatID))
	}
	if b0.ContextMD != mgr.ReadContext(chatID) || b0.FAQMD != mgr.ReadFAQ(chatID) {
		t.Fatalf("bundle content mismatch: %+v", b0)
	}
	if len(b0.DocNames) != 0 {
		t.Fatalf("expected no docs yet, got %v", b0.DocNames)
	}

	// Hidden files and subdirectories under docs/ must be ignored.
	docsDir := mgr.DocsDir(chatID)
	if err := os.WriteFile(filepath.Join(docsDir, ".hidden"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(docsDir, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docsDir, "nested", "ignored.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	bIgnored := mgr.ReadContextBundle(chatID)
	if bIgnored.Hash != b0.Hash || len(bIgnored.DocNames) != 0 {
		t.Fatalf("hidden files/dirs should not affect hash or DocNames: before=%+v after=%+v", b0, bIgnored)
	}

	// Archiving a doc via SaveDocs immediately changes ContextHash and populates DocNames.
	if _, err := mgr.SaveDocs(chatID, "", nil, []wecom.MediaAttachment{
		{Kind: "file", FileName: "api-v1.md", Data: []byte("endpoint A")},
	}); err != nil {
		t.Fatal(err)
	}
	b1 := mgr.ReadContextBundle(chatID)
	if b1.Hash == b0.Hash {
		t.Fatal("expected ContextHash to change after SaveDocs")
	}
	if b1.Hash != mgr.ContextHash(chatID) {
		t.Fatalf("ReadContextBundle.Hash != ContextHash: %q vs %q", b1.Hash, mgr.ContextHash(chatID))
	}
	if !slices.Equal(b1.DocNames, []string{"api-v1.md"}) {
		t.Fatalf("unexpected DocNames: %v", b1.DocNames)
	}

	// Modifying an archived doc changes ContextHash.
	docPath := filepath.Join(docsDir, "api-v1.md")
	if err := os.WriteFile(docPath, []byte("endpoint A updated with more content"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(docPath, future, future)
	bMod := mgr.ReadContextBundle(chatID)
	if bMod.Hash == b1.Hash {
		t.Fatal("expected ContextHash to change after modifying archived doc")
	}

	// Deleting the doc via DeleteDoc restores hash to pre-doc state.
	if err := mgr.DeleteDoc(chatID, "api-v1.md"); err != nil {
		t.Fatal(err)
	}
	bDel := mgr.ReadContextBundle(chatID)
	if bDel.Hash != b0.Hash || len(bDel.DocNames) != 0 {
		t.Fatalf("expected DeleteDoc to update hash back to pre-doc state: got %+v want hash %q", bDel, b0.Hash)
	}

	// Cap DocNames at 20 sorted by newest ModTime first (tie-broken by name ascending),
	// while still hashing all 25 files.
	baseTime := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	for i := 1; i <= 25; i++ {
		name := fmt.Sprintf("doc_%02d.md", i)
		p := filepath.Join(docsDir, name)
		if err := os.WriteFile(p, []byte(fmt.Sprintf("content-%d", i)), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := baseTime.Add(time.Duration(i) * time.Minute)
		// Give doc_24 and doc_25 identical mtime to verify alphabetical tie-breaking.
		if i == 24 || i == 25 {
			ts = baseTime.Add(30 * time.Minute)
		}
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	b25 := mgr.ReadContextBundle(chatID)
	if len(b25.DocNames) != 20 {
		t.Fatalf("expected DocNames capped at 20, got %d: %v", len(b25.DocNames), b25.DocNames)
	}
	if b25.DocNames[0] != "doc_24.md" || b25.DocNames[1] != "doc_25.md" || b25.DocNames[2] != "doc_23.md" {
		t.Fatalf("unexpected DocNames ordering (newest first, name asc tie-break): %v", b25.DocNames[:5])
	}
	if b25.DocNames[19] != "doc_06.md" {
		t.Fatalf("expected 20th doc to be doc_06.md, got %q", b25.DocNames[19])
	}

	// Modifying the 25th oldest file (doc_01.md, outside top-20 DocNames) must still change ContextHash.
	oldest := filepath.Join(docsDir, "doc_01.md")
	if err := os.WriteFile(oldest, []byte("content-1-modified-longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(oldest, baseTime.Add(30*time.Second), baseTime.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	b25Mod := mgr.ReadContextBundle(chatID)
	if b25Mod.Hash == b25.Hash {
		t.Fatal("expected ContextHash to change when file outside top-20 DocNames is modified")
	}
}

func TestRenderContextTemplateAndBackwardCompat(t *testing.T) {
	mgr := NewManager(t.TempDir(), "值班架构师")

	// 1. Structured multi-project template.
	full := mgr.RenderContextTemplate(ContextTemplateSpec{
		Projects: []ProjectSummary{
			{Alias: "orders", Branch: "feat/checkout"},
			{Alias: "coupon", Branch: "feat/promo"},
			{Alias: "shared"},
			{},
		},
		Iteration:  "2026Q2-S3 核销联调",
		EnvNote:    "SIT3 联调环境",
		Background: "覆盖领券、下单与库存扣减链路。\n重点关注幂等重试与回滚边界。",
		Role:       "qa",
	})

	for _, want := range []string{
		"# 群背景",
		"- 绑定项目：`orders` @ `feat/checkout`、`coupon` @ `feat/promo`、`shared`",
		"- 当前迭代：2026Q2-S3 核销联调",
		"- 环境说明：SIT3 联调环境",
		"- 默认视角：测试（qa）",
		"`docs/`",
		"`FAQ.md`",
		"# 业务与联调说明",
		"覆盖领券、下单与库存扣减链路。\n重点关注幂等重试与回滚边界。",
		"# 排查规则",
		"@值班架构师",
	} {
		if !strings.Contains(full, want) {
			t.Errorf("RenderContextTemplate missing %q in:\n%s", want, full)
		}
	}

	// 2. Role formatting variants (`auto` omitted, `dev`/`pm`/custom formatted cleanly).
	autoTmpl := mgr.RenderContextTemplate(ContextTemplateSpec{Role: "auto"})
	if strings.Contains(autoTmpl, "默认视角") {
		t.Fatalf("expected role 'auto' to be omitted, got:\n%s", autoTmpl)
	}
	if strings.Contains(autoTmpl, "绑定项目") || strings.Contains(autoTmpl, "当前迭代") || strings.Contains(autoTmpl, "环境说明") || strings.Contains(autoTmpl, "业务与联调说明") {
		t.Fatalf("expected empty optional fields to be omitted cleanly, got:\n%s", autoTmpl)
	}
	if pmTmpl := mgr.RenderContextTemplate(ContextTemplateSpec{Role: "pm"}); !strings.Contains(pmTmpl, "- 默认视角：产品（pm）") {
		t.Fatalf("unexpected pm role rendering:\n%s", pmTmpl)
	}
	if devTmpl := mgr.RenderContextTemplate(ContextTemplateSpec{Role: "dev"}); !strings.Contains(devTmpl, "- 默认视角：研发（dev）") {
		t.Fatalf("unexpected dev role rendering:\n%s", devTmpl)
	}

	// 3. Backward-compatible DefaultContextTemplate.
	legacy := mgr.DefaultContextTemplate("orders", "feat/checkout", "SIT3 联调环境")
	for _, want := range []string{"orders", "feat/checkout", "SIT3 联调环境", "`docs/`", "`FAQ.md`", "@值班架构师"} {
		if !strings.Contains(legacy, want) {
			t.Errorf("DefaultContextTemplate missing %q in:\n%s", want, legacy)
		}
	}
	emptyLegacy := mgr.DefaultContextTemplate("", "", "")
	if strings.Contains(emptyLegacy, "绑定项目") || strings.Contains(emptyLegacy, "环境说明") {
		t.Fatalf("empty DefaultContextTemplate should omit blank lines:\n%s", emptyLegacy)
	}
}

func TestParsePorcelainV2StatusEdgeCases(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	cases := []struct {
		name     string
		out      string
		wantOID  string
		wantHead string
		wantDirt bool
	}{
		{
			name:     "clean detached",
			out:      "# branch.oid " + sha + "\n# branch.head (detached)\n",
			wantOID:  sha,
			wantHead: "(detached)",
			wantDirt: false,
		},
		{
			name:     "clean detached crlf",
			out:      "# branch.oid " + sha + "\r\n# branch.head (detached)\r\n",
			wantOID:  sha,
			wantHead: "(detached)",
			wantDirt: false,
		},
		{
			name:     "modified tracked file",
			out:      "# branch.oid " + sha + "\n# branch.head (detached)\n1 .M N... 100644 100644 100644 a b foo.go\n",
			wantOID:  sha,
			wantHead: "(detached)",
			wantDirt: true,
		},
		{
			name:     "untracked file",
			out:      "# branch.oid " + sha + "\n# branch.head (detached)\n? new.txt\n",
			wantOID:  sha,
			wantHead: "(detached)",
			wantDirt: true,
		},
		{
			name:     "unmerged conflict",
			out:      "# branch.oid " + sha + "\n# branch.head (detached)\nu UU N... 100644 100644 100644 100644 a b c conflict.go\n",
			wantOID:  sha,
			wantHead: "(detached)",
			wantDirt: true,
		},
		{
			name:     "non-detached branch",
			out:      "# branch.oid " + sha + "\n# branch.head main\n",
			wantOID:  sha,
			wantHead: "main",
			wantDirt: false,
		},
		{
			name:     "unborn initial",
			out:      "# branch.oid (initial)\n# branch.head main\n",
			wantOID:  "(initial)",
			wantHead: "main",
			wantDirt: false,
		},
		{
			name:     "empty output",
			out:      "",
			wantOID:  "",
			wantHead: "",
			wantDirt: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oid, head, dirty := parsePorcelainV2Status(tc.out)
			if oid != tc.wantOID || head != tc.wantHead || dirty != tc.wantDirt {
				t.Fatalf("parsePorcelainV2Status() = (%q, %q, %v), want (%q, %q, %v)", oid, head, dirty, tc.wantOID, tc.wantHead, tc.wantDirt)
			}
		})
	}
}

func TestInspectWorktreeConcurrentSafe(t *testing.T) {
	ctx := context.Background()
	_, origin, dataDir := setupTestRepoWithRemote(t, "feat/concurrent")
	mgr := NewManager(dataDir, "负责人")
	wtDir, res, err := mgr.EnsureWorktree(ctx, "chat-conc", origin, "feat/concurrent")
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 4; j++ {
				if idx%3 == 0 && j == 1 {
					mgr.InvalidateWorktreeCache(wtDir)
				}
				got, err := mgr.InspectWorktree(ctx, origin, wtDir, "feat/concurrent")
				if err != nil {
					errCh <- err
					return
				}
				if got.Commit != res.Commit {
					errCh <- fmt.Errorf("commit mismatch: got %q want %q", got.Commit, res.Commit)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent InspectWorktree error: %v", err)
	}
}

func BenchmarkInspectWorktreeCached(b *testing.B) {
	ctx := context.Background()
	tmp := b.TempDir()
	origin := filepath.Join(tmp, "origin")
	dataDir := filepath.Join(tmp, "botdata")
	if _, err := runGit(ctx, tmp, "init", "-b", "main", origin); err != nil {
		b.Skipf("git not available: %v", err)
	}
	_, _ = runGit(ctx, origin, "config", "user.email", "bench@example.com")
	_, _ = runGit(ctx, origin, "config", "user.name", "Bench")
	if err := os.WriteFile(filepath.Join(origin, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	_, _ = runGit(ctx, origin, "add", ".")
	if _, err := runGit(ctx, origin, "commit", "-m", "bench init"); err != nil {
		b.Fatal(err)
	}
	mgr := NewManager(dataDir, "负责人")
	wtDir, _, err := mgr.EnsureWorktree(ctx, "chat-bench", origin, "main")
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := mgr.InspectWorktree(ctx, origin, wtDir, "main"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkInspectWorktreeCacheMiss(b *testing.B) {
	ctx := context.Background()
	tmp := b.TempDir()
	origin := filepath.Join(tmp, "origin")
	dataDir := filepath.Join(tmp, "botdata")
	if _, err := runGit(ctx, tmp, "init", "-b", "main", origin); err != nil {
		b.Skipf("git not available: %v", err)
	}
	_, _ = runGit(ctx, origin, "config", "user.email", "bench@example.com")
	_, _ = runGit(ctx, origin, "config", "user.name", "Bench")
	if err := os.WriteFile(filepath.Join(origin, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	_, _ = runGit(ctx, origin, "add", ".")
	if _, err := runGit(ctx, origin, "commit", "-m", "bench init"); err != nil {
		b.Fatal(err)
	}
	mgr := NewManager(dataDir, "负责人")
	wtDir, _, err := mgr.EnsureWorktree(ctx, "chat-bench", origin, "main")
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		mgr.InvalidateWorktreeCache(wtDir)
		if _, err := mgr.InspectWorktree(ctx, origin, wtDir, "main"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkInspectWorktreeLegacy3Subprocesses(b *testing.B) {
	ctx := context.Background()
	tmp := b.TempDir()
	origin := filepath.Join(tmp, "origin")
	dataDir := filepath.Join(tmp, "botdata")
	if _, err := runGit(ctx, tmp, "init", "-b", "main", origin); err != nil {
		b.Skipf("git not available: %v", err)
	}
	_, _ = runGit(ctx, origin, "config", "user.email", "bench@example.com")
	_, _ = runGit(ctx, origin, "config", "user.name", "Bench")
	if err := os.WriteFile(filepath.Join(origin, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	_, _ = runGit(ctx, origin, "add", ".")
	if _, err := runGit(ctx, origin, "commit", "-m", "bench init"); err != nil {
		b.Fatal(err)
	}
	mgr := NewManager(dataDir, "负责人")
	wtDir, _, err := mgr.EnsureWorktree(ctx, "chat-bench", origin, "main")
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		repoCommonRaw, err := runGit(ctx, origin, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			b.Fatal(err)
		}
		a, err := os.Stat(strings.TrimSpace(repoCommonRaw))
		if err != nil {
			b.Fatal(err)
		}
		dirInfoRaw, err := runGit(ctx, wtDir, "rev-parse", "--path-format=absolute", "--git-common-dir", "--abbrev-ref", "HEAD", "--short", "HEAD")
		if err != nil {
			b.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(dirInfoRaw), "\n")
		st, err := os.Stat(strings.TrimSpace(lines[0]))
		if err != nil || !os.SameFile(a, st) {
			b.Fatal("mismatch")
		}
		status, err := runGit(ctx, wtDir, "status", "--porcelain", "--untracked-files=normal")
		if err != nil || status != "" {
			b.Fatal("dirty")
		}
	}
}
