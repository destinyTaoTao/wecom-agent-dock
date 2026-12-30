package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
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
	for _, entry := range []string{"setup", "start", "stop", "autostart", "manage"} {
		if !slices.Contains(windowsFiles, entry+".cmd") || slices.Contains(windowsFiles, entry+".command") ||
			!slices.Contains(unixFiles, entry+".command") || slices.Contains(unixFiles, entry+".cmd") {
			t.Fatalf("missing or wrong platform for top-level %s launcher", entry)
		}
	}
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
	for _, f := range []string{"README.md", "docs/GETTING_STARTED.md", "docs/assets/cover.webp", "docs/assets/wecom-setup.svg", "docs/assets/architecture.svg", "docs/assets/context.svg", "docs/assets/conversation.svg", "LICENSE", "scripts/run.sh", "scripts/stop.sh", "scripts/install-autostart.sh", "config.example.yaml", "internal/bot/authorization_darwin.go", "scripts/package.go"} {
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
	if err := os.WriteFile(filepath.Join(tmp, project), []byte("synthetic"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := archive(tgz, tmp, []string{project, "setup.command", "start.command", "scripts/run.sh", "config.example.yaml"}); err != nil {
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
		if e == io.EOF && i == 5 {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		if (h.Mode&0111 != 0) != (h.Name != project+"/config.example.yaml") {
			t.Fatal("bad macOS mode", h.Name)
		}
	}
}

func TestPackagingRejectsPrivateTemplate(t *testing.T) {
	if err := checkPublicTemplate("../config.example.yaml"); err != nil {
		t.Fatalf("default public template rejected: %v", err)
	}
	raw, err := os.ReadFile("../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "template.yaml")
	for _, change := range [][2]string{
		{"${WECOM_BOT_SECRET}", "fixture-unsafe"},
		{"admins: []", "admins: [owner]"},
		{`project_root: ""`, `project_root: "~/work"`},
		{`data_dir: "~/.wecom-agent-dock"`, `data_dir: "~/other"`},
		{`trusted_lark_docs_as: ""`, `trusted_lark_docs_as: "user"`},
		{"trusted_queries: {}", "trusted_queries: {invoice: {skill: read-invoice}}"},
		{"extra_args: []", "extra_args: [--unsafe]"},
		{`binary: "claude"`, `binary: "/custom/claude"`},
		{`sandbox_mode: "read-only"`, `sandbox_mode: "workspace-write"`},
		{`admins: []`, "admins: []\nunknown_option: value"},
		{`admins: []`, "admins: []\n---\nprivate_file: value"},
		{"raw_roles: []", "raw_roles: [qa]"},
		{`group_mode: "restricted"`, `group_mode: "trusted"`},
		{"admin_group_takeover: false", "admin_group_takeover: true"},
		{"admin_inject_read_only_mcp: false", "admin_inject_read_only_mcp: true"},
		{"privileged_skills: []", "privileged_skills: [ops-deploy]"},
		{"delegable_skills: []", "delegable_skills: [ops-restart-*]"},
		{"trusted_drop_env_vars: []", "trusted_drop_env_vars: [INTERNAL_ADMIN_SECRET]"},
	} {
		mutated := strings.ReplaceAll(string(raw), change[0], change[1])
		if mutated == string(raw) {
			t.Fatalf("template missing expected default %q", change[0])
		}
		if err := os.WriteFile(f, []byte(mutated), 0600); err != nil {
			t.Fatal(err)
		}
		if checkPublicTemplate(f) == nil {
			t.Fatalf("private template accepted after replacing %q -> %q", change[0], change[1])
		}
	}
}

func TestUnixOpsScriptsPackagingLineEndingsAndHygiene(t *testing.T) {
	t.Chdir("..")
	wantUnix := []string{"setup.command", "start.command", "stop.command", "autostart.command", "manage.command", "scripts/run.sh", "scripts/stop.sh", "scripts/install-autostart.sh"}
	for _, script := range wantUnix {
		if !slices.Contains(unixFiles, script) {
			t.Fatalf("unixFiles missing %s: %v", script, unixFiles)
		}
	}

	tmp := t.TempDir()
	files, err := copySources(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, script := range wantUnix {
		if !slices.Contains(files, script) {
			t.Fatalf("source archive missing %s", script)
		}
	}

	// Verify source zip includes all unix ops scripts with 0755 mode and LF-only line endings.
	srcZip := filepath.Join(tmp, "source.zip")
	if err := archive(srcZip, tmp, files); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.OpenReader(srcZip)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	seenZip := map[string]bool{}
	for _, entry := range zr.File {
		rel := strings.TrimPrefix(entry.Name, project+"/")
		if !slices.Contains(wantUnix, rel) {
			continue
		}
		seenZip[rel] = true
		if gotMode := entry.Mode() & 0o777; gotMode != 0o755 {
			t.Fatalf("source zip %s mode=%04o, want 0755", rel, gotMode)
		}
		rc, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("\r")) {
			t.Fatalf("source zip %s contains CR/CRLF line endings", rel)
		}
	}
	for _, script := range wantUnix {
		if !seenZip[script] {
			t.Fatalf("source zip missing %s", script)
		}
	}

	// Verify macOS tar.gz archive includes all unixFiles with exact 0755 mode and LF-only contents.
	macList := slices.Concat(unixFiles, []string{"config.example.yaml"})
	macTgz := filepath.Join(tmp, "mac-ops.tar.gz")
	if err := archive(macTgz, tmp, macList); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(macTgz)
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
	seenTar := map[string]bool{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		rel := strings.TrimPrefix(h.Name, project+"/")
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(wantUnix, rel) {
			seenTar[rel] = true
			if gotMode := h.Mode & 0o777; gotMode != 0o755 {
				t.Fatalf("mac tar.gz %s mode=%04o, want 0755", rel, gotMode)
			}
			if bytes.Contains(data, []byte("\r")) {
				t.Fatalf("mac tar.gz %s contains CR/CRLF line endings", rel)
			}
		} else if gotMode := h.Mode & 0o777; gotMode != 0o644 {
			t.Fatalf("mac tar.gz non-script %s mode=%04o, want 0644", rel, gotMode)
		}
	}
	for _, script := range wantUnix {
		if !seenTar[script] {
			t.Fatalf("mac tar.gz missing %s", script)
		}
	}

	// Static hygiene checks on all repository shell scripts: pure LF, POSIX shebang, no secrets or private paths.
	forbiddenSubstrings := []string{
		"-----BEGIN ",
		"PRIVATE KEY",
		"WECOM_BOT_SECRET",
		"/Users/",
		"/home/",
		"C:\\Users\\",
	}
	for _, script := range append(slices.Clone(wantUnix), "scripts/build.sh") {
		raw, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("\r")) {
			t.Fatalf("%s must use LF line endings (found CR byte)", script)
		}
		if !bytes.HasPrefix(raw, []byte("#!/bin/sh\n")) {
			t.Fatalf("%s must start with POSIX #!/bin/sh shebang", script)
		}
		content := string(raw)
		for _, bad := range forbiddenSubstrings {
			if strings.Contains(content, bad) {
				t.Fatalf("%s contains forbidden secret/private token %q", script, bad)
			}
		}
	}

	// Verify key security invariants in stop.sh and install-autostart.sh.
	stopRaw, err := os.ReadFile("scripts/stop.sh")
	if err != nil {
		t.Fatal(err)
	}
	stopText := string(stopRaw)
	if strings.Contains(stopText, "pkill") {
		t.Fatal("scripts/stop.sh must never invoke pkill")
	}
	for _, want := range []string{"wecom-agent-dock.lock", "ps -p", "-o command=", "launchctl bootout"} {
		if !strings.Contains(stopText, want) {
			t.Fatalf("scripts/stop.sh missing expected safety mechanism %q", want)
		}
	}

	autostartRaw, err := os.ReadFile("scripts/install-autostart.sh")
	if err != nil {
		t.Fatal(err)
	}
	autostartText := string(autostartRaw)
	for _, want := range []string{
		"LimitLoadToSessionType",
		"<string>Aqua</string>",
		"<key>RunAtLoad</key>",
		"<key>SuccessfulExit</key>",
		"<false/>",
		"/opt/homebrew/bin",
		"/usr/local/bin",
		"launchctl bootstrap",
		"launchctl bootout",
	} {
		if !strings.Contains(autostartText, want) {
			t.Fatalf("scripts/install-autostart.sh missing expected LaunchAgent requirement %q", want)
		}
	}
}
