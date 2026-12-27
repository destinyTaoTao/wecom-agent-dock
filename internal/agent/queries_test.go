package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestLarkDocumentCapabilityFollowsTurn(t *testing.T) {
	const doc = "https://test.feishu.cn/docx/ExampleDoc01"
	const wiki = "https://demo.larksuite.com/wiki/ExamplePage02"
	req := TurnRequest{TrustedGroup: true, TrustedLarkDocsAs: "bot", PromptInput: PromptInput{IsGroup: true, Question: "读 " + doc + "?from=test#share-abc 文档", QuoteText: wiki}}
	active := &turnResources{}
	active.set(req)
	args, e := active.docArgs("bot", map[string]string{"doc": doc + "#share-abc"})
	if e != nil || !slices.Equal(args, []string{"docs", "+fetch", "--as", "bot", "--doc", doc + "#share-abc", "--doc-format", "markdown", "--format", "json"}) {
		t.Fatal(args, e)
	}
	args, e = active.docArgs("user", map[string]string{"doc": wiki, "keyword": "订单|状态"})
	if e != nil || !slices.Equal(args[len(args)-4:], []string{"--scope", "keyword", "--keyword", "订单|状态"}) {
		t.Fatal(args, e)
	}
	for _, bad := range []string{doc, doc + "#share-other", doc + "Other", "https://test.feishu.cn.evil.invalid/docx/ExampleDoc01", "http://test.feishu.cn/docx/ExampleDoc01", "https://test.feishu.cn@evil.invalid/docx/ExampleDoc01", "https://test.feishu.cn:443/docx/ExampleDoc01", "https://test.feishu.cn/docx/../ExampleDoc01", "file:///etc/invalid", wiki + "/download", "--help"} {
		if _, e := active.docArgs("bot", map[string]string{"doc": bad}); e == nil {
			t.Errorf("accepted unrelated link %q", bad)
		}
	}
	if _, e := active.docArgs("bot", map[string]string{"doc": wiki, "keyword": "--help"}); e == nil {
		t.Error("accepted option")
	}
	active.clear()
	if _, e := active.docArgs("bot", map[string]string{"doc": wiki}); e == nil {
		t.Fatal("idle access")
	}
	req.PromptInput.QuoteText = ""
	req.PromptInput.Question = "继续"
	req.PromptInput.ContextMD = doc
	active.set(req)
	if _, e := active.docArgs("bot", map[string]string{"doc": wiki}); e == nil {
		t.Fatal("quote leaked from previous turn")
	}
	if _, e := active.docArgs("bot", map[string]string{"doc": doc}); e != nil {
		t.Fatal("group link unavailable")
	}
}

func TestTrustedQueriesUseReviewedSkillOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("EXAMPLE_SECRET", "never-inherit")
	t.Setenv("WECOM_BOT_SECRET", "never-inherit")
	dir := filepath.Join(home, ".agents", "skills", "invoices")
	putFixture(t, filepath.Join(dir, "SKILL.md"), "fixture")
	putFixture(t, filepath.Join(home, ".agents", "skills", "lark-doc", "SKILL.md"), "fixture")
	script := putFixture(t, filepath.Join(dir, "scripts", "lookup.py"), `import os,sys
assert sys.argv[1:]==["--lookup","INV-123"]
assert not os.getenv("EXAMPLE_SECRET")
assert not os.getenv("WECOM_BOT_SECRET")
if os.path.exists("cache.txt"):
    print("reused")
else:
    open("cache.txt","w").write("local-state")
print("query-ok")
print("password=fixture-value")
`)
	hidden := putFixture(t, filepath.Join(home, "unrelated.py"), "print('unexpected')")
	link := filepath.Join(dir, "scripts", "redirect.py")
	if err := os.Symlink(hidden, link); err != nil {
		t.Fatal(err)
	}
	q := config.TrustedQuery{Skill: "invoices", Script: "scripts/lookup.py", Args: []string{"--lookup", "{id}"}, Description: "Look up an invoice."}
	req := TurnRequest{TrustedGroup: true, PromptInput: PromptInput{IsGroup: true}, TrustedQueries: map[string]config.TrustedQuery{"invoice": q}, TrustedLarkDocsAs: "bot"}
	if _, _, e := ResolveCommand(queryPython()); e == nil {
		cfg := config.Config{GroupMode: "trusted", TrustedQueries: req.TrustedQueries}
		if warns := QueryWarnings(&cfg); len(warns) > 0 {
			t.Fatal(warns)
		}
		cfg.PrivilegedSkills = []string{"invoices"}
		if len(QueryWarnings(&cfg)) == 0 {
			t.Fatal("missing warning for hidden script")
		}
	}
	cl := NewClaudeAdapter(config.ClaudeConfig{})
	fp := cl.SessionFingerprint(req)
	getTools := func(r TurnRequest) localTools {
		t.Helper()
		tools := localTools{}
		a := &turnResources{}
		a.set(r)
		r.addTrustedQueries(tools, "", a)
		return tools
	}
	tools := getTools(req)
	if !slices.Equal(tools.names(), []string{"fetch_lark_doc", "query_invoice"}) {
		t.Fatalf("missing queries %v", tools.names())
	}
	req.PrivilegedSkills = []string{"invoices", "lark-doc"}
	if len(getTools(req)) != 0 {
		t.Fatal("privileged tool exposed")
	}
	req.PrivilegedSkills = nil
	req.DelegableSkills = []string{"invoices"}
	if len(getTools(req)) != 1 {
		t.Fatal("undelegated tool exposed")
	}
	req.GrantedSkills = []string{"invoices"}
	if len(getTools(req)) != 2 {
		t.Fatal("delegated tool not exposed")
	}
	req.PromptInput.IsGroup = false
	if len(getTools(req)) != 0 {
		t.Fatal("trusted group policy leaked into DM")
	}
	req.PromptInput.IsGroup = true
	req.DelegableSkills = nil
	req.GrantedSkills = nil
	req.TrustedLarkDocsAs = "user"
	if fp == cl.SessionFingerprint(req) {
		t.Fatal("reused warm policy across identity change")
	}
	argv := map[string]string{"id": "INV-123"}
	binary, args, err := skillCommand(dir, q, argv)
	if err != nil || normalizePathForCompare(args[3]) != normalizePathForCompare(script) {
		t.Fatalf("unexpected entry %v %v", args, err)
	}
	q.Script = "scripts/redirect.py"
	if _, _, err := skillCommand(dir, q, argv); err == nil {
		t.Fatal("script link followed")
	}
	tool := tools["query_invoice"]
	if _, err := tool.run(t.Context(), map[string]string{"id": "--update"}); err == nil {
		t.Fatal("option passed to lookup")
	}
	if _, _, err := ResolveCommand(binary); err != nil {
		t.Skip("Python is optional")
	}
	for i := 0; i < 2; i++ {
		out, e := tool.run(t.Context(), argv)
		if e != nil || !strings.Contains(out, "query-ok") || strings.Contains(out, "fixture-value") || i > 0 && !strings.Contains(out, "reused") {
			t.Fatalf("lookup %d: err=%v results missing or leaked", i, e)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = runLookup(ctx, [32]byte{}, "fixture", binary, dir, []string{"-c", "import time; time.sleep(15)"}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("query not canceled: %v", err)
	}
}

func TestLookupOutputRetainsBoundedBytes(t *testing.T) {
	var out lookupOutput
	raw := []byte(strings.Repeat("x", 2<<20))
	n, err := out.Write(raw)
	if n != len(raw) || err != nil || !out.over || out.buf.Len() != 1<<20 {
		t.Fatal("output was not bounded")
	}
}
