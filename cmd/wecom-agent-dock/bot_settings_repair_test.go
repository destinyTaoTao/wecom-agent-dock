package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestCredentialRepairPrivateAndConfirmed(t *testing.T) {
	path, old := botFixture(t)
	dir := filepath.Join(filepath.Dir(old), "secrets")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	before := bytes.Replace(botRead(t, path), []byte("credentials_file: primary.yaml"), []byte("credentials_file: secrets/primary.yaml"), 1)
	before = append(before, []byte("group_mode: native-full\r\n")...)
	if err := os.WriteFile(path, before, 0600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "primary.yaml")
	for _, answer := range []string{"n", "y", "native-full"} {
		w, out := newTestWizard(t, wizardLines("2", "fake-new-id", "fake-new-secret", answer))
		err := w.manageBots(path)
		if (err == nil) != (answer == "native-full") || !bytes.Equal(before, botRead(t, path)) {
			t.Fatalf("wrong confirmation or config mutation for %s: %v", answer, err)
		}
		if !strings.Contains(out.String(), "重建") || !strings.Contains(out.String(), "输入 native-full") ||
			strings.Contains(out.String(), "fake-new") || strings.Contains(out.String(), "private-owner") {
			t.Fatal("unsafe or incomplete repair instructions")
		}
		if info, err := os.Lstat(target); answer != "native-full" {
			if !os.IsNotExist(err) {
				t.Fatal("unconfirmed file created")
			}
		} else if err != nil || !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
			t.Fatal("missing or unprotected credential file")
		}
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.ValidateForRun() != nil || cfg.Bots[0].BotID != "fake-new-id" || cfg.Bots[0].BotSecret != "fake-new-secret" {
		t.Fatal("unable to load restored credentials")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Fatal("staging artifacts or locks remain")
	}
}

func TestCredentialRepairDoesNotOverwriteOrLeaveInvalidState(t *testing.T) {
	for _, mode := range []string{"malformed", "concurrent-file", "concurrent-config", "file-locked", "config-locked", "duplicate-id"} {
		t.Run(mode, func(t *testing.T) {
			path, file := botFixture(t)
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			before := botRead(t, path)
			input := []string{"2"}
			var expected []byte
			write := func(name string, data []byte) {
				t.Helper()
				if err := os.WriteFile(name, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "malformed":
				expected = []byte("bot_secret: invalid-other-owner")
				write(file, expected)
			case "file-locked":
				write(file+".edit-lock", nil)
			case "config-locked":
				write(path+".edit-lock", nil)
			case "duplicate-id":
				input = append(input, "1")
				before = bytes.Replace(before, []byte("# shared"), []byte("  - name: duplicate\r\n    bot_id: sample-id\r\n    bot_secret: second-secret\r\n# shared"), 1)
				write(path, before)
			}
			w, out := newTestWizard(t, wizardLines(append(input, "sample-id", "sample-secret", "y")...))
			w.secret = func() (string, error) {
				w.secret = w.line
				switch mode {
				case "concurrent-file":
					expected = []byte("concurrent")
					write(file, expected)
				case "concurrent-config":
					before = append(before, []byte("# new owner")...)
					write(path, before)
				}
				return w.line()
			}
			err := w.manageBots(path)
			if err == nil || !bytes.Equal(before, botRead(t, path)) || strings.Contains(out.String()+err.Error(), "sample-secret") {
				t.Fatal("unexpected repair success, disclosure or configuration mutation")
			}
			after, err := os.ReadFile(file)
			if expected != nil && !bytes.Equal(after, expected) || expected == nil && !os.IsNotExist(err) {
				t.Fatal("damaged preexisting file or left rejected credentials")
			}
		})
	}
}

func TestCredentialRepairPathBoundaries(t *testing.T) {
	data := t.TempDir()
	path := filepath.Join(data, "config.yaml")
	for _, target := range []string{
		filepath.Join(t.TempDir(), "foreign.yaml"),
		filepath.Join(data, "other.exe"),
		filepath.Join(data, "secrets", "missing", "primary.yaml"),
	} {
		if _, err := credentialRepairDir(path, target, data); err == nil {
			t.Fatal("unsafe credential destination accepted")
		}
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(data, "secrets")); err == nil {
		if _, err := credentialRepairDir(path, filepath.Join(data, "secrets", "primary.yaml"), data); err == nil {
			t.Fatal("followed symlink to external location")
		}
	}
}
