package observability

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func checkLogContents(t *testing.T, path string, expected map[string]string) {
	t.Helper()
	for suffix, want := range expected {
		got, err := os.ReadFile(path + suffix)
		if err != nil || string(got) != want {
			t.Errorf("log %q = %q, %v, want %q", suffix, got, err, want)
		}
	}
}

func TestRotateFailureRestoresFullBackupSet(t *testing.T) {
	for _, tc := range []struct{ name, failSource string }{
		{"oldest", ".3"},
		{"first_shift", ".2"},
		{"middle_shift", ".1"},
		{"promote", ".rotating"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bot.log")
			expected := map[string]string{"": "active", ".1": "one", ".2": "two", ".3": "three"}
			for suffix, content := range expected {
				if err := os.WriteFile(path+suffix, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			w, err := NewRotatingFileWriter(path, 1, 3)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			now := time.Now()
			w.nowFunc = func() time.Time { return now }
			w.maxBytes = 6
			var blocked int
			w.renameFunc = func(src, dst string) error {
				if src == path+tc.failSource && blocked == 0 {
					blocked++
					return errors.New("simulated rename failure")
				}
				return os.Rename(src, dst)
			}
			for _, line := range []string{"-one", "-two"} {
				if n, err := w.Write([]byte(line)); n != len(line) || err != nil {
					t.Fatalf("fallback append n=%d err=%v", n, err)
				}
			}
			if blocked != 1 || !w.retryAfter.After(now) {
				t.Fatalf("rotation did not enter cooldown: blocked=%d retry=%v", blocked, w.retryAfter)
			}
			expected[""] = "active-one-two"
			checkLogContents(t, path, expected)
			now = now.Add(rotateRetryCooldown)
			if _, err := w.Write([]byte("fresh")); err != nil {
				t.Fatal(err)
			}
			checkLogContents(t, path, map[string]string{"": "fresh", ".1": "active-one-two", ".2": "one", ".3": "two"})
			if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 4 {
				t.Fatalf("unexpected staging residue: %v, %v", entries, err)
			}
		})
	}
}

func TestRotatePreservesInterruptedStaging(t *testing.T) {
	for _, active := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "bot.log")
		if err := os.WriteFile(path+".rotating", []byte("interrupted"), 0o600); err != nil {
			t.Fatal(err)
		}
		if active {
			if err := os.WriteFile(path, []byte("newer"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		w, err := NewRotatingFileWriter(path, 1, 2)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		w.maxBytes = 4
		if _, err := w.Write([]byte("line")); err != nil {
			t.Fatal(err)
		}
		if active {
			checkLogContents(t, path, map[string]string{"": "line", ".1": "newer", ".rotating": "interrupted"})
		} else {
			checkLogContents(t, path, map[string]string{"": "line", ".1": "interrupted"})
		}
	}
}

func TestRotateBlockedRollbackDoesNotOverwriteBackups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bot.log")
	for suffix, content := range map[string]string{"": "active", ".1": "one", ".2": "two"} {
		if err := os.WriteFile(path+suffix, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w, err := NewRotatingFileWriter(path, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.maxBytes = 6
	var oldest string
	w.renameFunc = func(src, dst string) error {
		if dst == path+".1" { // Both promotion and restoring .2 to .1 are blocked.
			return errors.New("simulated lock during rollback")
		}
		if src == path+".2" {
			oldest = dst
		}
		return os.Rename(src, dst)
	}
	if n, err := w.Write([]byte("-more")); n != 5 || err != nil {
		t.Fatalf("expected usable active log, n=%d err=%v", n, err)
	}
	checkLogContents(t, path, map[string]string{"": "active-more", ".2": "one"})
	if data, err := os.ReadFile(oldest); err != nil || string(data) != "two" {
		t.Fatalf("oldest backup not preserved: %q, %v", data, err)
	}
}

func TestRotateRetriesExpiredBackupWithoutCreatingMore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bot.log")
	for suffix, content := range map[string]string{"": "active", ".1": "old", ".rotating.oldest.other": "uncertain"} {
		if err := os.WriteFile(path+suffix, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w, err := NewRotatingFileWriter(path, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	now := time.Now()
	w.nowFunc = func() time.Time { return now }
	w.maxBytes = 6
	locked := true
	var attempts []string
	w.removeFunc = func(name string) error {
		attempts = append(attempts, name)
		if locked {
			return os.ErrPermission
		}
		return os.Remove(name)
	}
	write := func(line string) {
		t.Helper()
		if n, err := w.Write([]byte(line)); n != len(line) || err != nil {
			t.Fatalf("append %q: n=%d err=%v", line, n, err)
		}
	}
	write("a")
	write("b")
	if len(attempts) != 1 {
		t.Fatalf("expected single cleanup during cooldown: %v", attempts)
	}
	now = now.Add(rotateRetryCooldown)
	write("c") // Retry even before the new active log fills up.
	now = now.Add(rotateRetryCooldown)
	write("defg")
	if len(attempts) != 3 || attempts[0] != attempts[1] || attempts[0] != attempts[2] {
		t.Fatalf("must retry only the committed expired file: %v", attempts)
	}
	checkLogContents(t, path, map[string]string{"": "abcdefg", ".1": "active", ".rotating.oldest.other": "uncertain"})
	locked = false
	now = now.Add(rotateRetryCooldown)
	write("h")
	checkLogContents(t, path, map[string]string{"": "h", ".1": "abcdefg", ".rotating.oldest.other": "uncertain"})
	if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 3 {
		t.Fatalf("left extra backups: %v, %v", entries, err)
	}
}

func TestClosedLogWriterCannotReopenAfterUnlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bot.log")
	w, err := NewRotatingFileWriter(path, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if n, err := w.Write([]byte("late")); n != 0 || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("stale log writer appended after closing: n=%d err=%v", n, err)
	}
}
