package agent

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testWord(t *testing.T, body string) string {
	t.Helper()
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	f, err := z.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	f, err = z.Create("word/header.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write([]byte("outside-body")); err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestArchivedImageAndWordDocumentScope(t *testing.T) {
	base := t.TempDir()
	group := filepath.Join(base, "data", "groups", "here")
	png := "\x89PNG\r\n\x1a\nfixture"
	image := putFixture(t, filepath.Join(group, "docs", "case.png"), png)
	other := putFixture(t, filepath.Join(base, "data", "groups", "other", "docs", "case.png"), png)
	regular := putFixture(t, filepath.Join(base, "repo", "case.png"), png)
	old := putFixture(t, filepath.Join(group, "tmp", "earlier", "case.png"), png)
	fake := putFixture(t, filepath.Join(group, "docs", "text.png"), "not an image")
	if err := os.Symlink(other, filepath.Join(group, "docs", "alias.png")); err != nil {
		t.Fatal(err)
	}
	doc := putFixture(t, filepath.Join(group, "docs", "迭代.docx"), testWord(t, `<w:document xmlns:w="urn:sample"><w:body><w:p><w:r><w:t>测试</w:t><w:t>需求</w:t></w:r></w:p><w:p><w:t>password=fixture-private</w:t></w:p></w:body></w:document>`))
	scope := TurnRequest{WorkDir: filepath.Dir(regular), GroupDir: group}.readScope("")
	if _, mime, err := scope.attachmentImage(image); err != nil || mime != "image/png" {
		t.Errorf("own safe archive: %s %v", mime, err)
	}
	for _, path := range []string{other, regular, old, fake, filepath.Join(group, "docs", "alias.png")} {
		if _, _, err := scope.attachmentImage(path); err == nil {
			t.Error("unexpected image read", filepath.Base(path))
		}
	}
	got, err := scope.read(t.Context(), map[string]string{"path": doc})
	if err != nil || !strings.Contains(got, "1: 测试需求") || strings.Contains(got, "fixture-private") || strings.Contains(got, "outside-body") {
		t.Errorf("docx read: %v %q", err, got)
	}
	for _, bad := range []string{"not a zip", testWord(t, "<unsafe>"), testWord(t, strings.Repeat("a", maxReadBytes+1))} {
		putFixture(t, doc, bad)
		if _, err := scope.read(t.Context(), map[string]string{"path": doc}); err == nil {
			t.Fatal("invalid/oversize document accepted")
		}
	}
	if err := os.Remove(image); err != nil {
		t.Fatal(err)
	}
	if _, _, err := scope.attachmentImage(image); err == nil {
		t.Fatal("deleted image still readable")
	}
}
