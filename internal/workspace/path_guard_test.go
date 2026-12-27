package workspace

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func TestLinkedRoomPathsAreNotStorageOrCleanupTargets(t *testing.T) {
	for _, kind := range []string{"groups", "tmp", "private", "docs", "context", "faq", "message"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			m := NewManager(filepath.Join(base, "data"), "owner")
			victim := filepath.Join(base, "outside")
			if err := os.MkdirAll(victim, 0700); err != nil {
				t.Fatal(err)
			}
			target := map[string]string{"groups": filepath.Join(m.dataDir, "groups"), "tmp": m.TmpDir("group"), "docs": m.DocsDir("group"), "private": filepath.Join(m.dataDir, "private"), "message": filepath.Join(m.TmpDir("group"), SafeChatDirName("m")), "context": m.ContextFile("group"), "faq": m.FAQFile("group")}[kind]
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				t.Fatal(err)
			}
			linked := victim
			canary := filepath.Join(victim, "old.md")
			switch kind {
			case "private":
				canary = filepath.Join(victim, "claude", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "notes")
			case "context", "faq":
				linked = canary
			}
			if err := os.MkdirAll(filepath.Dir(canary), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(canary, []byte("outside-data"), 0600); err != nil {
				t.Fatal(err)
			}
			past := time.Now().Add(-48 * time.Hour)
			for _, file := range []string{canary, filepath.Dir(canary)} {
				if err := os.Chtimes(file, past, past); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(linked, target); err != nil {
				t.Fatal(err)
			}
			docs := []wecom.MediaAttachment{{Kind: "file", FileName: "new.md", Data: []byte("new")}}
			switch kind {
			case "groups", "docs":
				if _, err := m.SaveDocs("group", "", nil, docs); err == nil {
					t.Error("followed linked archive")
				}
				if kind == "docs" {
					if files, _ := m.ListDocs("group"); len(files) > 0 {
						t.Error("listed outside docs")
					}
					if err := m.DeleteDoc("group", "old.md"); err == nil {
						t.Error("deleted outside doc")
					}
				}
			case "tmp", "message":
				if _, err := m.StageAttachments("group", "m", nil, docs); err == nil {
					t.Error("staged in linked directory")
				}
				_, _ = m.CleanupOldTmp(time.Hour)
			case "private":
				_, _ = m.CleanupPrivateHomes(time.Hour)
			case "context", "faq":
				b := m.ReadContextBundle("group")
				for _, s := range []string{m.ReadContext("group"), m.ReadFAQ("group"), b.ContextMD, b.FAQMD} {
					if s == "outside-data" {
						t.Error("linked note included in model context")
						break
					}
				}
			}
			if b, err := os.ReadFile(canary); err != nil || string(b) != "outside-data" {
				t.Error("outside file was altered")
			}
		})
	}
}

func TestOnlyExpiredMessageDirectoriesAreRemoved(t *testing.T) {
	m := NewManager(t.TempDir(), "operator")
	docs := []wecom.MediaAttachment{{Kind: "file", FileName: "marker.md", Data: []byte("marker")}}
	old, err := m.StageAttachments("g", "old", nil, docs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.StageAttachments("g", "old", nil, docs); err == nil {
		t.Fatal("staged into existing message directory")
	}
	fresh, err := m.StageAttachments("g", "fresh", nil, docs)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(m.TmpDir("g"), "manual")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(m.TmpDir("g"), SafeChatDirName("file"))
	if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-3 * time.Hour)
	for _, path := range []string{old.Dir, other, file} {
		if err := os.Chtimes(path, past, past); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := m.CleanupOldTmp(0); n != 0 || err != nil {
		t.Fatalf("disabled cleanup %d %v", n, err)
	}
	if n, err := m.CleanupOldTmp(time.Hour); n != 1 || err != nil {
		t.Fatalf("cleanup %d %v", n, err)
	}
	if _, err := os.Stat(old.Dir); !os.IsNotExist(err) {
		t.Fatal("expired message remained")
	}
	for _, path := range []string{fresh.FilePaths[0], other, file} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}
