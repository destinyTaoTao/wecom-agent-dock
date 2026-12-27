package bot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCatalogPersistenceAmbiguityAndBinding(t *testing.T) {
	b, a, tr := fixture(t)
	root := t.TempDir()
	b.cfg.ProjectRoot = root
	mk := func(parts ...string) string {
		p := filepath.Join(root, filepath.Join(parts...))
		if err := os.MkdirAll(filepath.Join(p, ".git"), 0700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	orders := mk("backend", "orders")
	other := mk("backend", "用户服务")
	mk("backend", "common")
	mk("frontend", "common")
	dispatch(b, tr, "init", "owner", "/init")
	dispatch(b, tr, "question", "member", "查一下用户服务的代码")
	if len(a.calls) != 1 || !strings.Contains(a.calls[0].UserPrompt, other) || !strings.Contains(a.calls[0].UserPrompt, orders) {
		t.Fatal("unbound adapter lacks project hints")
	}
	r := a.calls[0]
	if r.WorkDir != r.GroupDir || !slices.Contains(r.ExtraDirs, other) || !slices.Contains(r.ExtraDirs, orders) || slices.Contains(r.ExtraDirs, root) {
		t.Error("grant project roots for source and history, never the parent scan directory")
	}
	raw, err := b.store.GetKV(catalogKey)
	var snapshot projectSnapshot
	if err != nil || json.Unmarshal([]byte(raw), &snapshot) != nil || len(snapshot.Paths) != 4 {
		t.Fatal("discovery was not persisted")
	}
	b.projectIndex = projectCatalog{}
	late := mk("new", "added")
	restored, err := b.catalog(b.cfg, false)
	if err != nil || slices.Contains(restored.Paths, late) {
		t.Fatal("did not reuse persisted index")
	}
	dispatch(b, tr, "scan-na", "member", "/project scan")
	if strings.Contains(tr.latest(), "common") || !strings.Contains(tr.latest(), "管理员") {
		t.Fatal("member can enumerate all projects")
	}
	dispatch(b, tr, "scan", "owner", "/project scan added")
	if !strings.Contains(tr.latest(), "added") {
		t.Fatalf("new project missing: %q", tr.latest())
	}
	dispatch(b, tr, "dup", "owner", "/init common")
	if !strings.Contains(tr.latest(), "同名") {
		t.Fatalf("ambiguous project silently chosen: %q", tr.latest())
	}
	dispatch(b, tr, "bind", "owner", "/init orders -- SIT3")
	g, _ := b.store.GetGroup("g")
	if g == nil || g.RepoOriginPath != orders || g.DefaultEnv != "sit3" {
		t.Fatalf("name lookup failed: %q", tr.latest())
	}
	dispatch(b, tr, "next", "member", "查一下订单服务")
	if len(a.calls) != 2 || a.calls[1].WorkDir != orders || len(a.calls[1].PromptInput.ProjectNames) > 0 || slices.Contains(a.calls[1].ExtraDirs, other) {
		t.Fatal("binding widened access")
	}
	b.cfg.Repos["common"] = other
	if resolved, err := b.resolveProject(b.cfg, "common"); err != nil || resolved != other {
		t.Fatal("administrator alias must win")
	}
	renamed := filepath.Join(root, "backend", "archived")
	if err := os.Rename(orders, renamed); err != nil {
		t.Fatal(err)
	}
	if _, e := b.resolveProject(b.cfg, "orders"); e == nil {
		t.Fatal("stale binding was accepted")
	}
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outside, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	snapshot.Paths = []string{outside}
	tampered, _ := json.Marshal(snapshot)
	if err := b.store.SetKV(catalogKey, string(tampered)); err != nil {
		t.Fatal(err)
	}
	b.projectIndex = projectCatalog{}
	refreshed, _ := b.catalog(b.cfg, false)
	if slices.Contains(refreshed.Paths, outside) || !slices.Contains(refreshed.Paths, renamed) {
		t.Fatal("stale catalog was trusted without checking its roots")
	}
}

func TestUnconfiguredRootUsesOnlyDetectedProjectsAndSupportsDocumentOnly(t *testing.T) {
	b, a, tr := fixture(t)
	b.cfg.ProjectRoot = ""
	root := t.TempDir()
	repo := filepath.Join(root, "source", "demo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	// Keep host projects outside this synthetic fixture.
	b.projectIndex = projectCatalog{cfg: b.cfg, snapshot: projectSnapshot{Roots: []string{root}, Scanned: time.Now().Unix()}}
	dispatch(b, tr, "init", "owner", "/init")
	dispatch(b, tr, "q1", "member", "概括当前群背景")
	if len(a.calls) != 1 || a.calls[0].WorkDir != b.ws.GroupDir("g") || len(a.calls[0].ExtraDirs) != 0 {
		t.Fatal("missing project root blocked Q&A or exposed host working directory")
	}
	b.projectIndex.snapshot.Paths = []string{repo}
	dispatch(b, tr, "q2", "member", "请查 demo 项目")
	if len(a.calls) != 2 || !slices.Equal(a.calls[1].ExtraDirs, []string{repo}) || a.calls[1].ThreadID != "" {
		t.Fatal("automatic search root became a grant or boundary was not rotated")
	}
	local := filepath.Join(root, "project with spaces")
	if err := os.Mkdir(local, 0700); err != nil {
		t.Fatal(err)
	}
	dispatch(b, tr, "dir", "owner", "/dir \""+local+"\"")
	g, _ := b.store.GetGroup("g")
	if g.RepoOriginPath != local {
		t.Fatal("absolute path with spaces not supported")
	}
	dispatch(b, tr, "private", "owner", "/dir "+b.ws.GroupDir("g"))
	g, _ = b.store.GetGroup("g")
	if g.RepoOriginPath != local {
		t.Fatal("accepted private group directory")
	}
}

func TestDiscoveredAccessExpiresBeforeIndexRefresh(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		name := "cached"
		if refresh {
			name = "refreshed"
		}
		t.Run(name, func(t *testing.T) {
			b, a, tr := fixture(t)
			root := t.TempDir()
			b.cfg.ProjectRoot = root
			repo := filepath.Join(root, "orders")
			marker := filepath.Join(repo, ".git")
			if err := os.MkdirAll(marker, 0700); err != nil {
				t.Fatal(err)
			}
			dispatch(b, tr, "init", "owner", "/init")
			dispatch(b, tr, "question", "member", "查询订单")
			if len(a.calls) != 1 || !slices.Contains(a.calls[0].ExtraDirs, repo) {
				t.Fatal("setup did not grant project")
			}
			dispatch(b, tr, "allow", "member", "/last")
			if !strings.Contains(tr.latest(), "OrderService") {
				t.Fatal("unchanged scope should allow /last")
			}
			// The folder is still on disk but is no longer a Git project.
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
			if refresh {
				dispatch(b, tr, "rescan", "owner", "/project scan")
			}
			dispatch(b, tr, "deny", "member", "/last")
			if strings.Contains(tr.latest(), "OrderService") || len(a.calls) != 1 {
				t.Error("recovered an answer from a stale project grant")
			}
			dispatch(b, tr, "next", "member", "查询群资料")
			if len(a.calls) != 2 || slices.Contains(a.calls[1].ExtraDirs, repo) || slices.Contains(a.calls[1].PromptInput.ProjectNames, repo) || a.calls[1].ThreadID != "" {
				t.Error("a stale discovery entry preserved file access or the old thread")
			}
		})
	}
}
