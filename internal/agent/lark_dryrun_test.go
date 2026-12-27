package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the installed command parser with a disposable, synthetic app.
// None of these checks needs a user login, an API request, or a real document.
func larkDryRun(t *testing.T, args []string) string {
	t.Helper()
	if os.Getenv("WECOM_AGENT_DOCK_LARK_DRY_RUN") != "1" {
		t.Skip("opt in to the installed lark-cli --dry-run checks")
	}
	home := t.TempDir()
	env := map[string]string{"LARK_DISABLE_UPDATE_CHECK": "1", "NO_COLOR": "1"}
	for _, key := range []string{"USERPROFILE", "HOME", "TMP", "TEMP", "APPDATA", "LOCALAPPDATA", "LARK_CLI_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		env[key] = home
	}
	for _, base := range []string{home, filepath.Join(home, ".lark-cli"), filepath.Join(home, "lark-cli")} {
		putFixture(t, filepath.Join(base, "config.json"), `{"apps":[{"appId":"cli_0000000000000000","appSecret":"synthetic","brand":"feishu"}]}`)
	}
	out, e := runBoundedLookup(t.Context(), "lark-cli", home, append(args, "--dry-run"), nil, env)
	if e != nil {
		t.Fatalf("CLI rejected %s (%v)", args[1], e)
	}
	var response struct {
		OK     bool            `json:"ok"`
		DryRun bool            `json:"dry_run"`
		Data   json.RawMessage `json:"data"`
	}
	if json.Unmarshal([]byte(out), &response) != nil || !response.OK || !response.DryRun {
		t.Fatal("missing CLI dry-run confirmation")
	}
	return strings.Join(strings.Fields(string(response.Data)), "")
}

func TestLarkCLIDocumentDryRun(t *testing.T) {
	const doc = "https://team.feishu.cn/docx/SyntheticDocument123"
	cases := []struct {
		anchor string
		input  map[string]string
		want   []string
	}{
		{"#share-Example", map[string]string{}, []string{`"read_mode":"range"`, `"start_block_id":"share-Example"`}},
		{"#BlockExample", map[string]string{}, []string{`"read_mode":"range"`, `"start_block_id":"BlockExample"`, `"end_block_id":"BlockExample"`}},
		{"", map[string]string{"scope": "outline"}, []string{`"read_mode":"outline"`, `"export_block_id":true`}},
		{"", map[string]string{"scope": "section", "start_block_id": "ExampleSection"}, []string{`"read_mode":"section"`, `"start_block_id":"ExampleSection"`}},
		{"", map[string]string{"scope": "keyword", "keyword": "test|check", "context_before": "2"}, []string{`"read_mode":"keyword"`, `"keyword":"test|check"`}},
		{"", map[string]string{"scope": "range", "start_block_id": "Start01", "end_block_id": "End02"}, []string{`"read_mode":"range"`, `"end_block_id":"End02"`}},
	}
	for _, tc := range cases {
		active := &turnResources{}
		active.set(TurnRequest{TrustedGroup: true, TrustedLarkDocsAs: "bot", PromptInput: PromptInput{IsGroup: true, Question: doc + tc.anchor}})
		tc.input["doc"] = doc + tc.anchor
		args, e := active.docArgs("bot", tc.input)
		if e != nil {
			t.Fatal(e)
		}
		raw := larkDryRun(t, args)
		for _, part := range tc.want {
			if !strings.Contains(raw, part) {
				t.Fatalf("missing dry-run selector %s", part)
			}
		}
	}
}
