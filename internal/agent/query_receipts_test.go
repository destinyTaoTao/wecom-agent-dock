package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestQueryFollowsOnlyObservedTargets(t *testing.T) {
	if _, _, err := ResolveCommand(queryPython()); err != nil {
		t.Skip("Python is optional")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".agents", "skills", "demo")
	putFixture(t, filepath.Join(dir, "SKILL.md"), "fixture")
	putFixture(t, filepath.Join(dir, "scripts", "probe.py"), `import sys
from pathlib import Path
if sys.argv[1]=="list":
    if Path("unavailable").exists():
        print('{"status":"needs_setup","error":"never-print"}')
        sys.exit(2)
    print('[{"name":"pod-abc","node":"10.1.2.3","status":"Running","ready":true},{"name":"pod-stale","node":"10.1.2.4","status":"Failed","ready":false}]')
else:
    print("read-ok")
`)
	hash, e := skillCodeHash(dir)
	if e != nil {
		t.Fatal(e)
	}
	list := config.TrustedQuery{Skill: "demo", CodeSHA256: hash, Script: "scripts/probe.py", Args: []string{"list", "{site}", "{service}"}, Description: "List pods", ReportStatus: true}
	read := config.TrustedQuery{Skill: "demo", CodeSHA256: hash, Script: "scripts/probe.py", Args: []string{"read", "{site}", "{service}", "{pod}", "{node}"}, Description: "Read logs",
		Params: map[string]config.QueryParam{
			"pod":  {Type: "name", FromResult: "pods.name"},
			"node": {Type: "private_ip", FromResult: "pods.node", Where: map[string]string{"status": "Running", "ready": "true"}},
		}}
	req := TurnRequest{TrustedGroup: true, PromptInput: PromptInput{IsGroup: true}, TrustedQueries: map[string]config.TrustedQuery{"pods": list, "logs": read}}
	active := &turnResources{}
	active.set(req)
	tools := localTools{}
	req.addTrustedQueries(tools, "", active)
	if len(tools) != 2 {
		t.Fatal(tools)
	}
	bind := map[string]string{"site": "sandbox", "service": "checkout"}
	vals := map[string]string{"site": "sandbox", "service": "checkout", "pod": "pod-abc", "node": "10.1.2.3"}
	denied := func() {
		t.Helper()
		if _, err := tools["query_logs"].run(t.Context(), vals); !errors.Is(err, errMissingReceipt) {
			t.Fatalf("unauthorized target: %v", err)
		}
	}
	denied()
	discover := func() {
		t.Helper()
		if _, err := tools["query_pods"].run(t.Context(), bind); err != nil {
			t.Fatal(err)
		}
	}
	discover()
	if out, err := tools["query_logs"].run(t.Context(), vals); err != nil || !strings.Contains(out, "read-ok") {
		t.Fatal(out, err)
	}
	for k, v := range map[string]string{"site": "other", "service": "other", "pod": "pod-stale", "node": "10.1.2.4"} {
		old := vals[k]
		vals[k] = v
		denied()
		vals[k] = old
	}
	active.set(req)
	denied()
	discover()
	file := putFixture(t, filepath.Join(dir, "unavailable"), "failure")
	if _, err := tools["query_pods"].run(t.Context(), bind); !errors.Is(err, errReportedStatus) || !strings.Contains(err.Error(), "needs_setup") || strings.Contains(err.Error(), "never-print") {
		t.Fatal(err)
	}
	denied()
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	discover()
	active.clear()
	if _, err := tools["query_logs"].run(t.Context(), vals); !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
}

func TestStaleReceiptsCannotRevive(t *testing.T) {
	r := &queryReceipts{}
	src := config.TrustedQuery{Args: []string{"{env}"}}
	queries := map[string]config.TrustedQuery{"list": src}
	q := config.TrustedQuery{Params: map[string]config.QueryParam{"pod": {FromResult: "list.name"}}}
	values := map[string]string{"env": "sandbox", "pod": "old"}
	key := receiptKey("list", src, values)
	old := r.begin(key)
	r.begin(key)(`[{"name":"new"}]`)
	old(`[{"name":"old"}]`)
	if r.require(queries, q, values) == nil {
		t.Error("older result replaced newer result")
	}
	values["pod"] = "new"
	if err := r.require(queries, q, values); err != nil {
		t.Fatal(err)
	}
	r.records[key].at = time.Now().Add(-4 * time.Minute)
	if r.require(queries, q, values) == nil {
		t.Fatal("accepted stale receipt")
	}
	for _, raw := range []string{`{"name":"new"}`, `[{"name":"new"}`, `[{"nested":{"name":"new"}}]`} {
		r.begin(key)(raw)
		if r.require(queries, q, values) == nil {
			t.Error("accepted invalid rows")
		}
	}
}
