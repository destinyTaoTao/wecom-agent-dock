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

func TestSkillsPreviewCombinedPacksByEnvironment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".agents", "skills", "demo")
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	put := func(file, body string) string {
		t.Helper()
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	put(filepath.Join(dir, "SKILL.md"), "sample guide")
	for _, script := range []string{"read", "knowledge_store"} {
		put(filepath.Join(dir, "scripts", script+".py"), "raise AssertionError()")
	}
	var w bytes.Buffer
	if cmdSkills([]string{"-inspect", "demo"}, &w) != 0 {
		t.Fatal(w.String())
	}
	header := "version: 1\nskills:\n  demo:\n    " + w.String() + "    journal: state/notes.md\n    actions:\n"
	a := put(filepath.Join(home, "a.yaml"), header+`      hosts:
        description: List hosts
        script: scripts/read.py
        args: ["{env}"]
        params:
          env: {type: environment, values: [blue, green]}
      source: {mcp_source: data}
`)
	b := put(filepath.Join(home, "b.yaml"), header+`      detail:
        description: Read a host
        script: scripts/read.py
        args: ["{env}", "{host}"]
        params:
          env: {type: environment, values: [blue]}
          host: {type: name, from_result: hosts.name}
      sensitive: {script: scripts/read.py, description: Admin only, admin_only: true}
`)
	cfg := put(filepath.Join(home, "config.yaml"), `group_mode: trusted
read_only_mcp:
  data: {url: 'http://127.0.0.1:8801', tools: [lookup], scopes: [blue, seabreeze]}
  alternate: {url: 'http://127.0.0.1:8802', tools: [lookup], scopes: [green]}
`)
	for _, env := range []string{"blue", "seabreeze", "green", "missing"} {
		w.Reset()
		status := cmdSkills([]string{"-config", cfg, "-pack", a, "-pack", b, "-env", env}, &w)
		if env == "missing" {
			if status != 1 || strings.Contains(w.String(), "query_hosts") {
				t.Fatal(w.String())
			}
			continue
		}
		if status != 0 || !strings.Contains(w.String(), "脚本查询=3  MCP 笔记来源=1") || !strings.Contains(w.String(), "query_hosts") || !strings.Contains(w.String(), "read_skill_notes") || strings.Contains(w.String(), "query_sensitive") || strings.Contains(w.String(), "query_detail") != (env != "green") {
			t.Fatal(env, w.String())
		}
	}
}

func TestSkillsExplainsNativeDiscoveryWithoutReadingPack(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(cfg, []byte("group_mode: native-full\ntrusted_skill_packs: [missing.yaml]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if rc := cmdSkills([]string{"-config", cfg, "-env", "sandbox"}, &out); rc != 0 || !strings.Contains(out.String(), "native-full") || !strings.Contains(out.String(), "无需") || strings.Contains(out.String(), "MCP=0") || !strings.Contains(out.String(), "写入") {
		t.Fatalf("missing discovery warning %d %s", rc, out.String())
	}

	// Hybrid config (native-full + read_only_mcp for member DMs or admin injection) must still validate ReadOnlyMCP.
	hybridBad := filepath.Join(t.TempDir(), "hybrid-bad.yaml")
	if err := os.WriteFile(hybridBad, []byte("group_mode: native-full\ndm_policy: open\nread_only_mcp:\n  bad: {url: 'http://remote.example.invalid/mcp', tools: [read]}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if rc := cmdSkills([]string{"-config", hybridBad}, &out); rc != 1 || !strings.Contains(out.String(), "[!] MCP") {
		t.Fatalf("expected invalid ReadOnlyMCP to fail under native-full hybrid config: rc=%d out=%s", rc, out.String())
	}
	hybridOK := filepath.Join(t.TempDir(), "hybrid-ok.yaml")
	if err := os.WriteFile(hybridOK, []byte("group_mode: native-full\ndm_policy: open\nread_only_mcp:\n  ok: {url: 'http://127.0.0.1:8801/mcp', tools: [read]}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if rc := cmdSkills([]string{"-config", hybridOK}, &out); rc != 0 || !strings.Contains(out.String(), "[ok] MCP ok") {
		t.Fatalf("expected valid ReadOnlyMCP to pass under native-full hybrid config: rc=%d out=%s", rc, out.String())
	}
}
