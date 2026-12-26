package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorkspaceContextAndFAQ(t *testing.T) {
	mgr := NewManager(t.TempDir(), "负责人")
	chatID := "wr_group_123"

	dir, err := mgr.EnsureGroupLayout(chatID)
	if err != nil {
		t.Fatalf("EnsureGroupLayout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "docs")); err != nil {
		t.Fatalf("missing docs dir: %v", err)
	}

	tmpl := mgr.DefaultContextTemplate("orders", "feat/checkout", "SIT3 联调环境")
	h1, err := mgr.WriteContext(chatID, tmpl)
	if err != nil {
		t.Fatalf("WriteContext: %v", err)
	}
	h2, err := mgr.AppendFAQ(chatID, "为什么领券失败", "优惠券库存未配置", "admin1")
	if err != nil {
		t.Fatalf("AppendFAQ: %v", err)
	}
	if h1 == h2 {
		t.Fatal("expected ContextHash to change after AppendFAQ")
	}
	faq := mgr.ReadFAQ(chatID)
	if !strings.Contains(faq, "优惠券库存未配置") {
		t.Fatalf("unexpected FAQ content: %s", faq)
	}
}

func TestWorktreeCreateAndSync(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remote.git")
	origin := filepath.Join(tmp, "origin")
	dataDir := filepath.Join(tmp, "botdata")

	// Set up bare remote + local working repo
	if _, err := runGit(ctx, tmp, "init", "--bare", remote); err != nil {
		t.Skipf("git not available: %v", err)
	}
	if _, err := runGit(ctx, tmp, "clone", remote, origin); err != nil {
		t.Fatal(err)
	}
	_, _ = runGit(ctx, origin, "config", "user.email", "test@example.com")
	_, _ = runGit(ctx, origin, "config", "user.name", "Test")
	if _, err := runGit(ctx, origin, "checkout", "-b", "feat/demo"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, origin, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, origin, "commit", "-m", "initial v1"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, origin, "push", "-u", "origin", "feat/demo"); err != nil {
		t.Fatal(err)
	}

	// Note: origin STILL has feat/demo checked out! EnsureWorktree must still succeed via --detach.
	mgr := NewManager(dataDir, "负责人")
	wtDir, res1, err := mgr.EnsureWorktree(ctx, "chat-wt", origin, "feat/demo")
	if err != nil {
		t.Fatalf("EnsureWorktree failed while branch checked out in origin: %v", err)
	}
	if !res1.Synced || res1.Subject != "initial v1" {
		t.Fatalf("unexpected res1: %+v", res1)
	}

	// Push v2 from origin and verify SyncWorktree picks it up.
	if err := os.WriteFile(filepath.Join(origin, "a.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = runGit(ctx, origin, "add", ".")
	_, _ = runGit(ctx, origin, "commit", "-m", "update v2")
	_, _ = runGit(ctx, origin, "push", "origin", "feat/demo")

	// Within TTL, non-forced sync should skip.
	resSkip, err := mgr.SyncWorktree(ctx, "chat-wt", origin, wtDir, "feat/demo", time.Now().Unix(), 5*time.Minute, false)
	if err != nil || resSkip.Synced {
		t.Fatalf("expected TTL skip, got %+v, %v", resSkip, err)
	}

	// Forced sync should pull v2.
	res2, err := mgr.SyncWorktree(ctx, "chat-wt", origin, wtDir, "feat/demo", time.Now().Unix(), 5*time.Minute, true)
	if err != nil || !res2.Synced || res2.Subject != "update v2" {
		t.Fatalf("expected sync to v2, got %+v, %v", res2, err)
	}
	raw, err := os.ReadFile(filepath.Join(wtDir, "a.txt"))
	if err != nil || strings.TrimSpace(string(raw)) != "v2" {
		t.Fatalf("worktree file not updated: %q, %v", string(raw), err)
	}
}
