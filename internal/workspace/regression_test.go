package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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
	oldDir := filepath.Join(tmp, "private", "claude", "11111111111111111111111111111111")
	newDir := filepath.Join(tmp, "private", "claude", "22222222222222222222222222222222")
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

	manual := filepath.Join(tmp, "private", "claude", "manual-backup")
	if err := os.Mkdir(manual, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(manual, past, past); err != nil {
		t.Fatal(err)
	}
	n, err := m.CleanupPrivateHomes(24 * time.Hour)
	if _, err := os.Stat(manual); err != nil {
		t.Fatal("unmanaged directory removed")
	}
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

func TestSanitizeBaseWindowsHardening(t *testing.T) {
	cases := []struct {
		name     string
		fallback string
		want     string
	}{
		{"spec.md", "fb.bin", "spec.md"},
		{"需求文档_v2.pdf", "fb.bin", "需求文档_v2.pdf"},
		{"../../etc/passwd", "fb.bin", "passwd"},
		{`C:\Users\demo\report.pdf`, "fb.bin", "report.pdf"},
		{"report.md:Zone.Identifier", "fb.bin", "report.md_Zone.Identifier"},
		{"evil.txt:$DATA", "fb.bin", "evil.txt_$DATA"},
		{"C:secret.txt", "fb.bin", "C_secret.txt"},
		{`a<b>c:d"e|f?g*h.txt`, "fb.bin", "a_b_c_d_e_f_g_h.txt"},
		{"bad\x00\x07\x1fname\x7f.txt", "fb.bin", "badname.txt"},
		{"trailing.txt...", "fb.bin", "trailing.txt"},
		{"trailing.txt   ", "fb.bin", "trailing.txt"},
		{"trailing. . .", "fb.bin", "trailing"},
		{"...", "fb.bin", "fb.bin"},
		{"   ", "fb.bin", "fb.bin"},
		{"???", "fb.bin", "fb.bin"},
		{"\x00\x01\x02", "fb.bin", "fb.bin"},
		{"CON", "fb.bin", "_CON"},
		{"prn", "fb.bin", "_prn"},
		{"Aux.txt", "fb.bin", "_Aux.txt"},
		{"NUL.tar.gz", "fb.bin", "_NUL.tar.gz"},
		{"COM1", "fb.bin", "_COM1"},
		{"com9.log", "fb.bin", "_com9.log"},
		{"LPT1 .pdf", "fb.bin", "_LPT1 .pdf"},
		{"lpt9.md", "fb.bin", "_lpt9.md"},
		{"C\x00ON.txt", "fb.bin", "_CON.txt"},
		{"CON.", "fb.bin", "_CON"},
		{"console.log", "fb.bin", "console.log"},
		{"COM10.log", "fb.bin", "COM10.log"},
	}
	for _, tc := range cases {
		got := sanitizeBase(tc.name, tc.fallback)
		if got != tc.want {
			t.Errorf("sanitizeBase(%q, %q) = %q, want %q", tc.name, tc.fallback, got, tc.want)
		}
		if strings.ContainsAny(got, `<>:"/\|?*`) {
			t.Errorf("sanitizeBase(%q) kept illegal char: %q", tc.name, got)
		}
		if strings.HasSuffix(got, ".") || strings.HasSuffix(got, " ") {
			t.Errorf("sanitizeBase(%q) kept trailing dot/space: %q", tc.name, got)
		}
	}

	// End-to-end SaveDocs + DeleteDoc safety on Windows NTFS (ADS & reserved device names).
	tmp := t.TempDir()
	m := NewManager(tmp, "x")
	saved, err := m.SaveDocs("chat-win", "", nil, []wecom.MediaAttachment{
		{Kind: "file", FileName: "CON.txt", Data: []byte("reserved")},
		{Kind: "file", FileName: "notes.md:hidden", Data: []byte("ads")},
	})
	if err != nil {
		t.Fatalf("SaveDocs failed for hardened filenames: %v", err)
	}
	if len(saved) != 2 || saved[0] != "_CON.txt" || saved[1] != "notes.md_hidden" {
		t.Fatalf("unexpected saved names: %v", saved)
	}
	if err := m.DeleteDoc("chat-win", "notes.md:hidden"); err == nil {
		t.Fatal("DeleteDoc should reject unsanitized ADS filename")
	}
	if err := m.DeleteDoc("chat-win", "CON.txt"); err == nil {
		t.Fatal("DeleteDoc should reject reserved device filename")
	}
	if err := m.DeleteDoc("chat-win", "_CON.txt"); err != nil {
		t.Fatalf("DeleteDoc should allow deleting sanitized _CON.txt: %v", err)
	}
}

func TestArchiveDocExclNoOverwriteAndErrorHandling(t *testing.T) {
	dir := t.TempDir()
	n1, err := archiveDoc(dir, "report.md", []byte("v1"))
	if err != nil || n1 != "report.md" {
		t.Fatalf("first archiveDoc failed: name=%q err=%v", n1, err)
	}
	n2, err := archiveDoc(dir, "report.md", []byte("v2"))
	if err != nil || n2 == "report.md" {
		t.Fatalf("second archiveDoc should allocate distinct name, got name=%q err=%v", n2, err)
	}
	b1, _ := os.ReadFile(filepath.Join(dir, n1))
	b2, _ := os.ReadFile(filepath.Join(dir, n2))
	if string(b1) != "v1" || string(b2) != "v2" {
		t.Fatalf("archiveDoc overwrote existing content: b1=%q b2=%q", string(b1), string(b2))
	}

	// Non-existent target dir must return error cleanly.
	if _, err := archiveDoc(filepath.Join(dir, "missing"), "x.md", []byte("data")); err == nil {
		t.Fatal("expected error when archiving into missing directory")
	}
}

func TestCleanupPrivateHomesDeepSubdirAndSkipFilter(t *testing.T) {
	tmp := t.TempDir()
	m := NewManager(tmp, "x")
	past := time.Now().Add(-48 * time.Hour)

	// 1. Fully expired deep home -> should be removed.
	oldHome := filepath.Join(tmp, "private", "claude", "33333333333333333333333333333333")
	oldNested := filepath.Join(oldHome, ".claude", "projects", "projA")
	if err := os.MkdirAll(oldNested, 0o700); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(oldNested, "old.jsonl")
	if err := os.WriteFile(oldFile, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{oldFile, oldNested, filepath.Join(oldHome, ".claude", "projects"), filepath.Join(oldHome, ".claude"), oldHome} {
		_ = os.Chtimes(p, past, past)
	}

	// 2. Active deep home whose parent directories have stale mtime (NTFS behavior),
	//    with only a 4-level deep file recently touched -> MUST be preserved!
	activeHome := filepath.Join(tmp, "private", "claude", "44444444444444444444444444444444")
	activeNested := filepath.Join(activeHome, ".claude", "projects", "projB")
	if err := os.MkdirAll(activeNested, 0o700); err != nil {
		t.Fatal(err)
	}
	activeFile := filepath.Join(activeNested, "session.jsonl")
	if err := os.WriteFile(activeFile, []byte("active"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Backdate all ancestor dirs while keeping activeFile fresh.
	for _, p := range []string{activeNested, filepath.Join(activeHome, ".claude", "projects"), filepath.Join(activeHome, ".claude"), activeHome} {
		_ = os.Chtimes(p, past, past)
	}

	// 3. Expired home protected by explicit skip filter -> MUST be preserved!
	skipHome := filepath.Join(tmp, "private", "codex", "55555555555555555555555555555555")
	if err := os.MkdirAll(skipHome, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(skipHome, past, past)

	removed, err := m.CleanupPrivateHomesWithFilter(24*time.Hour, func(homePath string) bool {
		return homePath == skipHome
	})
	if err != nil {
		t.Fatalf("CleanupPrivateHomesWithFilter failed: %v", err)
	}
	if removed != 1 {
		t.Fatalf("expected exactly 1 removed home, got %d", removed)
	}
	if _, err := os.Stat(oldHome); !os.IsNotExist(err) {
		t.Fatal("expired deep home was not removed")
	}
	if _, err := os.Stat(activeHome); err != nil {
		t.Fatalf("active deep home was wrongly deleted: %v", err)
	}
	if _, err := os.Stat(skipHome); err != nil {
		t.Fatalf("skip-protected home was wrongly deleted: %v", err)
	}
}

func TestSetAdminDisplayNameThreadSafe(t *testing.T) {
	m := NewManager(t.TempDir(), "初始负责人")
	if got := m.AdminDisplayName(); got != "初始负责人" {
		t.Fatalf("unexpected initial display name: %q", got)
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				m.SetAdminDisplayName("负责人A")
			} else {
				m.SetAdminDisplayName("")
			}
		}(i)
		go func() {
			defer wg.Done()
			tmpl := m.DefaultContextTemplate("proj", "main", "")
			if !strings.Contains(tmpl, "@") {
				t.Errorf("template missing escalation mention: %q", tmpl)
			}
		}()
	}
	wg.Wait()

	m.SetAdminDisplayName("   ")
	if got := m.AdminDisplayName(); got != "开发负责人" {
		t.Fatalf("empty SetAdminDisplayName should fallback to default, got %q", got)
	}
	m.SetAdminDisplayName("研发值班")
	if tmpl := m.DefaultContextTemplate("proj", "main", ""); !strings.Contains(tmpl, "@研发值班") {
		t.Fatalf("DefaultContextTemplate missing updated admin name: %q", tmpl)
	}
}

func archiveDoc(dir, name string, data []byte) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return archiveIn(root, name, data)
}

func TestSyncWorktreeRepoLockSerializesSharedRepoAcrossChats(t *testing.T) {
	ctx := context.Background()
	_, origin, dataDir := setupTestRepoWithRemote(t, "feat/shared")
	mgr := NewManager(dataDir, "负责人")

	var mu sync.Mutex
	inFetch := 0
	maxConcurrentFetch := 0
	mgr.gitRun = func(ctx context.Context, dir string, args ...string) (string, error) {
		isFetch := len(args) > 0 && args[0] == "fetch"
		if isFetch {
			mu.Lock()
			inFetch++
			if inFetch > maxConcurrentFetch {
				maxConcurrentFetch = inFetch
			}
			mu.Unlock()
			time.Sleep(40 * time.Millisecond)
			defer func() {
				mu.Lock()
				inFetch--
				mu.Unlock()
			}()
		}
		return runGit(ctx, dir, args...)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			chat := "chat-shared-" + string(rune('a'+idx))
			_, res, err := mgr.EnsureWorktree(ctx, chat, origin, "feat/shared")
			if err != nil {
				errs <- err
				return
			}
			if !res.Synced || res.Commit == "" {
				errs <- os.ErrInvalid
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent shared-repo EnsureWorktree failed: %v", err)
	}
	if maxConcurrentFetch != 1 {
		t.Fatalf("expected repo-level lock to serialize concurrent fetches across chats, got maxConcurrentFetch=%d", maxConcurrentFetch)
	}
}

func TestSyncWorktreeCleansUpPartialDirOnAddFailure(t *testing.T) {
	ctx := context.Background()
	_, origin, dataDir := setupTestRepoWithRemote(t, "feat/retry")
	mgr := NewManager(dataDir, "负责人")

	var failOnce sync.Once
	mgr.gitRun = func(ctx context.Context, dir string, args ...string) (string, error) {
		if len(args) >= 4 && args[0] == "worktree" && args[1] == "add" {
			var injected error
			failOnce.Do(func() {
				wtDir := args[3]
				_ = os.MkdirAll(wtDir, 0o700)
				_ = os.WriteFile(filepath.Join(wtDir, "partial.tmp"), []byte("broken"), 0o600)
				injected = context.Canceled
			})
			if injected != nil {
				return "", injected
			}
		}
		return runGit(ctx, dir, args...)
	}

	wtDir, _, err := mgr.EnsureWorktree(ctx, "chat-retry", origin, "feat/retry")
	if err == nil {
		t.Fatal("expected first EnsureWorktree to fail")
	}
	if _, statErr := os.Stat(wtDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected failed worktree add to clean partial dir %s, got statErr=%v", wtDir, statErr)
	}

	// Retry on the same (chat, repo, branch) must now succeed cleanly.
	wtDir2, res, err := mgr.EnsureWorktree(ctx, "chat-retry", origin, "feat/retry")
	if err != nil || wtDir2 != wtDir || !res.Synced {
		t.Fatalf("retry EnsureWorktree failed: dir=%s res=%+v err=%v", wtDir2, res, err)
	}
}

func TestCleanManagedWorktreeAndPruneGroupWorktrees(t *testing.T) {
	ctx := context.Background()
	_, origin, dataDir := setupTestRepoWithRemote(t, "feat/a")
	if _, err := runGit(ctx, origin, "checkout", "-b", "feat/b"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "b.txt"), []byte("branch-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = runGit(ctx, origin, "add", ".")
	_, _ = runGit(ctx, origin, "commit", "-m", "branch b")
	_, _ = runGit(ctx, origin, "push", "-u", "origin", "feat/b")

	mgr := NewManager(dataDir, "负责人")
	dirA, resA, err := mgr.EnsureWorktree(ctx, "chat-clean", origin, "feat/a")
	if err != nil {
		t.Fatal(err)
	}
	dirB, _, err := mgr.EnsureWorktree(ctx, "chat-clean", origin, "feat/b")
	if err != nil {
		t.Fatal(err)
	}

	// Dirty dirA with both untracked file and modified tracked file.
	if err := os.WriteFile(filepath.Join(dirA, "scratch.tmp"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirA, "a.txt"), []byte("modified\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// InspectWorktree rejects dirty; InspectWorktreeAllowDirty still verifies structure.
	if _, err := mgr.InspectWorktree(ctx, origin, dirA, "feat/a"); err == nil {
		t.Fatal("InspectWorktree should still reject dirty worktree")
	}
	if insp, err := mgr.InspectWorktreeAllowDirty(ctx, origin, dirA, "feat/a"); err != nil || insp.Commit != resA.Commit {
		t.Fatalf("InspectWorktreeAllowDirty failed: %+v %v", insp, err)
	}
	// CleanManagedWorktree refuses source repo.
	if err := mgr.CleanManagedWorktree(ctx, "chat-clean", origin, origin, "feat/a"); err == nil {
		t.Fatal("CleanManagedWorktree must refuse source repo")
	}
	// CleanManagedWorktree cleans managed detached worktree cleanly.
	if err := mgr.CleanManagedWorktree(ctx, "chat-clean", origin, dirA, "feat/a"); err != nil {
		t.Fatalf("CleanManagedWorktree failed: %v", err)
	}
	if _, err := mgr.InspectWorktree(ctx, origin, dirA, "feat/a"); err != nil {
		t.Fatalf("InspectWorktree failed after CleanManagedWorktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirA, "scratch.tmp")); !os.IsNotExist(err) {
		t.Fatal("untracked file not cleaned")
	}

	// PruneGroupWorktrees removes dirA while keeping dirB and prunes repo metadata.
	if n := mgr.PruneGroupWorktrees(ctx, "chat-clean", []string{dirB}); n != 1 {
		t.Fatalf("expected 1 pruned worktree, got %d", n)
	}
	if _, err := os.Stat(dirA); !os.IsNotExist(err) {
		t.Fatal("superseded worktree dirA was not removed")
	}
	if _, err := os.Stat(dirB); err != nil {
		t.Fatalf("kept worktree dirB was removed: %v", err)
	}
	wtList, err := runGit(ctx, origin, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(wtList, filepath.Base(dirA)) {
		t.Fatalf("stale worktree metadata not pruned from repo:\n%s", wtList)
	}
}

func TestSanitizeBaseLeadingDotAndLengthCap(t *testing.T) {
	if got := sanitizeBase(".env", "fb.bin"); got != "env" {
		t.Fatalf("expected leading dot stripped, got %q", got)
	}
	if got := sanitizeBase("..hidden.txt", "fb.bin"); got != "hidden.txt" {
		t.Fatalf("expected leading dots stripped, got %q", got)
	}
	longName := strings.Repeat("需求文档长标题", 30) + ".pdf"
	got := sanitizeBase(longName, "fb.bin")
	if len(got) > maxSanitizeBaseBytes {
		t.Fatalf("sanitized name exceeded %d bytes: %d (%q)", maxSanitizeBaseBytes, len(got), got)
	}
	if !strings.HasSuffix(got, ".pdf") {
		t.Fatalf("expected .pdf extension preserved, got %q", got)
	}

	m := NewManager(t.TempDir(), "x")
	saved, err := m.SaveDocs("chat-dot", "", nil, []wecom.MediaAttachment{
		{Kind: "file", FileName: ".env.sample", Data: []byte("k=v")},
	})
	if err != nil || len(saved) != 1 || strings.HasPrefix(saved[0], ".") {
		t.Fatalf("SaveDocs dotfile failed: %v %v", saved, err)
	}
	docs, err := m.ListDocs("chat-dot")
	if err != nil || len(docs) != 1 || docs[0].Name != saved[0] {
		t.Fatalf("ListDocs did not find saved dotfile: %+v %v", docs, err)
	}
}
