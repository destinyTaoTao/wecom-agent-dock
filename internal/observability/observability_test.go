package observability

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
