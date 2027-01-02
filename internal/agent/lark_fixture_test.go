package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const fixtureDocument = "https://demo.feishu.cn/docx/SyntheticPage123"

// When invoked via the synthetic executable, never fall back to a real CLI.
func TestMain(m *testing.M) {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "native-fixture" {
		os.Exit(fakeNativeCLI(os.Args[1:]))
	}
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "draft-fixture" {
		os.Exit(fakeDraftCLI(os.Args[1:]))
	}
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "lark-cli" {
		os.Exit(fakeLark(os.Args[1:]))
	}
	os.Exit(m.Run())
}
func fakeLark(args []string) int {
	flag := func(name string) string {
		i := slices.Index(args, name)
		if i < 0 || i+1 >= len(args) {
			return ""
		}
		return args[i+1]
	}
	if len(args) < 2 || flag("--as") != "bot" || flag("--format") != "json" {
		return 2
	}
	switch args[1] {
	case "+fetch":
		if flag("--doc") != fixtureDocument || flag("--doc-format") != "xml" {
			return 2
		}
		if flag("--keyword") == "restricted" {
			fmt.Fprintln(os.Stderr, `{"ok":false,"error":{"type":"permission","message":"never return this"}}`)
			return 4
		}
		fmt.Println(`{"ok":true,"data":{"document":{"content":"<title>INDIGO</title><sheet token=\"FakeWorkbook9\" sheet-id=\"Abc9\"/>","revision_id":7}}}`)
	case "+csv-get":
		if flag("--spreadsheet-token") != "FakeWorkbook9" || flag("--sheet-id") != "Abc9" || flag("--range") != "A1:B2" {
			return 2
		}
		fmt.Println(`{"ok":true,"data":{"csv":"AQUA","has_more":false}}`)
	case "spaces":
		if len(args) < 3 || args[2] != "get_node" || flag("--params") != `{"token":"WikiExample"}` {
			return 2
		}
		fmt.Println(`{"code":0,"data":{"node":{"node_token":"WikiExample","obj_type":"bitable","obj_token":"FakeBase123"}}}`)
	case "+record-list":
		if flag("--base-token") != "FakeBase123" || flag("--table-id") != "tblWork" || flag("--view-id") != "vewActive" {
			return 2
		}
		fmt.Println(`{"ok":true,"data":{"items":[{"marker":"SAFFRON"}]}}`)
	default:
		return 2
	}
	return 0
}

func installLarkFixture(t *testing.T, home string) {
	t.Helper()
	for _, name := range []string{"lark-doc", "lark-wiki", "lark-base", "lark-sheets"} {
		putFixture(t, filepath.Join(home, ".agents", "skills", name, "SKILL.md"), "---\nname: "+name+"\ndescription: Synthetic read-only document fixture for the integration test.\n---\nUse the corresponding dock_read tool. Never use a shell.")
	}
	bin := filepath.Join(home, "fixture-bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(bin, "lark-cli")
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	if err := os.Symlink(exe, path); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	found, prefix, err := ResolveCommand("lark-cli")
	if err != nil || !strings.EqualFold(path, found) || len(prefix) > 0 {
		t.Fatal("refusing to run without the synthetic Lark CLI")
	}
}

func TestTableToolsEndToEnd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	installLarkFixture(t, home)
	const wiki = "https://team.feishu.cn/wiki/WikiExample?table=tblWork&view=vewActive"
	req := TurnRequest{TrustedGroup: true, TrustedLarkDocsAs: "bot", TrustedLarkTables: "embedded", PromptInput: PromptInput{IsGroup: true, Question: fixtureDocument + " " + wiki}}
	active := &turnResources{}
	toolsFor := func(r TurnRequest) localTools {
		active.set(r)
		tools := localTools{}
		r.addTrustedQueries(tools, "", active)
		return tools
	}
	tools := toolsFor(req)
	if len(tools) != 3 {
		t.Fatal("unexpected tools", tools.names())
	}
	out, err := tools["fetch_lark_doc"].run(t.Context(), map[string]string{"doc": fixtureDocument})
	_, handle, ok := strings.Cut(out, "read_lark_sheet source=")
	if err != nil || !ok || !strings.Contains(out, "INDIGO") {
		t.Fatal("missing doc or link", err)
	}
	values := map[string]string{"source": handle, "range": "A1:B2"}
	if text, err := tools["read_lark_sheet"].run(t.Context(), values); err != nil || !strings.Contains(text, "AQUA") {
		t.Fatal("wrong sheet", err)
	}
	if text, err := tools["read_lark_base"].run(t.Context(), map[string]string{"source": wiki}); err != nil || !strings.Contains(text, "SAFFRON") {
		t.Fatal("wrong view", err)
	}
	if text, err := tools["fetch_lark_doc"].run(t.Context(), map[string]string{"doc": fixtureDocument, "keyword": "restricted"}); !errors.Is(err, errLarkAccess) || text != "" {
		t.Fatal("unclassified failure or raw error disclosed", err)
	}
	active.set(req)
	if _, err := tools["read_lark_sheet"].run(t.Context(), values); !errors.Is(err, os.ErrPermission) {
		t.Fatal("stale handle accepted")
	}
	req.PrivilegedSkills = []string{"lark-sheets"}
	if _, ok := toolsFor(req)["read_lark_sheet"]; ok {
		t.Fatal("excluded skill exposed")
	}
	req.PromptInput.IsGroup = false
	if len(toolsFor(req)) != 0 {
		t.Fatal("group policy crossed to DM")
	}
	req.PromptInput.IsGroup = true
	req.TrustedLarkTables = ""
	if !slices.Equal(toolsFor(req).names(), []string{"fetch_lark_doc"}) {
		t.Fatal("table support enabled implicitly")
	}
}
