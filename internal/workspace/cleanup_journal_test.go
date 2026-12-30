package workspace

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCleanupPrivateHomesProtectsSkillJournalsWith180DayRetention(t *testing.T) {
	tmp := t.TempDir()
	m := NewManager(tmp, "x")
	now := time.Now()

	seedTree := func(relDir, relFile string, dirAge, fileAge time.Duration) string {
		t.Helper()
		dir := filepath.Join(tmp, filepath.FromSlash(relDir))
		file := filepath.Join(dir, filepath.FromSlash(relFile))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
		dirTime := now.Add(-dirAge)
		fileTime := now.Add(-fileAge)
		_ = os.Chtimes(file, fileTime, fileTime)
		for cur := filepath.Dir(file); cur != filepath.Dir(dir); cur = filepath.Dir(cur) {
			_ = os.Chtimes(cur, dirTime, dirTime)
		}
		return dir
	}

	// 1. Ordinary CLI home inactive for 30d (>14d) -> must be removed.
	expiredCLI := seedTree(
		"private/claude/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"mcp.json",
		30*24*time.Hour, 30*24*time.Hour,
	)

	// 2. Decoupled skill-journal inactive for 30d (>14d, <180d) -> must be preserved.
	journal30d := seedTree(
		"private/skill-journals/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"state/journal.md",
		30*24*time.Hour, 30*24*time.Hour,
	)

	// 3. Decoupled skill-journal inactive for 175d (>14d, <180d) -> must be preserved.
	journal175d := seedTree(
		"private/skill-journals/cccccccccccccccccccccccccccccccc",
		"state/journal.md",
		175*24*time.Hour, 175*24*time.Hour,
	)

	// 4. Skill-journal untouched for 185d (>180d) -> must be removed.
	journal185d := seedTree(
		"private/skill-journals/dddddddddddddddddddddddddddddddd",
		"state/journal.md",
		185*24*time.Hour, 185*24*time.Hour,
	)

	// 5. Legacy nested skill-journal whose directories are 200d old, but whose
	//    journal.md was refreshed via os.Chtimes on read 2d ago -> must be preserved.
	journalTouched := seedTree(
		"private/skill-journals/eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		"ffffffffffffffffffffffffffffffff/state/journal.md",
		200*24*time.Hour, 2*24*time.Hour,
	)

	removed, err := m.CleanupPrivateHomes(14 * 24 * time.Hour)
	if err != nil {
		t.Fatalf("CleanupPrivateHomes(14d) error: %v", err)
	}
	if removed != 2 {
		t.Fatalf("expected 2 directories removed (expired CLI + 185d journal), got %d", removed)
	}

	for _, gone := range []string{expiredCLI, journal185d} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected expired tree %s to be removed, stat err=%v", gone, err)
		}
	}
	for _, kept := range []string{journal30d, journal175d, journalTouched} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected active/retained skill-journal %s to survive 14d cleanup: %v", kept, err)
		}
	}
}
