package bot

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestScopedSkillPolicyCoversReferencePathsAndFollowUps(t *testing.T) {
	home := t.TempDir()
	setTestHomeDir(t, home)
	b, adp, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.TrustedSkillExcludePrefixes = []string{"desktop-*"}
		c.PrivilegedSkills = []string{"secret-*"}
		c.DelegableSkills = []string{"extra-lookup", "desktop-chat"}
		c.ReadOnlySkills = map[string]string{"desktop-chat": "hidden 1", "secret-query": "hidden 2", "extra-lookup": "hidden 3", "public-query": "public"}
		for name := range c.ReadOnlySkills {
			createFakeLocalSkill(t, home, name)
			dir := filepath.Join(c.DataDir, "skills", name)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("curated "+name), 0600); err != nil {
				t.Fatal(err)
			}
		}
	})
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	sendMsg(b, tr, "room", "group", "admin1", "deny", "/grant desktop-chat 2h", "")
	if !strings.Contains(tr.latest(), "永久排除") {
		t.Errorf("exclusion pattern was not enforced for /grant")
	}
	for i, name := range []string{"desktop-chat", "secret-query", "extra-lookup", "继续看看"} {
		sendMsg(b, tr, "room", "group", "member", fmt.Sprint(i), name, "")
	}
	calls := adp.snapshotCalls()
	if len(calls) != 4 {
		t.Fatalf("got %d calls", len(calls))
	}
	for _, r := range calls {
		if r.PromptInput.CurrentSkill != "" || strings.Contains(r.PromptInput.SkillIndex, "hidden") || len(r.SkillDirs) != 1 || filepath.Base(r.SkillDirs[0]) != "public-query" {
			t.Errorf("forbidden reference included for %q", r.PromptInput.Question)
		}
	}
	sendMsg(b, tr, "room", "group", "admin1", "allow", "/grant extra-lookup 2h @member", "")
	sendMsg(b, tr, "room", "group", "member", "allowed", "extra-lookup", "")
	c := adp.snapshotCalls()[4]
	if !strings.Contains(c.PromptInput.CurrentSkill, "extra-lookup") || len(c.SkillDirs) != 2 {
		t.Errorf("authorized skill was not loaded")
	}
}
