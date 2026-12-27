package agent

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestPackUsesOriginalSkillAndPerTurnPermission(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".agents", "skills", "diagnose")
	putFixture(t, filepath.Join(dir, "SKILL.md"), "Read logs")
	code := filepath.Join(dir, "adapters", "logs", "scripts")
	helper := putFixture(t, filepath.Join(code, "helper.py"), "value = 'evidence'")
	putFixture(t, filepath.Join(code, "read.py"), `import sys, json
from helper import value
from pathlib import Path
assert sys.argv[1:5]==["--env","test1","--id","APP-7"]
assert sys.argv[5]=="--out"
out=Path(sys.argv[6])
assert not out.exists() and Path.cwd() not in out.parents
out.write_text(json.dumps({"result": value, "password":"never-echo-this"}))
Path("cache.txt").write_text(str(out))
print("summary only")
`)
	hash, err := skillCodeHash(dir)
	if err != nil {
		t.Fatal(err)
	}
	putFixture(t, filepath.Join(dir, "state", "notes.md"), "updated")
	if after, e := skillCodeHash(dir); e != nil || after != hash {
		t.Fatal("notes broke the code pin")
	}
	q := config.TrustedQuery{Skill: "diagnose", CodeSHA256: hash, Script: "adapters/logs/scripts/read.py", Description: "one page", OutputJSON: true,
		Args: []string{"--env", "{env}", "--id", "{id}"}, Params: map[string]config.QueryParam{
			"env":   {Type: "environment", Values: []string{"test1", "test2"}},
			"level": {Flag: "--level", Values: []string{"WARN", "ERROR"}},
		}}
	req := TurnRequest{TrustedGroup: true, PromptInput: PromptInput{IsGroup: true},
		ReadOnlyMCP:    map[string]config.ReadOnlyServer{"a": {Scopes: []string{"test1", "alias"}}},
		TrustedQueries: map[string]config.TrustedQuery{"log": q}}
	active := &turnResources{}
	makeTools := func() localTools {
		active.set(req)
		tools := localTools{}
		req.addTrustedQueries(tools, "", active)
		return tools
	}
	tools := makeTools()
	tool, ok := tools["query_log"]
	if !ok || !slices.Equal(tool.optional, []string{"level"}) || !slices.Equal(tool.params["env"].Values, []string{"test1"}) {
		t.Fatalf("schema %v", tools)
	}
	args := map[string]string{"env": "test1", "id": "APP-7"}
	denied := func() {
		t.Helper()
		if _, err := tool.run(t.Context(), args); !errors.Is(err, os.ErrPermission) {
			t.Errorf("missing permission check: %v", err)
		}
	}
	active.clear()
	denied()
	active.set(req)
	args["env"] = "test2"
	denied()
	args["env"] = "test1"
	req.ReadOnlyMCP = nil
	if len(makeTools()) != 0 {
		t.Error("no selected environment")
	}
	denied()
	req.ReadOnlyMCP = map[string]config.ReadOnlyServer{"a": {Scopes: []string{"test1"}}}
	active.set(req)
	if _, _, e := ResolveCommand(queryPython()); e == nil {
		out, e := tool.run(t.Context(), args)
		if e != nil || !strings.Contains(out, "evidence") || strings.Contains(out, "never-echo-this") {
			t.Fatalf("native output unavailable or leaked: %v", e)
		}
		path, e := os.ReadFile(filepath.Join(dir, "cache.txt"))
		if e != nil || len(path) == 0 {
			t.Fatal("missing cache")
		}
		if _, e = os.Stat(filepath.Dir(string(path))); !os.IsNotExist(e) {
			t.Fatal("result retained")
		}
	}
	putFixture(t, helper, "value = 'different'")
	if _, e := tool.run(t.Context(), args); !errors.Is(e, errSkillChanged) {
		t.Fatal("changed helper ran", e)
	}
	warnings := QueryWarnings(&config.Config{GroupMode: "trusted", TrustedQueries: req.TrustedQueries, ReadOnlyMCP: req.ReadOnlyMCP})
	if len(warnings) == 0 || !strings.Contains(strings.Join(warnings, " "), "版本") {
		t.Fatal("drift not reported", warnings)
	}
	q.AdminOnly = true
	req.TrustedQueries["log"] = q
	if len(makeTools()) != 0 {
		t.Fatal("admin action exposed")
	}
	cl := NewClaudeAdapter(config.ClaudeConfig{})
	fp := cl.SessionFingerprint(req)
	req.PromptInput.IsAdmin = true
	if cl.SessionFingerprint(req) == fp {
		t.Fatal("admin reuses member policy")
	}
	adminTools := makeTools()
	if len(adminTools) != 1 {
		t.Fatal("admin tool missing")
	}
	req.PromptInput.IsAdmin = false
	active.set(req)
	tool = adminTools["query_log"]
	denied()
}

func TestSkillPackRejectsSymlinkAndUntrackedBytecode(t *testing.T) {
	root := t.TempDir()
	putFixture(t, filepath.Join(root, "scripts", "a.py"), "")
	putFixture(t, filepath.Join(root, "scripts", "__pycache__", "a.pyc"), "ignored")
	if _, err := skillCodeHash(root); err != nil {
		t.Fatal(err)
	}
	t.Run("sidecar", func(t *testing.T) {
		d := t.TempDir()
		putFixture(t, filepath.Join(d, "scripts", "a.py"), "")
		putFixture(t, filepath.Join(d, "scripts", "extra.pyc"), "")
		if _, err := skillCodeHash(d); err == nil {
			t.Fatal("unverified module")
		}
	})
	other := putFixture(t, filepath.Join(t.TempDir(), "outside.py"), "")
	if err := os.Symlink(other, filepath.Join(root, "scripts", "helper.py")); err != nil {
		t.Fatal(err)
	}
	if _, err := skillCodeHash(root); err == nil {
		t.Fatal("symlinked code")
	}
}
