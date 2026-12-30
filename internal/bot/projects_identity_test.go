package bot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
)

func TestProjectAdditionResolvesLegacySymlinksForComparisonOnly(t *testing.T) {
	repo := t.TempDir()
	link := filepath.Join(t.TempDir(), "linked-orders")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	old := store.Group{RepoAlias: "orders", RepoOriginPath: link, Branch: "main", WorktreePath: "old-checkout"}
	if err := checkProjectAddition(&old, "orders", repo, "release"); err != nil {
		t.Errorf("same alias and checkout should permit another branch: %v", err)
	}
	if err := checkProjectAddition(&old, "orders", t.TempDir(), "release"); err == nil {
		t.Error("a changed alias silently rebound to another checkout")
	}
	if old.RepoOriginPath != link || old.WorktreePath != "old-checkout" {
		t.Error("identity checks rewrote a stored worktree binding")
	}
	for _, tc := range []struct {
		group store.Group
		want  string
	}{
		{old, "重复"},
		{store.Group{Projects: []store.Project{{Alias: "orders", Repo: link, Branch: "main", Dir: "secondary"}}}, "重复"},
		{store.Group{RepoOriginPath: link}, "混用"},
		{store.Group{RelatedDirs: []string{link}}, "混用"},
	} {
		if err := checkProjectAddition(&tc.group, "another", repo, "main"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("legacy binding bypassed %s check: %v", tc.want, err)
		}
	}
}
