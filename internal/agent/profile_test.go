package agent

import (
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestPerTurnEffortReachesBothCLIs(t *testing.T) {
	cfg := config.DefaultConfig().Agents
	cfg.Claude.Effort = "high"
	cx := NewCodexAdapter(cfg.Codex)
	cl := NewClaudeAdapter(cfg.Claude)
	for _, thread := range []string{"", "resumed"} {
		r := TurnRequest{Model: "selected", Effort: "medium", ThreadID: thread, PromptInput: PromptInput{IsAdmin: true}}
		cargs := strings.Join(cx.buildArgs(r), " ")
		largs := strings.Join(cl.buildBaseArgs(r, "", true), " ")
		if !strings.Contains(cargs, `model_reasoning_effort="medium"`) || !strings.Contains(largs, "--effort medium") || !strings.Contains(cargs, "--model selected") || !strings.Contains(largs, "--model selected") {
			t.Fatalf("missing selection for %q", thread)
		}
		fp := cl.SessionFingerprint(r)
		r.Effort = "high"
		if fp == cl.SessionFingerprint(r) {
			t.Fatal("warm Claude sessions cannot mix effort levels")
		}
	}
}

func TestRegisteredAgentIsSelectable(t *testing.T) {
	e := NewEngine(config.DefaultConfig().Agents, PoolOptions{})
	defer e.Close()
	e.Register(&captureAdapter{name: "future"})
	s, err := e.ParseSelection("future provider/model")
	if err != nil || s.Agent != "future" || s.Model != "provider/model" {
		t.Fatalf("selection: %+v %v", s, err)
	}
}
