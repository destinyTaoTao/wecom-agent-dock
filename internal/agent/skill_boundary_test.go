package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestSkillFilterDoesNotExpandWithSizeOrAliases(t *testing.T) {
	user := t.TempDir()
	t.Setenv("USERPROFILE", user)
	t.Setenv("HOME", user)
	root := filepath.Join(user, ".agents", "skills")
	makeSkill := func(name string) string {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# "+name), 0600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	secret := makeSkill("secret-script")
	makeSkill("desktop-browser")
	for i := 0; i < 125; i++ {
		makeSkill(fmt.Sprintf("read-%03d", i))
	}
	if err := os.Symlink(secret, filepath.Join(root, "read-alias")); err != nil {
		t.Fatal(err)
	}
	req := TurnRequest{SkillExcludePrefixes: []string{"desktop-*"}, PrivilegedSkills: []string{"secret-*"}}
	dirs := req.trustedSkillAddDirs()
	for _, d := range dirs {
		if pathsOverlap(d, secret) || pathsOverlap(d, filepath.Join(root, "desktop-browser")) {
			t.Errorf("broad or forbidden directory in allowed paths: %s", filepath.Base(d))
		}
	}
	if len(dirs) != 125 {
		t.Errorf("got %d paths, want 125 allowed skills", len(dirs))
	}
	mirrored := mirrorLiveSkills(user, "", filepath.Join(user, "mirror"), req.skillPolicy())
	for _, name := range []string{"secret-script", "desktop-browser", "read-alias"} {
		if _, ok := mirrored[name]; ok {
			t.Errorf("hidden skill mirrored: %s", name)
		}
	}
	if len(mirrored) != 125 {
		t.Errorf("mirrored %d, want 125 allowed skills", len(mirrored))
	}
}

func TestMirrorRejectsUnmanagedSkillsAndLinkedConfiguration(t *testing.T) {
	user := t.TempDir()
	t.Setenv("USERPROFILE", user)
	t.Setenv("HOME", user)
	req := TurnRequest{GroupDir: filepath.Join(user, "data", "groups", "room"), SessionKey: "room:reader:claude"}
	home, err := req.claudeTrustedHome()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "skills", "unmanaged")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := req.claudeTrustedHome(); err == nil {
		t.Fatal("unmanaged entry accepted after cache hit")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("conflict should not be deleted")
	}
	target := filepath.Join(user, "outside")
	if err := os.WriteFile(target, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "mcp.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := writeFileIfChanged(link, []byte("overwrite"), 0600); err == nil {
		t.Fatal("followed configuration link")
	}
	if body, err := os.ReadFile(target); err != nil || string(body) != "unchanged" {
		t.Fatal("linked file changed")
	}
}
