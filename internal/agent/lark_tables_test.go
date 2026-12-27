package agent

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestLarkTablesKeepSharedViewAndRange(t *testing.T) {
	const sheet = "https://demo.feishu.cn/sheets/FakeWorkbook9?sheet=Abc9&range=A2%3AC20"
	const base = "https://demo.larksuite.com/base/FakeBase123?table=tblWork&view=vewActive"
	const wiki = "https://demo.feishu.cn/wiki/ExampleWiki123?table=tblWork"
	a := &turnResources{}
	req := TurnRequest{TrustedGroup: true, TrustedLarkDocsAs: "bot", TrustedLarkTables: "links", PromptInput: PromptInput{IsGroup: true, Question: sheet, QuoteText: base, ContextMD: wiki}}
	a.set(req)
	good := func(kind string, v map[string]string, want ...string) {
		t.Helper()
		ref, e := a.active.Load().tables.get(kind, v["source"])
		if e != nil {
			t.Fatal(e)
		}
		args, e := ref.arguments("bot", v)
		if e != nil {
			t.Fatal(e)
		}
		for _, value := range want {
			if !slices.Contains(args, value) {
				t.Errorf("missing %q in %v", value, args)
			}
		}
	}
	good("sheets", map[string]string{"source": sheet, "range": "B5:C10"}, "+csv-get", "Abc9", "B5:C10")
	good("base", map[string]string{"source": base, "offset": "30"}, "+record-list", "tblWork", "vewActive", "30")
	for _, pair := range []struct {
		kind string
		v    map[string]string
	}{
		{"base", map[string]string{"source": strings.Split(base, "&")[0]}},
		{"base", map[string]string{"source": base, "table_id": "tblOther"}},
		{"base", map[string]string{"source": base, "offset": "--help"}},
		{"sheets", map[string]string{"source": sheet, "range": "B5:C21"}},
		{"sheets", map[string]string{"source": sheet, "sheet_id": "Invalid", "range": "B5:C10"}},
		{"sheets", map[string]string{"source": strings.Split(sheet, "?")[0], "range": "B5:C10"}},
		{"base", map[string]string{"source": sheet}}, {"sheets", map[string]string{"source": "FakeWorkbook9"}},
	} {
		ref, e := a.active.Load().tables.get(pair.kind, pair.v["source"])
		if e == nil {
			if _, e = ref.arguments("bot", pair.v); e == nil {
				t.Errorf("accepted %+v", pair)
			}
		}
	}
	ref, e := a.active.Load().tables.get("base", wiki)
	if e != nil || !ref.wiki {
		t.Fatal("missing wiki resource")
	}
	if _, e := ref.arguments("bot", map[string]string{}); e == nil {
		t.Fatal("unresolved wiki token")
	}
	for _, raw := range []string{
		`{"ok":true,"data":{"node":{"node_token":"OtherToken","obj_type":"bitable","obj_token":"FakeBase123"}}}`,
		`{"ok":true,"data":{"node":{"node_token":"ExampleWiki123","obj_type":"sheet","obj_token":"FakeBase123"}}}`,
		`{"ok":false,"data":{"node":{"node_token":"ExampleWiki123","obj_type":"bitable","obj_token":"FakeBase123"}}}`,
	} {
		if _, e := ref.resolve([]byte(raw)); e == nil {
			t.Fatal("unverified wiki target")
		}
	}
	resolved, e := ref.resolve([]byte(`{"ok":true,"data":{"node":{"node_token":"ExampleWiki123","obj_type":"bitable","obj_token":"FakeBase123"}}}`))
	if e != nil || resolved.id != "tblWork" || resolved.token != "FakeBase123" || resolved.wiki {
		t.Fatal("failed wiki resolution")
	}
	req.PromptInput = PromptInput{IsGroup: true, Question: "继续"}
	a.set(req)
	if _, err := a.active.Load().tables.get("base", base); err == nil {
		t.Fatal("table remained across turns")
	}
}

func TestLarkTableBounds(t *testing.T) {
	for _, raw := range []string{"A1:A0", "C3:A1", "A:F", "A1", "A1:B5;F5:K90", "../A1:B20", "A1:XFD123456789", "A1:Z2000", "A0:C10"} {
		if _, e := (tableRef{kind: "sheets", token: "FakeWorkbook9", id: "Abc9"}).arguments("bot", map[string]string{"range": raw}); e == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, suffix := range []string{"sheets/FakeWorkbook9?sheet=abc#x", "base/FakeBase123?view=vew123", "base/FakeBase123?table=tblA&record=recA", "sheets/FakeWorkbook9?range=A1:B2", "sheets/FakeWorkbook9?sheet=abc&sheet=xyz", "base/FakeBase123?table=tblA&filter=one", "wiki/FakeNode123"} {
		if _, _, ok := parseTableURL("https://demo.feishu.cn/" + suffix); ok {
			t.Error(suffix)
		}
	}
}

func TestLarkEmbeddedOnlyFromStructuredResponse(t *testing.T) {
	scope := newTableScope(PromptInput{}, "embedded", "bot")
	makeDoc := func(content string) []byte {
		data, _ := json.Marshal(map[string]any{"ok": true, "data": map[string]any{"document": map[string]any{
			"content": content, "reference_map": map[string]any{"bitable": map[string]any{"ref1": map[string]string{"token": "FakeBase123", "table-id": "tblWork"}}},
		}}})
		return data
	}
	raw := makeDoc(`<title>demo</title><sheet token="FakeWorkbook9" sheet-id="Abc9"/><bitable ref="ref1"/><p>https://demo.feishu.cn/base/Unlinked987</p><pre><sheet token="Ignore111" sheet-id="Ignore"/></pre><p>&lt;sheet token="FakeSheet123" sheet-id="Wrong"/&gt;</p>`)
	refs := scope.capture(raw)
	if len(refs) != 2 {
		t.Fatalf("expected two genuine embedded tables, got %d", len(refs))
	}
	for _, id := range refs {
		if strings.Contains(id, "Fake") {
			t.Fatal("raw locator returned instead of scoped handle")
		}
		if _, e := scope.get("base", id); e != nil {
			if ref, e := scope.get("sheets", id); e != nil || ref.id != "Abc9" {
				t.Fatal("bad sheet handle")
			}
		}
		if _, e := newTableScope(PromptInput{}, "embedded", "bot").get("sheets", id); e == nil {
			t.Fatal("handle reused")
		}
	}
	if _, e := scope.get("base", "FakeBase123"); e == nil {
		t.Fatal("accepted raw token")
	}
	for _, scope := range []*tableScope{newTableScope(PromptInput{}, "links", "bot"), newTableScope(PromptInput{}, "embedded", "user"), newTableScope(PromptInput{}, "", "bot")} {
		if len(scope.capture(raw)) > 0 {
			t.Fatal("implicit authority")
		}
	}
	for _, xml := range []string{`<sheet token="FakeWorkbook9" sheet-id="x">`, `<sheet token="FakeWorkbook9"/>`, `<code><sheet token="FakeWorkbook9" sheet-id="x"/></code>`, `<sheet token="FakeWorkbook9" sheet-id="x" range="A1:B10"/>`, `<bitable token="FakeBase123" table-id="tblWork" view-id="bad"/>`} {
		if len(scope.capture(makeDoc(xml))) != 0 {
			t.Errorf("unexpected permission from %s", xml)
		}
	}
}

func TestLarkTablePolicy(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.TrustedLarkTables = "embedded"
	cfg.TrustedLarkDocsAs = "user"
	if e := cfg.ValidateForRun(); e == nil || !strings.Contains(e.Error(), "trusted_lark_tables") {
		t.Fatal("implicit table access for user", e)
	}
	req := TurnRequest{TrustedGroup: true, PromptInput: PromptInput{IsGroup: true}}
	cl := NewClaudeAdapter(config.ClaudeConfig{})
	fp := cl.SessionFingerprint(req)
	req.TrustedLarkTables = "links"
	if fp == cl.SessionFingerprint(req) {
		t.Fatal("session reused across table policy")
	}
}
