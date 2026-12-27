package workspace

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDiscoveryIsBoundedAndStaysInsideSearchRoots(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "state")
	path := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	for _, name := range []string{"api", "services/仓库 A", "services/v1/team/payment", "state/copied", "vendor/code", "node_modules/pkg/tool", "nested/git/sub/repo/deeper", "api/inside", "private/closed", ".hidden/thing"} {
		if err := os.MkdirAll(filepath.Join(path(name), ".git"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(outside, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path("escaped")); err != nil {
		t.Fatal(err)
	}
	roots := []string{root}
	got, partial := DiscoverProjects(t.Context(), roots, data)
	want := []string{path("api"), path("services/仓库 A"), path("services/v1/team/payment")}
	slices.Sort(want)
	if !slices.Equal(got, want) || partial {
		t.Fatalf("scan: got %v, partial=%v", got, partial)
	}
	for _, repo := range want {
		if !IsDiscoveredProject(roots, data, repo) {
			t.Fatal("cache discarded safe repo")
		}
	}
	for _, bad := range []string{outside, path("escaped"), path("state/copied"), path(".hidden/thing"), path("vendor/code"), path("nested/git/sub/repo/deeper")} {
		if IsDiscoveredProject(roots, data, bad) {
			t.Errorf("invalid cached project accepted: %q", bad)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if paths, partial := DiscoverProjects(ctx, roots, data); !partial || len(paths) > 0 {
		t.Fatal("canceled scan should be incomplete")
	}
}

func TestDiscoveryNeverStartsAtProfileOrWholeVolume(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if len(ProjectSearchRoots(home)) != 0 || len(ProjectSearchRoots(filepath.VolumeName(home)+string(filepath.Separator))) != 0 {
		t.Fatal("overbroad search root")
	}
	project := filepath.Join(home, "projects")
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(project)
	if !slices.Contains(ProjectSearchRoots(""), real) {
		t.Fatal("conventional development directory missing")
	}
}
