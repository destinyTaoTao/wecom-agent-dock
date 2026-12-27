package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkillsOffline(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	skill := filepath.Join(dir, ".agents", "skills", "demo")
	if err := os.MkdirAll(filepath.Join(skill, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	put := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(skill, "SKILL.md"), "test")
	put(filepath.Join(skill, "scripts", "read.py"), "open('touched','w').close()")
	var w bytes.Buffer
	if cmdSkills([]string{"-inspect", "demo"}, &w) != 0 || !strings.HasPrefix(w.String(), "code_sha256: ") {
		t.Fatal(w.String())
	}
	pack := filepath.Join(dir, "actions.yaml")
	put(pack, "version: 1\nskills:\n  demo:\n    "+strings.TrimSpace(w.String())+"\n    actions:\n      info: {script: scripts/read.py, description: Read info}\n")
	cfg := filepath.Join(dir, "bot.yaml")
	body := "group_mode: trusted\ndata_dir: " + filepath.ToSlash(filepath.Join(dir, "no-db")) + "\nbots:\n  - name: demo\n    credentials_file: missing.yaml\n"
	put(cfg, body+"read_only_mcp:\n  a: {url: 'http://private.example.invalid/mcp', tools: [lookup]}\n  b: {url: 'http://private.example.invalid/mcp', tools: [lookup]}\n")
	w.Reset()
	if cmdSkills([]string{"-config", cfg, "-pack", pack}, &w) != 1 || strings.Count(w.String(), "HTTPS") != 2 || strings.Contains(w.String(), "private.example") || !strings.Contains(w.String(), "info") {
		t.Fatal(w.String())
	}
	put(cfg, body)
	w.Reset()
	if cmdSkills([]string{"-config", cfg}, &w) != 0 {
		t.Fatal(w.String())
	}
	for _, p := range []string{filepath.Join(dir, "no-db"), filepath.Join(skill, "touched")} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("unexpected file %s", p)
		}
	}
}
