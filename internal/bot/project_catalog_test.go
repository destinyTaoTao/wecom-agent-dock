package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func catalogContains(s projectSnapshot, path string) bool {
	return slices.ContainsFunc(s.Projects, func(p ProjectInfo) bool { return p.Path == path })
}

func TestPartialCatalogLegacyEnvironment(t *testing.T) {
	b, _, tr := fixture(t)
	b.cfg.ProjectRoot = t.TempDir()
	if _, err := b.catalog(b.cfg, true); err != nil {
		t.Fatal(err)
	}
	b.projectIndex.snapshot.Partial = true
	dispatch(b, tr, "env", "owner", "/init SIT6 活动联调群")
	g, _ := b.store.GetGroup("g")
	if g == nil || g.DefaultEnv != "sit6" || !g.Enabled || g.RepoOriginPath != "" {
		t.Fatalf("lost environment shortcut after partial scan: %q", tr.latest())
	}
	dispatch(b, tr, "off", "owner", "/off")
	for i, text := range []string{"/init 未知项目群", "/init unknown SIT3", "/init SIT3 main", "/init SIT3 feature/联调群"} {
		dispatch(b, tr, fmt.Sprint(i), "owner", text)
		if now, _ := b.store.GetGroup("g"); now == nil || now.Enabled || now.DefaultEnv != "sit6" {
			t.Fatalf("ambiguous %q changed group: %s", text, tr.latest())
		}
	}
	for _, team := range []string{"first", "second"} {
		repo := filepath.Join(b.cfg.ProjectRoot, team, "SIT3")
		if err := os.MkdirAll(filepath.Join(repo, ".git"), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := b.catalog(b.cfg, true); err != nil {
			t.Fatal(err)
		}
		b.projectIndex.snapshot.Partial = true
		dispatch(b, tr, team, "owner", "/init SIT3")
		if now, _ := b.store.GetGroup("g"); now == nil || now.Enabled || now.DefaultEnv != "sit6" {
			t.Fatalf("ignored repository candidate: %s", tr.latest())
		}
	}
	b.cfg.Repos["SIT3"] = t.TempDir()
	dispatch(b, tr, "configured", "owner", "/init SIT3")
	if now, _ := b.store.GetGroup("g"); now == nil || now.RepoAlias != "SIT3" || now.DefaultEnv != "" {
		t.Fatalf("explicit repository did not take priority: %s", tr.latest())
	}
}

func TestScanProjectsSharesSanitizedIndexWithChat(t *testing.T) {
	b, _, tr := fixture(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b.cfg.ProjectRoot = root
	repo := filepath.Join(root, "parent-only", "service  API")
	git := filepath.Join(repo, ".git")
	if err := os.MkdirAll(git, 0700); err != nil {
		t.Fatal(err)
	}
	const config = `[remote "origin"]
url = https://demo-user:demo-pass@git.example.test/team/service.git?token=demo-key#demo-fragment
[http]
extraHeader = demo-header
`
	if err := os.WriteFile(filepath.Join(git, "config"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	projects, partial, err := ScanProjects(t.Context(), b.cfg, b.store)
	want := ProjectInfo{Alias: "service-API", Path: repo, Remote: "https://git.example.test/team/service.git"}
	if err != nil || partial || len(projects) != 1 || projects[0] != want {
		t.Fatalf("setup scan: %v, partial=%t, err=%v", projects, partial, err)
	}
	raw, err := b.store.GetKV(catalogKey)
	var saved projectSnapshot
	if err != nil || strings.Contains(raw, "demo-") || json.Unmarshal([]byte(raw), &saved) != nil || !slices.Equal(saved.Projects, projects) {
		t.Fatal("expected only sanitized metadata in the local index")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := ScanProjects(ctx, b.cfg, b.store); !errors.Is(err, context.Canceled) {
		t.Fatal("scan ignored cancellation")
	}
	if after, err := b.store.GetKV(catalogKey); err != nil || after != raw {
		t.Fatal("canceled scan replaced valid index")
	}
	if err := os.MkdirAll(filepath.Join(root, "late-repo", ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	dispatch(b, tr, "init", "owner", "/init")
	dispatch(b, tr, "search", "owner", "/project search")
	if !strings.Contains(tr.latest(), want.Alias) {
		t.Fatalf("automatic alias not listed: %q", tr.latest())
	}
	for _, forbidden := range []string{"late-repo", "parent-only", "git.example.test", root, "demo-"} {
		if strings.Contains(tr.latest(), forbidden) {
			t.Fatal("runtime bypassed setup index or leaked private metadata")
		}
	}
	dispatch(b, tr, "bind", "owner", "/init service-api")
	if g, _ := b.store.GetGroup("g"); g == nil || g.RepoOriginPath != repo {
		t.Fatalf("automatic alias did not bind: %q", tr.latest())
	}
	dispatch(b, tr, "scan", "owner", "/project scan")
	if !strings.Contains(tr.latest(), "late-repo") || strings.Contains(tr.latest(), "parent-only") || strings.Contains(tr.latest(), "git.example.test") {
		t.Fatal("scan did not refresh aliases privately")
	}
}

func TestCatalogDirectPathCannotBypassAmbiguityOrRemoval(t *testing.T) {
	b, _, _ := fixture(t)
	root := t.TempDir()
	b.cfg.ProjectRoot = root
	direct := filepath.Join(root, "orders")
	other := filepath.Join(root, "team", "ORDERS")
	plain := filepath.Join(root, "docs")
	for _, dir := range []string{filepath.Join(direct, ".git"), filepath.Join(other, ".git"), plain} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.resolveProject(b.cfg, "orders"); err == nil || !strings.Contains(err.Error(), "同名") {
		t.Error("root candidate masked a duplicate Git alias")
	}
	b.cfg.Repos["ORDERS"] = other
	if got, err := b.resolveProject(b.cfg, "orders"); err != nil || got != other {
		t.Error("explicit repos entry should take priority")
	}
	delete(b.cfg.Repos, "ORDERS")
	if got, err := b.resolveProject(b.cfg, "docs"); err != nil || got != plain {
		t.Error("lost direct non-Git directory binding")
	}
	if err := os.Remove(filepath.Join(other, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.catalog(b.cfg, true); err != nil {
		t.Fatal(err)
	}
	b.projectIndex.snapshot.Partial = true
	if _, err := b.resolveProject(b.cfg, "orders"); err == nil {
		t.Error("incomplete scan treated alias as unique")
	}
	b.projectIndex.snapshot.Partial = false
	if err := os.Remove(filepath.Join(direct, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.resolveProject(b.cfg, "orders"); err == nil {
		t.Error("removed Git marker fell back to non-Git binding")
	}
	if got := b.projectSearch(b.cfg, "orders", false); strings.Contains(got, "orders") || !strings.Contains(got, "/project scan") {
		t.Error("search advertised a stale project alias")
	}
}

func TestScanProjectsKeepsCompleteIndexAfterPartialRefresh(t *testing.T) {
	b, _, _ := fixture(t)
	root := t.TempDir()
	b.cfg.ProjectRoot = root
	add := func(name string) {
		if err := os.MkdirAll(filepath.Join(root, name, ".git"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	add("original")
	before, err := b.catalog(b.cfg, true)
	if err != nil || before.Partial || len(before.Projects) != 1 {
		t.Fatal("missing initial complete index")
	}
	raw, err := b.store.GetKV(catalogKey)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 512; i++ {
		add(fmt.Sprintf("service-%03d", i))
	}
	next, err := b.catalog(b.cfg, true)
	if err != nil || !next.Partial || len(next.Projects) == 0 {
		t.Fatal("incomplete scan lost all candidates")
	}
	if after, err := b.store.GetKV(catalogKey); err != nil || after != raw || !slices.Equal(before.Projects, b.projectIndex.snapshot.Projects) {
		t.Fatal("partial scan replaced the last complete index")
	}
	if _, err := b.resolveProject(b.cfg, "original"); err == nil {
		t.Fatal("incomplete refresh failed to suspend automatic alias selection")
	}
}

func TestCatalogDetectsConflictWithLegacyAlias(t *testing.T) {
	for _, tc := range []struct{ name, old, pattern string }{
		{"plain directory", "orders", ""},
		{"repository pattern", "orders-service", "{name}-service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _, _ := fixture(t)
			root := t.TempDir()
			b.cfg.ProjectRoot = root
			old, auto := filepath.Join(root, tc.old), filepath.Join(root, "team", "orders")
			if err := os.Mkdir(old, 0700); err != nil {
				t.Fatal(err)
			}
			if tc.pattern != "" {
				b.cfg.RepoPatterns = []string{tc.pattern}
				if err := os.Mkdir(filepath.Join(old, ".git"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Join(auto, ".git"), 0700); err != nil {
				t.Fatal(err)
			}
			if got, ok := b.cfg.ResolveRepoAlias("orders"); !ok || got != old {
				t.Fatal("fixture lost prior alias")
			}
			if _, err := b.resolveProject(b.cfg, "orders"); err == nil || !strings.Contains(err.Error(), "同名") {
				t.Error("automatic discovery silently changed a legacy alias")
			}
			b.cfg.Repos["orders"] = old
			if got, err := b.resolveProject(b.cfg, "ORDERS"); err != nil || got != old {
				t.Error("explicit alias failed to disambiguate")
			}
			b.cfg.Repos["ORDERS"] = auto
			if _, err := b.resolveProject(b.cfg, "orders"); err == nil || !strings.Contains(err.Error(), "repos") {
				t.Error("duplicate case-insensitive aliases silently depended on map order")
			}
		})
	}
}

func TestCatalogRejectsExplicitPrivateAliasesAndGrants(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	b, _, _ := fixture(t)
	root := filepath.Join(home, ".wecom-agent-dock-3", "worktrees")
	repo := filepath.Join(root, "orders")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	b.cfg.ProjectRoot = root
	b.cfg.Repos["orders"] = repo
	if safeProjectDir(b.cfg, repo) {
		t.Error("private project passed direct path checks")
	}
	if _, err := b.resolveProject(b.cfg, "orders"); err == nil {
		t.Error("explicit alias opened a private project")
	}
	snap := projectSnapshot{Roots: []string{root}, Projects: []ProjectInfo{{Alias: "orders", Path: repo}}}
	if len(snap.readPaths(b.cfg)) != 0 {
		t.Error("unbound group retained a private project")
	}
}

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
	if err != nil || json.Unmarshal([]byte(raw), &snapshot) != nil || len(snapshot.Projects) != 4 {
		t.Fatal("discovery was not persisted")
	}
	b.projectIndex = projectCatalog{}
	late := mk("new", "added")
	restored, err := b.catalog(b.cfg, false)
	if err != nil || catalogContains(restored, late) {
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
	snapshot.Projects = []ProjectInfo{{Alias: projectAlias(outside), Path: outside}}
	tampered, _ := json.Marshal(snapshot)
	if err := b.store.SetKV(catalogKey, string(tampered)); err != nil {
		t.Fatal(err)
	}
	b.projectIndex = projectCatalog{}
	refreshed, _ := b.catalog(b.cfg, false)
	if catalogContains(refreshed, outside) || !catalogContains(refreshed, renamed) {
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
	b.projectIndex.snapshot.Projects = []ProjectInfo{{Alias: projectAlias(repo), Path: repo}}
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
