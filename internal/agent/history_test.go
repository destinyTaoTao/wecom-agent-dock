package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestScopedGitHistory(t *testing.T) {
	if err := exec.Command("git", "--no-lazy-fetch", "--version").Run(); err != nil {
		t.Skip("git with --no-lazy-fetch required")
	}
	base := t.TempDir()
	repo := filepath.Join(base, "project with space")
	g := filepath.Join(base, "data", "groups", "one")
	checkout := filepath.Join(g, "worktrees", "detached")
	source := putFixture(t, filepath.Join(repo, "--sample file.go"), "sample")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=fixture", "-c", "user.email=test@example.invalid"}, args...)...)
		cmd.Dir = repo
		cmd.Env = processEnv(true, nil, map[string]string{"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull})
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %s %v", args[0], out, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("add", "--", filepath.Base(source))
	git("commit", "-qm", "fix test order flow")
	git("worktree", "add", "--detach", checkout, "HEAD")
	git("commit", "--allow-empty", "-qm", "audit token=fixture-not-public")
	before := git("rev-parse", "HEAD")
	putFixture(t, filepath.Join(repo, "config.yaml"), "hidden")
	docs := filepath.Join(g, "docs")
	putFixture(t, filepath.Join(docs, ".git"), "gitdir: "+filepath.Join(repo, ".git"))
	disguised := filepath.Join(base, "bad")
	putFixture(t, filepath.Join(disguised, ".git"), "gitdir: "+filepath.Join(repo, ".git"))
	r := TurnRequest{WorkDir: repo, GroupDir: g, ExtraDirs: []string{checkout, disguised}}
	scope := r.readScope("")
	history, ok := scope.tools()["git_history"]
	if !ok {
		t.Fatal("missing git_history")
	}
	t.Setenv("GIT_DIR", filepath.Join(repo, ".git"))
	for _, tc := range []struct {
		args   map[string]string
		latest bool
	}{
		{nil, true}, {map[string]string{"file": filepath.Base(source)}, false}, {map[string]string{"path": checkout}, false},
	} {
		got, err := history.run(t.Context(), tc.args)
		if err != nil || !strings.Contains(got, "fix test order") || strings.Contains(got, "fixture-not-public") || strings.Contains(got, "audit") != tc.latest {
			t.Errorf("history %+v: %q %v", tc, got, err)
		}
	}
	for _, arg := range []map[string]string{
		{"path": base}, {"path": docs}, {"path": disguised}, {"path": g}, {"path": source},
		{"file": "../sibling"}, {"file": source}, {"file": ".git/HEAD"}, {"file": "config.yaml"}, {"file": "*"}, {"file": "."},
	} {
		if _, err := history.run(t.Context(), arg); err == nil {
			t.Errorf("unauthorized history: %+v", arg)
		}
	}
	if git("rev-parse", "HEAD") != before || git("diff", "--stat") != "" {
		t.Fatal("repository changed")
	}
}

func TestSearchDoesNotConfirmHiddenValues(t *testing.T) {
	repo := t.TempDir()
	putFixture(t, filepath.Join(repo, "sample.txt"), "password=fixture-private-only\n")
	s := TurnRequest{WorkDir: repo}.readScope("")
	got, err := s.scan(t.Context(), map[string]string{"pattern": "fixture-private-only"})
	if err != nil || strings.Contains(got, "sample.txt") {
		t.Fatalf("search matched redacted content: %q %v", got, err)
	}
}
