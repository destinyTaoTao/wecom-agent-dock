package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

func withoutEffort(_ context.Context, cfg *config.Config) []agent.CheckStatus {
	return []agent.CheckStatus{{Name: "claude", Available: cfg.Agents.Claude.Effort == "", Error: "CLI 帮助中缺少 --effort private-diagnostic"}}
}

func TestWizardCorrectsProfileAndRetriesFinalAnswer(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	path := filepath.Join(home, "config.yaml")
	w, out := newTestWizard(t, wizardLines(
		"", "", "vendor/blue", "high", "qa", "", t.TempDir(), "test", "", "sample-id", "sample-secret",
		"", "default", "5", "bad", "y",
	))
	w.detect = withoutEffort
	if err := w.run(path); err != nil {
		t.Fatal(err, out.String())
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.DefaultRole != "qa" || cfg.DefaultAgent != "claude" || cfg.Agents.Claude.Model != "vendor/blue" || cfg.Agents.Claude.Effort != "" || cfg.Bots[0].BotSecret != "sample-secret" {
		t.Fatal("missing correction or lost unrelated settings")
	}
	if strings.Count(out.String(), "已收到 Bot ID") != 1 || strings.Count(out.String(), "未识别确认输入") != 2 || !strings.Contains(out.String(), "--effort") || strings.Contains(out.String(), "private-diagnostic") {
		t.Fatal("confirmation or preflight failed", out.String())
	}
}

func TestWizardRechecksDMOnReviewJump(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	path := filepath.Join(home, "config.yaml")
	w, out := newTestWizard(t, wizardLines(
		"restricted", "claude", "", "", "qa", "edit", "open", "", "", "", t.TempDir(), "test", "", "sample-id", "sample-secret",
		"1", "native-full", "claude", "", "", "admin_only", "y",
	))
	calls := 0
	w.detect = func(_ context.Context, c *config.Config) []agent.CheckStatus {
		if c.NativeGroupMode() != "" && c.DMPolicy == "open" {
			calls++
			return []agent.CheckStatus{{Name: "claude", Available: calls == 1}}
		}
		return []agent.CheckStatus{{Name: "claude", Available: true}}
	}
	if err := w.run(path); err != nil {
		t.Fatal(err, out.String())
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.DMPolicy != "admin_only" || cfg.GroupMode != "native-full" || cfg.DefaultRole != "qa" || calls != 2 || !strings.Contains(out.String(), "受控私聊") {
		t.Fatal("jumped over final native and member DM preflight", out.String())
	}
}

func TestConfigureRechecksActiveProfileOnly(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	for _, pinned := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		raw := "default_agent: claude\nbots:\n  - name: main\n    bot_id: sample-id\n    bot_secret: sample-secret\n"
		if pinned {
			raw = "default_agent: codex\nbots:\n  - name: main\n    bot_id: sample-id\n    bot_secret: sample-secret\n    default_agent: claude\n"
		}
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		w, _ := newTestWizard(t, "y\n")
		w.detect = withoutEffort
		if err := w.settings(path, "set", []string{"agents.claude.effort", "high"}); err == nil || !strings.Contains(err.Error(), "--effort") || strings.Contains(err.Error(), "private-diagnostic") || !bytes.Equal([]byte(raw), botRead(t, path)) {
			t.Fatal("config set must reject an unsupported flag before saving", err)
		}
		w, out := newTestWizard(t, wizardLines("2", "qa", "9", "claude", "vendor/custom", "high", "", "9", "claude", "", "default", "", "y"))
		w.detect = withoutEffort
		if err := w.settings(path, "configure", nil); err != nil {
			t.Fatal(err, out.String())
		}
		cfg, err := config.Load(path)
		if err != nil || cfg.DefaultRole != "qa" || cfg.Agents.Claude.Model != "vendor/custom" || cfg.Agents.Claude.Effort != "" || !strings.Contains(out.String(), "已保留本轮修改") {
			t.Fatal("did not preserve the corrected draft")
		}
		w, _ = newTestWizard(t, "y\n")
		w.detect = func(context.Context, *config.Config) []agent.CheckStatus {
			t.Fatal("probed an inactive CLI")
			return nil
		}
		if err := w.settings(path, "set", []string{"agents.opencode.model", "vendor/custom"}); err != nil {
			t.Fatal(err)
		}
	}
}
