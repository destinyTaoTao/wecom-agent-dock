package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRunScriptPropagatesInitFailure(t *testing.T) {
	tmp := t.TempDir()
	scripts := filepath.Join(tmp, "scripts")
	if err := os.Mkdir(scripts, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"run.ps1", "instance-lib.ps1"} {
		raw, err := os.ReadFile(filepath.Join(repoRootFromCmdDir(t), "scripts", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(scripts, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	build := exec.Command("go", "build", "-trimpath", "-o", filepath.Join(tmp, "wecom-agent-dock.exe"), ".")
	if err := build.Run(); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(tmp, "missing.yaml")
	invoke := func() int {
		t.Helper()
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatal("test must only exercise missing config")
		}
		cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", filepath.Join(scripts, "run.ps1"), "-ConfigPath", dst)
		cmd.Dir = tmp
		if err := cmd.Run(); err != nil {
			if e, ok := err.(*exec.ExitError); ok {
				return e.ExitCode()
			}
			t.Fatal(err)
		}
		return 0
	}
	if code := invoke(); code != 1 {
		t.Fatalf("missing template exit=%d", code)
	}
	if err := os.WriteFile(filepath.Join(tmp, "config.example.yaml"), []byte("bots: []"), 0600); err != nil {
		t.Fatal(err)
	}
	if code := invoke(); code != 0 {
		t.Fatalf("valid template exit=%d", code)
	}
	raw, err := os.ReadFile(dst)
	if err != nil || string(raw) != "bots: []" {
		t.Fatal("template not copied")
	}
}
