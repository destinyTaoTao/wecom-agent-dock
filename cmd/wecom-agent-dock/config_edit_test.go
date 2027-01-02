package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func editFixture(t *testing.T) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	t.Setenv("DOCK_EDIT_SAMPLE", "synthetic-private")
	if err := os.WriteFile(filepath.Join(dir, "credentials.yaml"), []byte("bot_id: sample\nbot_secret: sample-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	raw := []byte(strings.ReplaceAll(`# 原始注释
bots:
  - name: sample
    credentials_file: 'credentials.yaml'
admins: [ "${DOCK_EDIT_SAMPLE}" ]  # 不改动
default_agent: codex    # 旧注释
project_root: "foo # bar"
sync:
  session_idle_minutes: 120
`, "\n", "\r\n"))
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return path, raw
}

func TestEditLockConflictNamesLockAndPreservesWriter(t *testing.T) {
	path, raw := editFixture(t)
	lock := path + ".edit-lock"
	if err := os.WriteFile(lock, []byte("writer"), 0600); err != nil {
		t.Fatal(err)
	}
	err := editConfigFile(path, raw, map[string]any{"default_agent": "claude"})
	if !errors.Is(err, errEditChanged) || !strings.Contains(err.Error(), filepath.Base(lock)) {
		t.Fatalf("missing lock diagnostic: %v", err)
	}
	if b, _ := os.ReadFile(lock); string(b) != "writer" {
		t.Fatal("removed another writer's lock")
	}
	if b, _ := os.ReadFile(path); !bytes.Equal(b, raw) {
		t.Fatal("changed a locked configuration")
	}
}

func TestEditConfigFilePreservesRawReferences(t *testing.T) {
	path, raw := editFixture(t)
	root := filepath.Join(filepath.Dir(path), "demo # 项目")
	err := editConfigFile(path, raw, map[string]any{
		"default_agent": "claude", "default_role": "qa", "group_mode": "trusted",
		"project_root": root, "dm_policy": "admin_only", "sync.ttl_minutes": 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.DefaultAgent != "claude" || cfg.DefaultRole != "qa" || cfg.GroupMode != "trusted" ||
		cfg.DMPolicy != "admin_only" || cfg.Sync.TTLMinutes != 0 || cfg.ProjectRoot != root || cfg.Sync.SessionIdleMinutes != 120 {
		t.Fatal("edited configuration did not reload")
	}
	out, err := os.ReadFile(path)
	if err != nil || !bytes.HasPrefix(out, raw[:bytes.Index(raw, []byte("default_agent"))]) ||
		!bytes.Contains(out, []byte("    # 旧注释\r\n")) || bytes.Contains(out, []byte("sample-secret")) || bytes.Contains(out, []byte("synthetic-private")) {
		t.Fatal("unrelated YAML, comments, or private references changed")
	}
	if err := editConfigFile(path, out, map[string]any{"sync.ttl_minutes": 10}); err != nil {
		t.Fatal(err)
	}
	if cfg, err := config.Load(path); err != nil || cfg.Sync.TTLMinutes != 10 {
		t.Fatal("existing TTL not updated")
	}
}

func TestEditConfigFileRejectsUnsafeWrites(t *testing.T) {
	path, raw := editFixture(t)
	for _, changes := range []map[string]any{
		{"admins": "someone"}, {"sync.ttl_minutes": "0"}, {"sync.ttl_minutes": -1},
		{"default_role": "synthetic-private"}, {"dm_policy": 3}, {"group_mode": "unknown"},
	} {
		if err := editConfigFile(path, raw, changes); err == nil || strings.Contains(err.Error(), "synthetic-private") {
			t.Fatal("accepted invalid input or leaked contents")
		}
	}
	change := map[string]any{"default_agent": "claude"}
	if err := editConfigFile(path, []byte("stale"), change); err == nil {
		t.Fatal("overwrote a concurrent change")
	}
	if err := os.Remove(filepath.Join(filepath.Dir(path), "credentials.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := editConfigFile(path, raw, change); err == nil {
		t.Fatal("accepted a broken relative credential reference")
	}
	files, err := os.ReadDir(filepath.Dir(path))
	got, readErr := os.ReadFile(path)
	if err != nil || len(files) != 1 || readErr != nil || !bytes.Equal(got, raw) {
		t.Fatal("failed edit damaged the original or left temporary files")
	}
}

func TestEditConfigFileAddsSyncAndHonorsBotOverrides(t *testing.T) {
	path, raw := editFixture(t)
	raw = bytes.Replace(raw[:bytes.Index(raw, []byte("sync:"))], []byte("    credentials_file:"), []byte("    default_agent: pi\r\n    credentials_file:"), 1)
	raw = append(raw, []byte("group_mode: native-full\r\n")...)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := editConfigFile(path, raw, map[string]any{"group_mode": "restricted"}); err == nil {
		t.Fatal("ignored an incompatible bot-level agent")
	}
	if err := editConfigFile(path, raw, map[string]any{"sync.ttl_minutes": 11}); err != nil {
		t.Fatal(err)
	}
	if cfg, err := config.Load(path); err != nil || cfg.Sync.TTLMinutes != 11 {
		t.Fatal("new sync section missing")
	}
}

func TestEditConfigFileRejectsLinksAndOverlappingWriters(t *testing.T) {
	path, raw := editFixture(t)
	change := map[string]any{"default_role": "qa"}
	writer, err := lockEditConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := editConfigFile(path, raw, change); err == nil {
		t.Error("configuration edited with active writer")
	}
	writer.Close()
	link := filepath.Join(filepath.Dir(path), "other.yaml")
	if err := os.Link(path, link); err != nil {
		t.Fatal(err)
	}
	if err := editConfigFile(path, raw, change); err == nil {
		t.Error("configuration with multiple names was edited")
	}
}
