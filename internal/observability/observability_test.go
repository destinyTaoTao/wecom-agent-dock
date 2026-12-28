package observability

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRotatingFileWriter(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bot.log")
	w, err := NewRotatingFileWriter(p, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	// Force small maxBytes for fast unit test
	w.maxBytes = 64
	defer w.Close()

	for i := 0; i < 6; i++ {
		if _, err := w.Write([]byte(strings.Repeat("a", 30) + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(p + ".1"); err != nil {
		t.Fatalf("expected rotated backup .1: %v", err)
	}
}

func TestRotatingFileWriterRotateFailureNoPanic(t *testing.T) {
	t.Run("reopen_failure_returns_error_and_recovers", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "bot.log")
		w, err := NewRotatingFileWriter(p, 1, 2)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		w.maxBytes = 16

		if _, err := w.Write([]byte("1234567890\n")); err != nil {
			t.Fatalf("initial write failed: %v", err)
		}

		// Point w.path inside a regular file so openLocked() deterministically fails on
		// Windows and Unix during rotation without relying on chmod semantics.
		blockerFile := filepath.Join(dir, "not-a-dir")
		if err := os.WriteFile(blockerFile, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		w.path = filepath.Join(blockerFile, "bot.log")

		// Exceed maxBytes to trigger rotation: must return error instead of nil-deref panic.
		if n, err := w.Write([]byte("trigger-rotation-payload\n")); err == nil || n != 0 {
			t.Fatalf("expected rotation open failure error without panic, got n=%d err=%v", n, err)
		}
		// Subsequent write while still broken must also return error without panic.
		if n, err := w.Write([]byte("second-attempt\n")); err == nil || n != 0 {
			t.Fatalf("expected repeated open failure without panic, got n=%d err=%v", n, err)
		}

		// Restore valid path: writer must recover cleanly on the next Write.
		w.path = p
		if _, err := w.Write([]byte("recovered-line\n")); err != nil {
			t.Fatalf("expected writer to recover after valid path restored: %v", err)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "recovered-line") {
			t.Fatalf("expected recovered write in log file, got %q", string(raw))
		}
	})

	t.Run("rename_blocked_falls_back_without_panic", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "bot.log")
		w, err := NewRotatingFileWriter(p, 1, 1)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		w.maxBytes = 16

		if _, err := w.Write([]byte("initial-line\n")); err != nil {
			t.Fatal(err)
		}
		// With maxBackups=1, os.Remove(p+".1") fails on a non-empty directory across both
		// Windows and Unix, so os.Rename(p, p+".1") deterministically fails.
		blockDir := p + ".1"
		if err := os.MkdirAll(blockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(blockDir, "hold"), []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Must fall back to reopening and appending to p without panicking.
		if _, err := w.Write([]byte("after-blocked-rename\n")); err != nil {
			t.Fatalf("expected fallback append when rename is blocked, got err=%v", err)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "initial-line") || !strings.Contains(string(raw), "after-blocked-rename") {
			t.Fatalf("expected both lines preserved in %s, got %q", p, string(raw))
		}
	})
}

func TestHealthServerLoopback(t *testing.T) {
	if _, err := StartHealthServer("0.0.0.0:18999", nil, nil); err == nil {
		t.Fatal("expected non-loopback address to be rejected")
	}
	srv, err := StartHealthServer("127.0.0.1:0", func() bool { return true }, func() map[string]any {
		return map[string]any{"active_tasks": 2}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	resp, err := http.Get("http://" + srv.Addr() + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		t.Fatal(err)
	}
	if data["active_tasks"].(float64) != 2 {
		t.Fatalf("unexpected status payload: %+v", data)
	}
}

func TestInstanceLockPreventsDuplicate(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "wecom-agent-dock.lock")
	l1, err := AcquireInstanceLock(lockPath)
	if err != nil {
		t.Fatalf("first lock should succeed: %v", err)
	}
	if _, err := AcquireInstanceLock(lockPath); err == nil {
		l1.Release()
		t.Fatal("second concurrent lock should fail")
	}
	l1.Release()

	l2, err := AcquireInstanceLock(lockPath)
	if err != nil {
		t.Fatalf("lock after Release should succeed: %v", err)
	}
	l2.Release()
}

func TestRotatingFileWriterPreservesBackupsAndCoolsDownOnLock(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bot.log")
	if err := os.WriteFile(p+".1", []byte("backup-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p+".2", []byte("backup-2"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	w, err := NewRotatingFileWriter(p, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.maxBytes = 16
	w.nowFunc = func() time.Time { return now }

	renameAttempts := 0
	blockActive := true
	w.renameFunc = func(oldpath, newpath string) error {
		renameAttempts++
		if blockActive && oldpath == p {
			return errors.New("simulated Windows sharing violation")
		}
		return os.Rename(oldpath, newpath)
	}

	if _, err := w.Write([]byte("initial-oversized-line\n")); err != nil {
		t.Fatal(err)
	}
	// Multiple writes while active file is locked must neither wipe .1/.2 nor thrash rename.
	for i := range 5 {
		if _, err := w.Write([]byte("more-log-content-" + string(rune('a'+i)) + "\n")); err != nil {
			t.Fatalf("write %d failed: %v", i, err)
		}
	}
	if renameAttempts != 1 {
		t.Fatalf("expected 1 rename attempt during cooldown, got %d", renameAttempts)
	}
	b1, err1 := os.ReadFile(p + ".1")
	b2, err2 := os.ReadFile(p + ".2")
	if err1 != nil || string(b1) != "backup-1" || err2 != nil || string(b2) != "backup-2" {
		t.Fatalf("backups were damaged on active rename failure: b1=(%q,%v) b2=(%q,%v)", b1, err1, b2, err2)
	}

	// Once lock clears and cooldown expires, rotation succeeds normally.
	blockActive = false
	now = now.Add(rotateRetryCooldown + time.Second)
	if _, err := w.Write([]byte("post-cooldown-line\n")); err != nil {
		t.Fatal(err)
	}
	if b2After, err := os.ReadFile(p + ".2"); err != nil || string(b2After) != "backup-1" {
		t.Fatalf("expected previous .1 shifted to .2 after recovery, got (%q,%v)", b2After, err)
	}
}
