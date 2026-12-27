package bot

import (
	"strings"
	"testing"
)

func TestGroupEngineEffortAndReset(t *testing.T) {
	b, codex, tr := fixture(t)
	claude := &fakeAdapter{name: "claude", nativeSys: true}
	b.engine.Register(claude)
	dispatch(b, tr, "1", "owner", "/init\n背景：结算排查\n引擎：codex default medium")
	dispatch(b, tr, "2", "dev", "查询代码")
	if len(codex.calls) != 1 || codex.calls[0].Effort != "medium" || codex.calls[0].Model != "gpt-6.2-sol" {
		t.Fatal("structured initialization did not reach the adapter")
	}
	before, err := b.store.GetGroup("g")
	if err != nil || before == nil {
		t.Fatalf("group: %v", err)
	}
	for i, arg := range []string{"/agent codex --help", "/agent claude test unknown", "/agent codex default high extra", "/agent opencode default high", "/agent default bad", "/agent codex default medium", "/init\n引擎：claude default unsupported"} {
		dispatch(b, tr, "bad-"+string(rune('a'+i)), "owner", arg)
	}
	dispatch(b, tr, "3", "dev", "/agent claude")
	after, _ := b.store.GetGroup("g")
	if after.Epoch != before.Epoch || after.Agent != "codex" || after.Effort != "medium" {
		t.Fatal("invalid, unprivileged or redundant command changed the group")
	}
	dispatch(b, tr, "4", "owner", "/claude sonnet[1m] max")
	dispatch(b, tr, "5", "dev", "查日志")
	if len(claude.calls) != 1 || claude.calls[0].ThreadID != "" || claude.calls[0].Model != "sonnet[1m]" || claude.calls[0].Effort != "max" {
		t.Fatal("switched engine did not receive independent model and effort")
	}
	dispatch(b, tr, "6", "dev", "/status")
	if !strings.Contains(tr.latest(), "sonnet[1m] · max") {
		t.Fatal(tr.latest())
	}
	groups, err := b.store.ListGroups()
	if err != nil || len(groups) != 1 || groups[0].Effort != "max" {
		t.Fatalf("list: %v", err)
	}
	dispatch(b, tr, "7", "owner", "/agent codex default medium")
	dispatch(b, tr, "8", "dev", "继续分析")
	if len(codex.calls) != 2 || codex.calls[1].ThreadID != "codex-thread-1" {
		t.Fatal("previous compatible thread was lost")
	}
	dispatch(b, tr, "9", "owner", "/agent default")
	dispatch(b, tr, "10", "dev", "查询项目实现")
	if len(codex.calls) != 3 || codex.calls[2].ThreadID != "" || codex.calls[2].Effort != "high" {
		t.Fatal("reset must start a clean thread on model or effort change")
	}
}
