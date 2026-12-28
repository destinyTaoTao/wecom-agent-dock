package main

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/observability"
)

func TestInstanceLockGuardsLogRecovery(t *testing.T) {
	defer slog.SetDefault(slog.Default())
	cfg := &config.Config{DataDir: t.TempDir()}
	path := filepath.Join(cfg.DataDir, "bot.log")
	lockPath := filepath.Join(cfg.DataDir, "wecom-agent-dock.lock")
	owner, err := observability.AcquireInstanceLock(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	if err := os.WriteFile(path+".rotating", []byte("active"), 0o600); err != nil {
		t.Fatal(err)
	}
	if closeInstance, err := setupInstanceLogging(cfg); err == nil {
		closeInstance()
		t.Fatal("second instance acquired lock")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected instance touched active log: %v", err)
	}
	owner.Release()
	closeInstance, err := setupInstanceLogging(cfg)
	if err != nil {
		t.Fatal(err)
	}
	closeInstance()
	if got, err := os.ReadFile(path); err != nil || string(got) != "active" {
		t.Fatalf("new owner failed to recover log: %q, %v", got, err)
	}
	next, err := observability.AcquireInstanceLock(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	next.Release()
}
