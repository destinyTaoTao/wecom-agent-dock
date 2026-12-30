package main

import (
	"bytes"
	"encoding/xml"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestPublishedDocumentation(t *testing.T) {
	t.Chdir("..")
	for _, doc := range []string{"README.md", "docs/GETTING_STARTED.md"} {
		raw, err := os.ReadFile(doc)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`\]\(([^)\s]+)\)`).FindAllSubmatch(raw, -1) {
			ref := string(m[1])
			if strings.HasPrefix(ref, "https://") || strings.HasPrefix(ref, "http://127.0.0.1:") {
				continue
			}
			file, anchor, _ := strings.Cut(ref, "#")
			if file == "" {
				file = doc
			} else {
				file = path.Join(path.Dir(doc), file)
			}
			if !slices.Contains(common, file) && file != "LICENSE" && file != "THIRD_PARTY_NOTICES.txt" {
				t.Errorf("%s links outside the platform package: %s", doc, ref)
				continue
			}
			if anchor != "" {
				content, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for line := range strings.SplitSeq(string(content), "\n") {
					if !strings.HasPrefix(line, "#") {
						continue
					}
					// The linked headings use letters and spaces. GitHub lowercases
					// Latin letters and uses a hyphen for each space in the fragment.
					title := strings.TrimSpace(strings.TrimLeft(line, "#"))
					if strings.ReplaceAll(strings.ToLower(title), " ", "-") == anchor {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("%s: unknown anchor %s", doc, ref)
				}
			}
		}
	}
	for _, file := range common {
		if path.Ext(file) != ".svg" {
			continue
		}
		t.Run(path.Base(file), func(t *testing.T) {
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			dec := xml.NewDecoder(bytes.NewReader(raw))
			seen := map[string]bool{}
			for {
				tok, err := dec.Token()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if el, ok := tok.(xml.StartElement); ok {
					seen[el.Name.Local] = true
					if el.Name.Local == "script" || el.Name.Local == "foreignObject" {
						t.Error("unexpected interactive SVG content")
					}
					for _, attr := range el.Attr {
						if attr.Name.Local == "href" && !strings.HasPrefix(attr.Value, "#") {
							t.Error("external SVG content")
						}
					}
				}
			}
			if !seen["svg"] || !seen["title"] || !seen["desc"] {
				t.Error("diagram missing accessible title or description")
			}
		})
	}
}

func TestReadmeNativeExample(t *testing.T) {
	data, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	example := regexp.MustCompile("```yaml\\r?\\n(group_mode: [^\\r\\n]+)\\r?\\n```").FindSubmatch(data)
	if example == nil {
		t.Fatal("missing one-line group mode example")
	}
	cfg, err := config.Parse(example[1])
	if err != nil || cfg.NativeGroupMode() != config.Native || cfg.DMPolicy != config.DefaultDMPolicy || cfg.AdminGroupTakeover {
		t.Fatal("the native example should inherit CLI permissions and keep private chat defaults")
	}
}

func TestGuideConfigurationExamples(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("DOCS_MCP_TOKEN", "synthetic-token")
	raw, err := os.ReadFile("../docs/GETTING_STARTED.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := regexp.MustCompile("(?s)```yaml\\r?\\n(.*?)```").FindAllSubmatch(raw, -1)
	if len(blocks) < 8 {
		t.Fatalf("only %d examples found", len(blocks))
	}
	file := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(file, blocks[0][1], 0600); err != nil {
		t.Fatal(err)
	}
	credentials := filepath.Join(home, ".wecom-agent-dock", "secrets", "primary.yaml")
	if err := os.MkdirAll(filepath.Dir(credentials), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentials, blocks[1][1], 0600); err != nil {
		t.Fatal(err)
	}
	base, err := config.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := base.ValidateForRun(); err != nil {
		t.Fatal(err)
	}
	if base.GroupMode != "restricted" || base.Agents.Codex.Model != "" || base.Agents.Codex.Effort != "" ||
		base.Agents.Claude.Model != "" || base.Agents.Claude.Effort != "" || base.Agents.Claude.UseModelSettings ||
		base.Agents.OpenCode.Model != "" || base.Access.WeComCLI != "" {
		t.Fatal("minimal installation must keep restricted mode, CLI defaults and optional account integrations off")
	}
	skillDir := filepath.Join(base.DataDir, "skills", "order-guide")
	if err := os.MkdirAll(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("test guide"), 0600); err != nil {
		t.Fatal(err)
	}
	for i, m := range blocks[2:] {
		if bytes.HasPrefix(m[1], []byte("version: 1\n")) || bytes.HasPrefix(m[1], []byte("version: 1\r\n")) {
			pack := filepath.Join(home, "diagnostics.yaml")
			body := bytes.ReplaceAll(m[1], []byte("<审核后填写本机代码摘要>"), bytes.Repeat([]byte("a"), 64))
			if err := os.WriteFile(pack, body, 0600); err != nil {
				t.Fatal(err)
			}
			if err := config.DefaultConfig().ImportSkillPack(pack); err != nil {
				t.Errorf("pack example %d: %v", i+3, err)
			}
			continue
		}
		cfg, err := config.Parse(m[1])
		if err != nil {
			t.Errorf("example %d: %v", i+3, err)
			continue
		}
		cfg.Bots = base.Bots
		if err := cfg.ValidateForRun(); err != nil {
			t.Errorf("example %d: %v", i+3, err)
		}
	}
}
