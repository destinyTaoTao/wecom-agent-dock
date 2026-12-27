package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

// The fixture deliberately checks the same skill-relative target and CAS
// convention as a native knowledge_store.py. It cannot accept a path from chat.
const fixtureStore = `import hashlib,sys
from pathlib import Path
root=Path(__file__).resolve().parents[1]
target=Path(sys.argv[1])
assert target.resolve()==root / "state" / "journal.md"
assert sys.argv[3]=="--expected-sha"
assert sys.argv[4]==(hashlib.sha256(target.read_bytes()).hexdigest() if target.is_file() else "missing")
target.parent.mkdir(exist_ok=True)
target.write_bytes(Path(sys.argv[2]).read_bytes())
print("ok")
`

func TestSkillJournalUsesOnlyCurrentEvidence(t *testing.T) {
	if _, _, e := ResolveCommand(queryPython()); e != nil {
		t.Skip("Python is optional")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".agents", "skills", "probe")
	putFixture(t, filepath.Join(dir, "SKILL.md"), "guide")
	putFixture(t, filepath.Join(dir, "scripts", "check.py"), "print('should-not-persist-raw')")
	putFixture(t, filepath.Join(dir, "scripts", "knowledge_store.py"), fixtureStore)
	personal := putFixture(t, filepath.Join(dir, "state", "journal.md"), "personal")
	hash, err := skillCodeHash(dir)
	if err != nil {
		t.Fatal(err)
	}
	q := config.TrustedQuery{Skill: "probe", CodeSHA256: hash, Script: "scripts/check.py", Journal: "state/journal.md",
		Description: "test", Args: []string{"--env", "{env}"}, Params: map[string]config.QueryParam{"env": {Type: "environment", Values: []string{"test1", "test2"}}}}
	req := TurnRequest{SessionKey: "group:user:codex", GroupDir: filepath.Join(home, "data", "groups", "demo"), TrustedGroup: true, PromptInput: PromptInput{IsGroup: true}, TrustedQueries: map[string]config.TrustedQuery{"log": q}, ReadOnlyMCP: map[string]config.ReadOnlyServer{"fixture": {Scopes: []string{"test1"}}}}
	active := &turnResources{}
	makeTools := func() localTools {
		active.set(req)
		tools := localTools{}
		req.addTrustedQueries(tools, "", active)
		return tools
	}
	tools := makeTools()
	record := tools["record_skill_note"]
	if record.run == nil || record.schema("record_skill_note")["annotations"].(map[string]bool)["readOnlyHint"] {
		t.Fatal("journal missing or marked as read only")
	}
	input := map[string]string{"action": "query_log", "condition": "下单超时", "observation": "等待队列积压", "next_check": "核对消费延迟"}
	read := func(want string) {
		t.Helper()
		out, e := tools["read_skill_notes"].run(t.Context(), map[string]string{"action": "query_log"})
		if e != nil || !strings.Contains(out, want) || strings.Contains(out, "should-not-persist-raw") || strings.Contains(out, "personal") {
			t.Fatalf("unexpected journal: %q, %v", out, e)
		}
	}
	write := func(ok bool) {
		t.Helper()
		out, e := record.run(t.Context(), input)
		if (e == nil) != ok || ok && !strings.Contains(out, "已保存") {
			t.Fatal(ok, out, e)
		}
	}
	read("暂无")
	write(false)
	probe := func() {
		t.Helper()
		if _, e := tools["query_log"].run(t.Context(), map[string]string{"env": "test1"}); e != nil {
			t.Fatal(e)
		}
	}
	probe()
	original := input["observation"]
	for _, bad := range []string{"password=never-store", "https://example.invalid/private", "私人电话 13812345678", "line\nbreak", strings.Repeat("a", 800)} {
		input["observation"] = bad
		write(false)
	}
	input["observation"] = original
	write(true)
	write(false)
	read(original)
	probe()
	input["observation"] = "另一个可复用线索"
	write(true)
	read(original)
	read(input["observation"])
	tools = makeTools()
	record = tools["record_skill_note"]
	write(false)
	read(original)
	req.SessionKey = "group:other:codex"
	tools = makeTools()
	read("暂无")
	req.SessionKey = "group:user:codex"
	req.ReadOnlyMCP["fixture"] = config.ReadOnlyServer{Scopes: []string{"test2"}}
	tools = makeTools()
	read("暂无")
	req.ReadOnlyMCP["fixture"] = config.ReadOnlyServer{Scopes: []string{"test1"}}
	tools = makeTools()
	read(original)
	if data, e := os.ReadFile(personal); e != nil || string(data) != "personal" {
		t.Fatal("personal journal changed")
	}
	probe()
	putFixture(t, filepath.Join(dir, "scripts", "knowledge_store.py"), "raise SystemExit()")
	if _, e := tools["record_skill_note"].run(t.Context(), input); !errors.Is(e, errSkillChanged) {
		t.Fatal("unverified journal writer", e)
	}
	active.clear()
	if _, e := tools["read_skill_notes"].run(t.Context(), map[string]string{"action": "query_log"}); e == nil {
		t.Fatal("read after turn")
	}
}

func TestJournalProofIsBounded(t *testing.T) {
	var proof journalProofs
	for _, raw := range []string{"", `{"status":"failed"}`, `{"ok":false}`, `{"executed":false}`, `{"isError":true}`, `{"error":"no data source"}`, strings.Repeat("x", maxListingBytes+1)} {
		proof.begin("action").observe(raw)
		if proof.take("action") != "" {
			t.Error("unusable evidence")
		}
	}
	for i := 0; i < 4; i++ {
		proof.begin("action").observe("evidence")
		if got := proof.take("action"); (got != "") != (i < 3) {
			t.Fatal("unexpected quota", i)
		}
	}
}

func TestLateScriptJournalCannotReplaceNewerEvidence(t *testing.T) {
	var proofs journalProofs
	older := proofs.begin("query_log")
	now := proofs.begin("query_log")
	now.observe("current")
	older.observe("outdated")
	var expected journalProofs
	expected.begin("query_log").observe("current")
	if got := proofs.take("query_log"); got == "" || got != expected.take("query_log") {
		t.Error("older result used")
	}
	older.observe("outdated")
	if proofs.take("query_log") != "" {
		t.Error("reused consumed evidence")
	}
}

func TestJournalEvidenceDistinguishesCompleteAndPartialLookups(t *testing.T) {
	for _, tc := range []struct {
		raw    string
		usable bool
	}{
		{`{"status":"records_received","count":2}`, true},
		{`{"status":"records_received","count":0}`, false},
		{`{"status":"trace_received","rows":2,"completeState":"COMPLETE","gaps":[]}`, true},
		{`{"status":"trace_received","rows":2,"completeState":"INCOMPLETE"}`, false},
		{`{"status":"trace_received","rows":2,"completeState":"COMPLETE","gaps":["unknown mapping"]}`, false},
		{`{"status":"trace_received","rows":2}`, false},
		{`{"status":"trace_not_found","rows":0}`, false},
		{`{"status":"ok","error":"raw failure"}`, false},
		{`{"status":"ok","executed":"no"}`, false},
	} {
		var proof journalProofs
		proof.begin("lookup").observe(tc.raw)
		if got := proof.take("lookup") != ""; got != tc.usable {
			t.Errorf("evidence %s usable=%v", tc.raw, got)
		}
	}
	for _, status := range []string{"trace_received", "trace_not_found"} {
		err := incompleteQueryStatus([]byte(`{"status":"` + status + `","data":"secret payload","gaps":["untrusted gap"]}`))
		if !errors.Is(err, errReportedStatus) || strings.Contains(err.Error(), "payload") || strings.Contains(err.Error(), "untrusted") || !strings.Contains(err.Error(), status) {
			t.Errorf("unclassified or unsafe lookup status %v", err)
		}
	}
}
