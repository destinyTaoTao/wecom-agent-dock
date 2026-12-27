package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const samplePack = `version: 1
skills:
  diagnose:
    journal: state/learning/notes.md
    code_sha256: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    actions:
      logs:
        description: Read one page
        script: adapters/logs/scripts/read.py
        args: ["--env", "{env}", "-k", "logs {pod} --tail=120", "--json"]
        params:
          env: {type: environment, values: [test1, test2]}
          pod: {type: name}
          level: {flag: --level, values: [WARN, ERROR]}
      detail:
        description: Read trace details
        script: scripts/lookup.py
        args: ["--trace", "{trace}", "--at", "{at}"]
        params:
          trace: {type: trace}
          at: {type: milliseconds}
        admin_only: true
`

func TestSkillPackImport(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "bot.yaml")
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("bot.yaml", "trusted_skill_packs: [actions.yaml]\n")
	write("actions.yaml", samplePack)
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	q := c.TrustedQueries["logs"]
	if len(c.TrustedQueries) != 2 || q.Journal != "state/learning/notes.md" || q.Skill != "diagnose" || !c.TrustedQueries["detail"].AdminOnly || q.CodeSHA256 != strings.Repeat("a", 64) {
		t.Fatal("incomplete pack")
	}
	in := map[string]string{"env": "test1", "pod": "app-01"}
	for _, level := range []string{"", "WARN"} {
		want := []string{"--env", "test1", "-k", "logs app-01 --tail=120", "--json"}
		if level != "" {
			in["level"] = level
			want = append(want, "--level", level)
		}
		args, e := q.Arguments(in)
		if e != nil || !slices.Equal(args, want) {
			t.Fatal(args, e)
		}
	}
	for _, values := range []map[string]string{
		{"env": "test3", "pod": "app"}, {"env": "test1", "pod": "app --all"}, {"env": "test1", "pod": "$(run)"},
		{"env": "test1", "pod": ".."}, {"env": "test1", "pod": "app", "level": "--help"}, {"env": "test1", "pod": "app", "command": "list"},
		{"env": "test1", "level": "WARN"}, {"pod": "app"},
	} {
		if _, e := q.Arguments(values); e == nil {
			t.Errorf("accepted %+v", values)
		}
	}
	for _, tc := range []struct {
		trace, at string
		ok        bool
	}{
		{"app-01^123^4", "1700000000000", true}, {"app x", "1700000000000", false}, {"abc", "1", false}, {"abc", "-1000000000000", false},
	} {
		if _, e := c.TrustedQueries["detail"].Arguments(map[string]string{"trace": tc.trace, "at": tc.at}); (e == nil) != tc.ok {
			t.Errorf("trace %v: %v", tc, e)
		}
	}
	for _, s := range []string{
		samplePack + "\n---\nversion: 1", strings.Replace(samplePack, "version: 1", "version: 2", 1),
		strings.Replace(samplePack, "state/learning/notes.md", "../SKILL.md", 1),
		strings.Replace(samplePack, "state/learning/notes.md", "scripts/notes.py", 1),
		strings.Replace(samplePack, "state/learning/notes.md", "state/../sample.md", 1),
		strings.Replace(samplePack, "code_sha256", "unknown", 1), strings.Replace(samplePack, "aaaa", "xx", 1),
		strings.Replace(samplePack, "--level", "-x; --next", 1), strings.Replace(samplePack, "type: name", "type: trace", 1),
		strings.Replace(samplePack, "adapters/logs", "adapters/..", 1), strings.Replace(samplePack, "values: [test1, test2]", "values: []", 1),
		strings.Replace(samplePack, "pod:", "oops:", 1), strings.Replace(samplePack, "env: {type", "env: {oops", 1),
		strings.Replace(samplePack, "logs:", "execute_sql:", 1), strings.Replace(samplePack, "logs:", "delete_log:", 1),
	} {
		write("actions.yaml", s)
		if _, e := Load(path); e == nil {
			t.Errorf("accepted bad pack: %s", s)
		}
	}
	write("actions.yaml", samplePack)
	for _, line := range []string{
		"trusted_skill_packs: [actions.yaml, actions.yaml]",
		"trusted_skill_packs: [missing.yaml]",
		"trusted_skill_packs: [actions.yaml]\nprivileged_skills: [diagnose]",
		"trusted_skill_packs: [actions.yaml]\ntrusted_queries: {logs: {skill: demo, script: scripts/read.py, description: Test}}",
	} {
		write("bot.yaml", line)
		if _, e := Load(path); e == nil {
			t.Errorf("accepted import %s", line)
		}
	}
}

func TestPackRequiresBoundSource(t *testing.T) {
	q := TrustedQuery{Skill: "demo", Script: "scripts/read.py", Description: "Read", CodeSHA256: strings.Repeat("a", 64), Args: []string{"--env", "{env}", "--host", "{target}"}, Params: map[string]QueryParam{"target": {Type: "private_ip", FromResult: "list.node"}}}
	src := q
	src.Args = []string{"--env", "{env}"}
	src.Params = nil
	cfg := Config{TrustedQueries: map[string]TrustedQuery{"logs": q, "list": src}}
	if e := cfg.validateTrustedQueries(); e != nil {
		t.Fatal(e)
	}
	for _, v := range []string{"127.0.0.1", "0.0.0.0", "::1", "host", "10.1.2.3:22", "169.254.0.1", "203.0.113.1", "10.1.2.3 --flag"} {
		if _, e := q.Arguments(map[string]string{"env": "test", "target": v}); e == nil {
			t.Errorf("accepted invalid target %s", v)
		}
	}
	for _, modify := range []func(*TrustedQuery){
		func(p *TrustedQuery) { p.AdminOnly = true },
		func(p *TrustedQuery) { p.Skill = "other" },
		func(p *TrustedQuery) { p.CodeSHA256 = strings.Repeat("b", 64) },
		func(p *TrustedQuery) { p.Args = []string{"{env}", "{service}"} },
		func(p *TrustedQuery) { p.Args = nil },
		func(p *TrustedQuery) { p.Params = map[string]QueryParam{"env": {FromResult: "list.name"}} },
	} {
		other := src
		modify(&other)
		cfg.TrustedQueries["list"] = other
		if cfg.validateTrustedQueries() == nil {
			t.Fatal("accepted invalid discovery source")
		}
	}
	delete(cfg.TrustedQueries, "list")
	if cfg.validateTrustedQueries() == nil {
		t.Fatal("missing list")
	}
	for _, p := range []QueryParam{{Type: "private_ip"}, {FromResult: "not-a-query"}, {FromResult: "list.name", Flag: "--target"}, {Where: map[string]string{"status": "ok"}}} {
		q.Params["target"] = p
		if q.Validate() == nil {
			t.Fatal("accepted invalid parameter", p)
		}
	}
}

func TestMCPSourceDoesNotGrantQueries(t *testing.T) {
	q := TrustedQuery{Skill: "guide", MCPSource: "data-one", Journal: "state/table-map.md", CodeSHA256: strings.Repeat("a", 64)}
	c := Config{TrustedQueries: map[string]TrustedQuery{"tables": q}}
	if err := c.validateTrustedQueries(); err != nil {
		t.Fatal(err)
	}
	if len(c.ReadOnlyMCP) != 0 {
		t.Fatal("journal granted MCP")
	}
	if _, e := q.Arguments(nil); e == nil {
		t.Fatal("MCP binding became executable")
	}
	for _, change := range []func(*TrustedQuery){
		func(q *TrustedQuery) { q.Script = "scripts/do.py" },
		func(q *TrustedQuery) { q.Args = []string{"test"} },
		func(q *TrustedQuery) { q.Journal = "" },
		func(q *TrustedQuery) { q.MCPSource = "dock_read" },
		func(q *TrustedQuery) { q.MCPSource = "*" },
		func(q *TrustedQuery) { q.CodeSHA256 = "" },
	} {
		other := q
		change(&other)
		if other.Validate() == nil {
			t.Error("accepted invalid MCP binding")
		}
	}
	c.TrustedQueries["second"] = q
	if c.validateTrustedQueries() == nil {
		t.Fatal("duplicate binding accepted")
	}
}

func TestPackBindsSiteIDsToTheEnvironment(t *testing.T) {
	q := TrustedQuery{Skill: "demo", Description: "List versions", Script: "scripts/read.py", CodeSHA256: strings.Repeat("a", 64), Args: []string{"--env", "{env}", "--env-id", "{env.id}"}, Params: map[string]QueryParam{}}
	raw := "type: environment\nvalues: [blue, green]\nids: {blue: '9', green: '14'}\n"
	var p QueryParam
	if e := yaml.Unmarshal([]byte(raw), &p); e != nil {
		t.Fatal(e)
	}
	q.Params["env"] = p
	for site, id := range map[string]string{"blue": "9", "green": "14"} {
		args, e := q.Arguments(map[string]string{"env": site})
		if e != nil || !slices.Equal(q.Fields(), []string{"env"}) || !slices.Equal(args, []string{"--env", site, "--env-id", id}) {
			t.Fatal(args, e)
		}
	}
	for _, input := range []map[string]string{{"env": "blue", "env.id": "14"}, {"env": "green", "env_id": "9"}, {"env": "red"}, {}} {
		if _, e := q.Arguments(input); e == nil {
			t.Errorf("accepted %v", input)
		}
	}
	for _, bad := range []string{"{blue: '9'}", "{blue: '9', green: '--help'}", "{blue: '9', green: ''}", "{blue: '9', red: '14'}", "{blue: '9', green: '14', red: '29'}", "{}"} {
		var param QueryParam
		if e := yaml.Unmarshal([]byte("type: environment\nvalues: [blue, green]\nids: "+bad+"\n"), &param); e != nil {
			t.Fatal(e)
		}
		q.Params["env"] = param
		if q.Validate() == nil {
			t.Errorf("accepted invalid mapping %s", bad)
		}
	}
	q.Params["env"] = p
	for _, bad := range []string{"embed {env.id}", "{env.id.id}", "{value.id}", "{env}"} {
		q.Args[3] = bad
		if q.Validate() == nil {
			t.Errorf("accepted invalid template %s", bad)
		}
	}
	q.Args[3] = "{env.id}"
	p.Type = "name"
	q.Params["env"] = p
	if q.Validate() == nil {
		t.Fatal("non-environment parameter used a mapping")
	}
}
