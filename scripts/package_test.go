package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPublicSourcesAndArchiveModes(t *testing.T) {
	t.Chdir("..")
	tmp := t.TempDir()
	files, err := copySources(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f == "config.yaml" || strings.HasPrefix(f, "runtime/") || strings.Contains(f, "AGENTS.md") || strings.HasSuffix(f, ".db") || strings.HasSuffix(f, ".exe") {
			t.Fatal("private files selected")
		}
	}
	for _, f := range []string{"README.md", "docs/GETTING_STARTED.md", "docs/assets/cover.webp", "docs/assets/architecture.svg", "docs/assets/conversation.svg", "LICENSE", "scripts/run.sh", "config.example.yaml", "internal/bot/authorization_darwin.go", "scripts/package.go"} {
		if !slices.Contains(files, f) {
			t.Fatal("missing", f)
		}
	}
	if err := copyPublicFile("../outside", tmp); err == nil {
		t.Fatal("non-local entry")
	}
	if err := os.WriteFile(filepath.Join(tmp, "config.yaml"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	z := filepath.Join(tmp, "source.zip")
	if err := archive(z, tmp, files); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.OpenReader(z)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	if len(zr.File) != len(files) {
		t.Fatal("unexpected archive contents")
	}
	for _, entry := range zr.File {
		if !strings.HasPrefix(entry.Name, project+"/") || entry.Name == project+"/config.yaml" {
			t.Fatal("private archive entry")
		}
	}
	tgz := filepath.Join(tmp, "mac.tar.gz")
	if err := archive(tgz, tmp, []string{"scripts/run.sh", "config.example.yaml"}); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(tgz)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for i := 0; ; i++ {
		h, e := tr.Next()
		if e == io.EOF && i == 2 {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		if (h.Mode&0111 != 0) != strings.HasSuffix(h.Name, ".sh") {
			t.Fatal("bad macOS mode", h.Name)
		}
	}
}

func TestPackagingRejectsPrivateTemplate(t *testing.T) {
	raw, err := os.ReadFile("../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "template.yaml")
	for _, change := range [][2]string{
		{"${WECOM_BOT_SECRET}", "fixture-unsafe"},
		{"admins: []", "admins: [owner]"},
		{"raw_roles: []", "raw_roles: [qa]"},
		{`group_mode: "restricted"`, `group_mode: "trusted"`},
	} {
		if err := os.WriteFile(f, []byte(strings.ReplaceAll(string(raw), change[0], change[1])), 0600); err != nil {
			t.Fatal(err)
		}
		if checkPublicTemplate(f) == nil {
			t.Fatal("private template accepted")
		}
	}
}
