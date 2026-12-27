package agent

import (
	"slices"
	"strings"
	"testing"
)

func TestLarkURLNeverWidensInvalidOrPartialShares(t *testing.T) {
	const doc = "https://team.feishu.cn/docx/SyntheticDoc9"
	for _, text := range []string{
		doc + "/download", doc + "%2Fdownload", doc + "?blockId=Example9", doc + "?from=chat&range=A1", doc + "#bad/part", doc + "#share-", doc + "#bad#other", doc + "#%20", doc + "#",
		doc + "?from=x;range=y", "https://untrusted.invalid/" + doc, "https://demo.feishu.cn@untrusted.invalid/" + doc,
	} {
		if got := turnDocuments(PromptInput{Question: text}); len(got) != 0 {
			t.Errorf("accepted %q as %v", text, got)
		}
	}
	for _, text := range []string{"读这个[" + doc + "](" + doc + ")。", "<" + doc + ">", doc + "?from=chat，帮看看", "请看 " + doc + "。"} {
		if got := turnDocuments(PromptInput{Question: text}); !got[doc] {
			t.Errorf("ordinary link missed %s", text)
		}
	}
	a := &turnResources{}
	a.set(TurnRequest{TrustedGroup: true, TrustedLarkDocsAs: "bot", PromptInput: PromptInput{IsGroup: true, Question: doc + "#BlockXYZ"}})
	args, err := a.docArgs("bot", map[string]string{"doc": doc + "#BlockXYZ"})
	if err != nil || !strings.Contains(strings.Join(args, " "), "--scope range --start-block-id BlockXYZ --end-block-id BlockXYZ") {
		t.Fatal("block link must not read a whole document", args, err)
	}
	for _, vals := range []map[string]string{{"doc": doc}, {"doc": doc + "#BlockXYZ", "scope": "full"}, {"doc": doc + "#BlockXYZ", "scope": "section", "start_block_id": "BlockXYZ"}, {"doc": doc + "#BlockXYZ", "context_after": "1"}} {
		if _, e := a.docArgs("bot", vals); e == nil {
			t.Errorf("widened anchor: %v", vals)
		}
	}
}

func TestLarkNativeScopes(t *testing.T) {
	const doc = "https://team.feishu.cn/wiki/TestPage9"
	a := &turnResources{}
	a.set(TurnRequest{TrustedGroup: true, TrustedLarkDocsAs: "bot", PromptInput: PromptInput{IsGroup: true, ContextMD: doc}})
	cases := []struct {
		input  map[string]string
		wanted string
	}{
		{map[string]string{"scope": "outline"}, "--scope outline --max-depth 3"},
		{map[string]string{"scope": "outline", "max_depth": "5"}, "--scope outline --max-depth 5"},
		{map[string]string{"scope": "section", "start_block_id": "Example"}, "--scope section --start-block-id Example"},
		{map[string]string{"scope": "range", "start_block_id": "Example", "end_block_id": "-1"}, "--scope range --start-block-id Example --end-block-id -1"},
		{map[string]string{"scope": "keyword", "keyword": "订单|发票", "context_before": "2", "context_after": "3"}, "--scope keyword --keyword 订单|发票 --context-before 2 --context-after 3"},
		{map[string]string{"scope": "full"}, "--doc-format xml --detail with-ids"},
	}
	for _, tc := range cases {
		tc.input["doc"] = doc
		args, err := a.docArgs("bot", tc.input)
		if err != nil || !strings.Contains(strings.Join(args, " "), tc.wanted) || !slices.Contains(args, "with-ids") {
			t.Fatalf("bad args %v (%v)", args, err)
		}
	}
	for _, bad := range []map[string]string{
		{"scope": "unknown"}, {"scope": "range", "end_block_id": "-1"}, {"scope": "section"}, {"scope": "section", "start_block_id": "--help"},
		{"scope": "outline", "keyword": "private"}, {"scope": "outline", "max_depth": "9999"}, {"scope": "keyword", "keyword": "-x"}, {"scope": "keyword"},
		{"keyword": "ok", "context_after": "-1"}, {"keyword": "ok", "context_after": "11"}, {"scope": "range", "start_block_id": "a", "end_block_id": "other/dir"},
		{"scope": "full", "context_before": "2"}, {"scope": "keyword", "keyword": "a", "start_block_id": "other"},
	} {
		bad["doc"] = doc
		if _, err := a.docArgs("bot", bad); err == nil {
			t.Errorf("bad scope accepted: %v", bad)
		}
	}
}

func TestLarkFailureWithCLIWarnings(t *testing.T) {
	for raw, want := range map[string]error{
		"warning from wrapper\n" + `{"ok":false,"error":{"type":"permission","message":"do not echo"}}` + "\n": errLarkAccess,
		`{"error":{"type":"authentication","subtype":"token_expired"}}` + "\r\nextra diagnostics":              errLarkLogin,
		"{\n  \"error\": {\"type\":\"rate_limit\"}\n}":                                                         errLarkBusy,
		`{"ok":true,"error":{"type":"permission"}}`:                                                            errQueryUnavailable,
		`{"ok":false,"error":{"message":"token_expired do not echo"}}`:                                         errQueryUnavailable,
		`warning: {"error":{"type":"permission"}}`:                                                             errQueryUnavailable,
		`{"ok":false,"error":{"type":"other"}}`:                                                                errQueryUnavailable,
	} {
		if got := larkFailure(nil, []byte(raw)); got != want {
			t.Errorf("got %v, want %v", got, want)
		}
	}
}
