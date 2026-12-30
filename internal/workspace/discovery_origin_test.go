package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectOriginOnlyIndexesSafeLiteralURLs(t *testing.T) {
	repo := t.TempDir()
	git := filepath.Join(repo, ".git")
	if err := os.Mkdir(git, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ raw, want string }{
		{"https://operator:pass%40word@git.example.test/team/app.git?access_token=marker#private", "https://git.example.test/team/app.git"},
		{"https://opaque-value@git.example.test/other/repo", "https://git.example.test/other/repo"},
		{"git@git.example.test:team/repo.git", "ssh://git.example.test/team/repo.git"},
		{"ssh://git@git.example.test:2222/a/b/repo.git", "ssh://git.example.test:2222/a/b/repo.git"},
		{`"https://git.example.test/team/repo.git"`, "https://git.example.test/team/repo.git"},
		{"https://git.example.test/ghp_privatevalue/team.git", ""},
		{"https://git.example.test/sk-testvalue/team.git", ""},
		{"https://git.example.test/token/opaque-value/repo.git", ""},
		{"https://git.example.test/org%2Fsecret/path", ""},
		{"https://git.example.test/team/../other", ""},
		{"https://git.example.test/team/user:password@host/repo.git", ""},
		{"https://git.example.test/0123456789abcdef0123456789abcdef/repo.git", ""},
		{"file:///etc/project.git", ""},
		{`C:\projects\repo`, ""},
		{"../../private/repo", ""},
		{"ext::do-not-execute", ""},
		{"unrecognized://user@server/path", ""},
		{"https://git.example.test/team/one.git\nurl=https://git.example.test/team/two.git", ""},
	} {
		data := "[remote \"mirror\"]\nurl = https://other.test/private.git\n[remote \"origin\"]\n\turl = " + tc.raw +
			"\r\n\tpushurl = https://private.example.test/not-indexed\n[core]\nsshCommand = do-not-run\n"
		if err := os.WriteFile(filepath.Join(git, "config"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if got := ProjectOrigin([]string{repo}, repo); got != tc.want {
			t.Errorf("origin(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestProjectOriginSkipsLinksIncludesAndOversize(t *testing.T) {
	repo := t.TempDir()
	git := filepath.Join(repo, ".git")
	other := t.TempDir()
	external := filepath.Join(other, "config")
	const data = "[remote \"origin\"]\nurl = https://other.test/hidden/repo.git\n"
	if err := os.WriteFile(external, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(git, []byte("gitdir: "+other), 0600); err != nil {
		t.Fatal(err)
	}
	if ProjectOrigin([]string{repo}, repo) != "" {
		t.Fatal("followed a .git pointer")
	}
	if err := os.Remove(git); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(git, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(git, "config")
	for _, raw := range []string{"[include]\npath=" + external, data + strings.Repeat("#", 1<<20)} {
		if err := os.WriteFile(cfg, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if ProjectOrigin([]string{repo}, repo) != "" {
			t.Fatal("followed an include or parsed an oversized file")
		}
	}
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, cfg); err != nil {
		t.Fatal(err)
	}
	if ProjectOrigin([]string{repo}, repo) != "" {
		t.Fatal("followed a config symlink")
	}
	root := t.TempDir()
	redirect := filepath.Join(root, "link")
	if err := os.Symlink(other, redirect); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(other, "outside", ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "outside", ".git", "config"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if ProjectOrigin([]string{root}, filepath.Join(redirect, "outside")) != "" {
		t.Fatal("followed a redirected parent directory")
	}
}
