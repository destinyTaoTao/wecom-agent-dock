package bot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

func TestResultMetadataUsesOneFreshCredentialScan(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	cfg := config.DefaultConfig()
	b := &Bot{credentialFilter: credentialFilter(cfg, nil)}
	scans := 0
	b.credentialFilter.readSecrets = func(c config.AgentsConfig) []string {
		scans++
		return agent.ProviderSecrets(c)
	}
	audit := &store.AuditLog{Model: "default"}
	b.redactResultMetadata(audit, &agent.TurnResult{})
	if scans != 0 || audit.Model != "default" {
		t.Fatal("empty result must preserve the existing model without scanning")
	}

	path := filepath.Join(home, ".credentials.json")
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	stamp := time.Unix(1700000000, 0)
	write := func(marker string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(`{"refreshToken":"`+marker+`"}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	write("marker-amber")
	result := &agent.TurnResult{
		Model: "marker-amber",
		Tools: []string{"read", "marker-amber", "list", "find", "query", "lookup", "stats", "marker-amber"},
	}
	b.redactResultMetadata(audit, result)
	if scans != 1 || audit.Model != "[REDACTED]" || strings.Join(audit.Details.Tools, ",") != "read,[REDACTED],list,find,query,lookup,stats,[REDACTED]" {
		t.Fatalf("expected one scan for all tools and model, got %d", scans)
	}
	write("marker-green")
	if got := b.replyText("marker-amber marker-green", true); got != "[REDACTED] [REDACTED]" || scans != 2 {
		t.Fatal("the next public output must see a same-size, same-timestamp rotation")
	}
	write("marker-white")
	audit = &store.AuditLog{}
	b.redactResultMetadata(audit, &agent.TurnResult{Model: "marker-white"})
	if scans != 3 || audit.Model != "[REDACTED]" {
		t.Fatal("the next metadata batch must take its own snapshot")
	}
}

func TestResultMetadataRetainsRotationDuringReload(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	initial, next := config.DefaultConfig(), config.DefaultConfig()
	t.Setenv("CLI_REFRESH_TOKEN", "marker-before")
	filter := credentialFilter(initial, nil)
	b := &Bot{credentialFilter: filter}
	// This generation is visible only to the scan interrupted by reload.
	t.Setenv("CLI_REFRESH_TOKEN", "marker-during")
	reloaded := false
	filter.readSecrets = func(c config.AgentsConfig) []string {
		values := agent.ProviderSecrets(c)
		if !reloaded {
			// Publish a replacement configuration before this scan is applied.
			reloaded = true
			t.Setenv("CLI_REFRESH_TOKEN", "marker-after")
			filter.configure(next, nil)
			// Only a fresh scan after the reload can observe this rotation.
			t.Setenv("NEXT_API_KEY", "marker-latest")
		}
		return values
	}
	audit := &store.AuditLog{}
	const generations = "marker-before marker-during marker-after"
	b.redactResultMetadata(audit, &agent.TurnResult{Model: generations, Tools: []string{"marker-latest"}})
	if !reloaded || audit.Model != "[REDACTED] [REDACTED] [REDACTED]" || strings.Join(audit.Details.Tools, "") != "[REDACTED]" {
		t.Fatal("a concurrent reload must protect every observed generation and rescan the new sources")
	}
	if !filter.known["marker-during"].After(time.Now()) || !filter.known["marker-after"].IsZero() {
		t.Fatal("only superseded values should expire")
	}
	filter.known["marker-during"] = time.Now().Add(-time.Second)
	if got := b.replyText(generations, true); got != "[REDACTED] marker-during [REDACTED]" {
		t.Fatal("an expired value should leave the matcher without affecting the others")
	}
}

func TestRotatedCredentialsCoverQueuedLongTurns(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	for _, seconds := range []int{600, 5400} {
		cfg := config.DefaultConfig()
		cfg.Concurrency.QueueTimeoutSeconds = 900
		cfg.Concurrency.TurnTimeoutSeconds = seconds
		t.Setenv("CLI_REFRESH_TOKEN", "marker-original")
		filter := credentialFilter(cfg, nil)
		before := time.Now()
		t.Setenv("CLI_REFRESH_TOKEN", "marker-updated")
		filter.configure(config.DefaultConfig(), nil)
		want := before.Add(time.Duration(max(seconds, 3600))*time.Second + 15*time.Minute + 3*time.Minute)
		if filter.known["marker-original"].Before(want) {
			t.Fatalf("credential protection ends before queue, execution and delivery for %ds", seconds)
		}
	}
}
