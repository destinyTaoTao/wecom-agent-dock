package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagedGitDoesNotRunCheckoutHooksOrReplaceFetchHead(t *testing.T) {
	_, origin, data := setupTestRepoWithRemote(t, "feat/review")
	hooks := t.TempDir()
	if _, err := runGit(t.Context(), origin, "config", "core.hooksPath", hooks); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte("#!/bin/sh\nprintf 'called' > post-checkout.invoked\n"), 0700); err != nil {
		t.Fatal(err)
	}
	fetchHead := filepath.Join(origin, ".git", "FETCH_HEAD")
	if err := os.WriteFile(fetchHead, []byte("developer fetch\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(data, "owner")
	dir, result, err := mgr.EnsureWorktree(t.Context(), "sample", origin, "feat/review")
	if err != nil || !result.Synced {
		t.Fatalf("sync: %+v %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "post-checkout.invoked")); !os.IsNotExist(err) {
		t.Error("executed a local checkout hook during background synchronization")
	}
	if got, err := os.ReadFile(fetchHead); err != nil || string(got) != "developer fetch\n" {
		t.Error("overwrote developer FETCH_HEAD")
	}
	if got, err := runGit(t.Context(), origin, "branch", "--show-current"); err != nil || strings.TrimSpace(got) != "feat/review" {
		t.Error("developer branch changed")
	}
}

func TestManagedGitHonorsOnlySelectedRepository(t *testing.T) {
	_, origin, _ := setupTestRepoWithRemote(t, "feat/selected")
	unrelated := t.TempDir()
	if _, err := runGit(t.Context(), unrelated, "init", "-b", "unrelated"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", filepath.Join(unrelated, ".git"))
	t.Setenv("GIT_WORK_TREE", unrelated)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(unrelated, ".git", "index"))
	got, err := runGit(t.Context(), origin, "branch", "--show-current")
	if err != nil || strings.TrimSpace(got) != "feat/selected" {
		t.Fatalf("inherited another repository's context (%q, %v)", got, err)
	}
}
