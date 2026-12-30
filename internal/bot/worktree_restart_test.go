package bot

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

func snapshotGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=LocalFixture", "-c", "user.email=fixture@example.invalid", "-c", "core.hooksPath=/dev/null"}, args...)...)
	c.Dir = dir
	raw, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failure in synthetic repo: %v, %s", args[0], err, raw)
	}
	return strings.TrimSpace(string(raw))
}

func TestBoundBranchSurvivesRestart(t *testing.T) {
	for _, s := range []string{"fast-ttl", "fast-disabled", "fast-dirty", "two-rooms", "rewrite", "rewrite-fetched", "rewrite-init", "rewrite-add", "rewrite-upgrade"} {
		t.Run(s, func(t *testing.T) {
			testcli.Isolate(t, t.TempDir())
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_ALLOW_PROTOCOL", "file")
			t.Setenv("GIT_TERMINAL_PROMPT", "0")
			root := t.TempDir()
			origin := filepath.Join(root, "origin")
			repo := filepath.Join(root, "demo")
			git := func(args ...string) string { return snapshotGit(t, origin, args...) }
			snapshotGit(t, root, "init", "-b", "main", origin)
			git("commit", "--allow-empty", "-m", "base")
			git("commit", "--allow-empty", "-m", "old")
			snapshotGit(t, root, "clone", "--no-local", origin, repo)
			b, _, tr := newScenarioHarness(t, nil, func(c *config.Config) {
				c.GroupMode = "native-full"
				c.Repos = map[string]string{"demo": repo}
				if s == "fast-disabled" {
					c.Sync.TTLMinutes = 0
				}
			})
			seq := 0
			send := func(room, cmd, marker string) {
				t.Helper()
				seq++
				sendMsg(b, tr, room, "group", "admin1", fmt.Sprintf("msg-%d", seq), cmd, "")
				if !strings.Contains(tr.latest(), marker) {
					t.Fatalf("%s wanted %q got %s", cmd, marker, tr.latest())
				}
			}
			send("B", "/init demo main", "初始化完成")
			g, err := b.store.GetGroup("B")
			if err != nil || g == nil || g.WorktreePath == "" || g.LastSyncAt == 0 {
				t.Fatal("no group snapshot")
			}
			if s == "two-rooms" || s == "rewrite-upgrade" {
				send("A", "/init demo main", "初始化完成")
			}

			old := git("rev-parse", "HEAD")
			// Keep the persisted group and local checkout but discard all process-local verification state.
			b.ws = workspace.NewManager(b.config().DataDir, "owner")
			if strings.HasPrefix(s, "rewrite") {
				git("branch", "-m", "old-main")
				git("checkout", "-b", "main", "HEAD~1")
				git("commit", "--allow-empty", "-m", "rebased")
			} else {
				git("commit", "--allow-empty", "-m", "new")
			}
			if s == "rewrite-upgrade" {
				// Simulate two groups last synced by a release without persisted records.
				records := filepath.Join(b.config().DataDir, "private", "worktrees")
				if err := os.Rename(records, records+"-saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(g.WorktreePath, "scratch"), []byte("hold"), 0600); err != nil {
					t.Fatal(err)
				}
				b.bootstrapWorktrees(t.Context())
				if snapshotGit(t, repo, "rev-parse", "origin/main") != old {
					t.Fatal("startup fetched a new branch")
				}
				if _, err := os.Stat(filepath.Join(g.WorktreePath, "scratch")); err != nil {
					t.Fatal("startup changed files")
				}
				b.ws = workspace.NewManager(b.config().DataDir, "owner")
			}
			switch s {
			case "two-rooms", "rewrite-upgrade":
				if err := b.store.UpdateGroupLastSync("A", time.Now().Add(-time.Hour).Unix()); err != nil {
					t.Fatal(err)
				}
				send("A", "advance from A", "ok:advance")
				if snapshotGit(t, repo, "rev-parse", "origin/main") != git("rev-parse", "HEAD") {
					t.Fatal("group A did not update the shared ref")
				}
			case "rewrite":
			default:
				snapshotGit(t, repo, "fetch", "origin")
			}
			if s == "fast-dirty" {
				if err := os.WriteFile(filepath.Join(g.WorktreePath, "scratch"), []byte("hold"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if s != "rewrite" {
				send("B", "question", "ok:question")
				if head := snapshotGit(t, g.WorktreePath, "rev-parse", "HEAD"); head != old {
					t.Fatalf("premature switch to %s", head)
				}
				if _, err := os.Stat(filepath.Join(g.WorktreePath, "scratch")); !os.IsNotExist(err) {
					t.Fatalf("cleanup failed: %v", err)
				}
			}
			switch s {
			case "fast-ttl":
				if err := b.store.UpdateGroupLastSync("B", time.Now().Add(-time.Hour).Unix()); err != nil {
					t.Fatal(err)
				}
			case "rewrite-init":
				send("B", "/init demo main", "初始化完成")
			case "rewrite-add":
				send("B", "/project add demo main", "重复")
				if snapshotGit(t, g.WorktreePath, "rev-parse", "HEAD") != old {
					t.Fatal("a duplicate add changed the live checkout")
				}
				send("B", "/sync", "同步完成")
			default:
				send("B", "/sync", "同步完成")
			}
			b.ws = workspace.NewManager(b.config().DataDir, "owner")
			send("B", "after", "ok:after")
			if snapshotGit(t, g.WorktreePath, "rev-parse", "HEAD") != git("rev-parse", "HEAD") {
				t.Fatal("checkout did not advance")
			}
		})
	}
}
