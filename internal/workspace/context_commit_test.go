package workspace

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestPromptContextExcludesOnlyGeneratedRole(t *testing.T) {
	m := NewManager(t.TempDir(), "owner")
	spec := ContextTemplateSpec{
		Projects:  []ProjectSummary{{Alias: "orders", Branch: "main"}},
		Iteration: "v2\n联调", EnvNote: "SIT6",
		Background: "流程文档示例\n- 默认视角：测试（qa）\n请保留这行。",
	}
	want := strings.TrimSpace(m.RenderContextTemplate(spec))
	for _, role := range []string{"qa", "dev", "pm"} {
		spec.Role = role
		raw := strings.TrimSpace(m.RenderContextTemplate(spec))
		hash, err := m.WriteContext("chat", raw)
		if err != nil {
			t.Fatal(err)
		}
		bundle := m.ReadContextBundle("chat")
		if got := bundle.PromptContext(); got != want {
			t.Errorf("%s: stale role or damaged custom notes in prompt:\n%s", role, got)
		}
		if bundle.Hash != hash || m.ReadContext("chat") != raw || bundle.ContextMD != raw {
			t.Fatal("preparing a model prompt changed stored context or its hash")
		}
	}
}

func TestPromptContextHistoricalTemplateAndManualNotes(t *testing.T) {
	const heading = "# 群背景\r\n"
	const roleLine = "- 默认视角：研发（dev）\r\n"
	const docs = "- 群内资料：需求/接口文档见 `docs/`，历史高频结论见 `FAQ.md`\r\n"
	const extra = "\r\n# 业务与联调说明\r\n" + roleLine + docs
	legacy := ContextBundle{ContextMD: heading + roleLine + docs + extra}
	if legacy.PromptContext() != heading+docs+extra {
		t.Fatal("historical generated header or custom CRLF body not preserved")
	}
	for _, text := range []string{
		"", roleLine, roleLine + docs, heading + roleLine + "自定义说明",
		heading + "自定义字段\r\n" + roleLine + docs,
		heading + "- 默认视角：值班同学\r\n" + docs,
		heading + docs + extra,
	} {
		if got := (ContextBundle{ContextMD: text}).PromptContext(); got != text {
			t.Errorf("manual note changed: %q", got)
		}
	}
}

func TestContextDetailsSurviveChangedContactAndLegacyEnvNote(t *testing.T) {
	m := NewManager(t.TempDir(), "old")
	const doc = "https://demo.feishu.cn/docx/ExampleDoc01"
	text := m.RenderContextTemplate(ContextTemplateSpec{Iteration: "R7", EnvNote: "SIT3 退款联调说明", Requirements: "检查到账\n核对金额", Documents: []string{doc}, Background: "检查重复提交", Role: "qa"}) + "\n补充"
	n := NewManager(t.TempDir(), "new")
	got := n.ContextDetails(text)
	if got.Iteration != "R7" || got.EnvNote != "SIT3" || got.Requirements != "检查到账\n核对金额" || len(got.Documents) != 1 || got.Documents[0] != doc || got.Background != "退款联调说明\n检查重复提交\n补充" {
		t.Fatalf("lost structured notes: %+v", got)
	}
	display := CurrentContext(text, []ProjectSummary{{Alias: "order", Branch: "main"}}, "sit8", "pm")
	if strings.Contains(display, "SIT3") || strings.Contains(display, "测试（qa）") || !strings.Contains(display, "退款联调说明") || !strings.Contains(display, "SIT8") || !strings.Contains(display, "main") {
		t.Fatal(display)
	}
}

func TestCommitContextRestoresFileOnSaveFailure(t *testing.T) {
	m := NewManager(t.TempDir(), "owner")
	fail := errors.New("database failed")
	save := func(string) error { return fail }
	path := m.ContextFile("chat")
	if err := m.CommitContext("chat", "first", save); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("failed init left a new context")
	}
	const original = "  original\r\n\r\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.CommitContext("chat", "new", save); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != original {
		t.Fatal("previous context not restored exactly")
	}
	err := m.CommitContext("chat", "new", func(string) error {
		if e := os.WriteFile(path, []byte("manual"), 0600); e != nil {
			t.Fatal(e)
		}
		return fail
	})
	if !errors.Is(err, fail) || m.ReadContext("chat") != "manual" {
		t.Fatal("manual edit overwritten")
	}
}
