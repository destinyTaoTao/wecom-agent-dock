package workspace

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func TestSwapRepositoriesAndFailedRemote(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	m := NewManager(filepath.Join(tmp, "data"), "x")
	git := func(d string, args ...string) {
		if _, err := runGit(ctx, d, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, label := range []string{"repoA", "repoB"} {
		d := filepath.Join(tmp, label)
		git(tmp, "init", "-b", "main", d)
		git(d, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", label)
		_, res, e := m.EnsureWorktree(ctx, "chat", d, "main")
		if e != nil {
			t.Fatal(e)
		}
		t.Logf("requested=%s got=%s synced=%v", label, res.Subject, res.Synced)
		if res.Subject != label {
			t.Error("wrong repository")
		}
	}
	d := filepath.Join(tmp, "repoB")
	git(d, "remote", "add", "origin", filepath.Join(tmp, "missing.git"))
	if _, e := os.Stat(d); e != nil {
		t.Fatal(e)
	}
	res, e := m.SyncWorktree(ctx, "chat", d, m.branchDir("chat", d, "main"), "main", 0, 0, true)
	if e == nil || res.Synced {
		t.Error("nonexistent remote reported synced")
	}
}

func TestCleanupPrivateHomes(t *testing.T) {
	tmp := t.TempDir()
	m := NewManager(tmp, "x")
	oldDir := filepath.Join(tmp, "private", "claude", "oldhash")
	newDir := filepath.Join(tmp, "private", "claude", "newhash")
	if err := os.MkdirAll(oldDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(newDir, 0700); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(oldDir, "mcp.json")
	if err := os.WriteFile(oldFile, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(oldFile, past, past)
	_ = os.Chtimes(oldDir, past, past)

	n, err := m.CleanupPrivateHomes(24 * time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("expected 1 cleaned private home, got n=%d err=%v", n, err)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatal("old private home was not removed")
	}
	if _, err := os.Stat(newDir); err != nil {
		t.Fatal("fresh private home was wrongly removed")
	}
}

func TestSaveListDeleteDocs(t *testing.T) {
	tmp := t.TempDir()
	m := NewManager(tmp, "x")
	saved, err := m.SaveDocs("chat1", "", nil, []wecom.MediaAttachment{
		{Kind: "file", FileName: "spec.md", Data: []byte("hello spec")},
	})
	if err != nil || len(saved) != 1 || saved[0] != "spec.md" {
		t.Fatalf("SaveDocs failed: %v %v", saved, err)
	}
	docs, err := m.ListDocs("chat1")
	if err != nil || len(docs) != 1 || docs[0].Name != "spec.md" {
		t.Fatalf("ListDocs failed: %+v %v", docs, err)
	}
	if err := m.DeleteDoc("chat1", "../spec.md"); err == nil {
		t.Fatal("DeleteDoc allowed path traversal")
	}
	if err := m.DeleteDoc("chat1", "spec.md"); err != nil {
		t.Fatalf("DeleteDoc failed: %v", err)
	}
	docs, _ = m.ListDocs("chat1")
	if len(docs) != 0 {
		t.Fatalf("expected empty docs after delete, got %+v", docs)
	}
}

func TestConcurrentDocNames(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			name, err := archiveDoc(dir, "shared.md", []byte{byte(i)})
			if err != nil {
				t.Error(err)
				return
			}
			content, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil || len(content) != 1 || content[0] != byte(i) {
				t.Error("unexpected attachment content")
			}
		})
	}
	wg.Wait()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 24 {
		t.Fatalf("expected 24 documents, got %d (%v)", len(files), err)
	}
}
