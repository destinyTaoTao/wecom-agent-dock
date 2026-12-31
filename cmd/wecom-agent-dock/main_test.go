package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
)

func captureOutput(t *testing.T, fn func() int) (stdout, stderr string, code int) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = outW, errW

	var outBuf, errBuf bytes.Buffer
	outDone := make(chan struct{})
	errDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(&outBuf, outR)
		close(outDone)
	}()
	go func() {
		_, _ = io.Copy(&errBuf, errR)
		close(errDone)
	}()

	defer func() {
		os.Stdout, os.Stderr = origOut, origErr
	}()

	code = fn()
	_ = outW.Close()
	_ = errW.Close()
	<-outDone
	<-errDone
	_ = outR.Close()
	_ = errR.Close()
	return outBuf.String(), errBuf.String(), code
}

func TestCmdStatsConfigErrorHandling(t *testing.T) {
	isolateEnv := func(t *testing.T) (homeDir, workDir, defaultDB string) {
		t.Helper()
		homeDir = t.TempDir()
		workDir = t.TempDir()
		t.Setenv("HOME", homeDir)
		t.Setenv("USERPROFILE", homeDir)
		t.Setenv("WECOM_AGENT_DOCK_CONFIG", "")
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(workDir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })
		defaultDB = filepath.Join(homeDir, ".wecom-agent-dock", "bot.db")
		return homeDir, workDir, defaultDB
	}

	t.Run("explicit_missing_config_fails_without_creating_default_db", func(t *testing.T) {
		_, workDir, defaultDB := isolateEnv(t)
		missing := filepath.Join(workDir, "missing.yaml")
		_, stderr, code := captureOutput(t, func() int {
			return cmdStats([]string{"-config", missing})
		})
		if code != 1 {
			t.Fatalf("expected exit code 1, got %d (stderr=%q)", code, stderr)
		}
		if !strings.Contains(stderr, "加载配置失败") {
			t.Fatalf("expected clear error on stderr, got %q", stderr)
		}
		if _, err := os.Stat(defaultDB); !os.IsNotExist(err) {
			t.Fatalf("default DB must not be created on config error: stat err=%v", err)
		}
	})

	t.Run("explicit_invalid_yaml_fails_without_creating_default_db", func(t *testing.T) {
		_, workDir, defaultDB := isolateEnv(t)
		badCfg := filepath.Join(workDir, "broken.yaml")
		if err := os.WriteFile(badCfg, []byte("bots: [unclosed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := captureOutput(t, func() int {
			return cmdStats([]string{"-config", badCfg})
		})
		if code != 1 {
			t.Fatalf("expected exit code 1, got %d (stderr=%q)", code, stderr)
		}
		if _, err := os.Stat(defaultDB); !os.IsNotExist(err) {
			t.Fatalf("default DB must not be created on parse error: stat err=%v", err)
		}
	})

	t.Run("env_config_missing_fails_without_creating_default_db", func(t *testing.T) {
		_, workDir, defaultDB := isolateEnv(t)
		t.Setenv("WECOM_AGENT_DOCK_CONFIG", filepath.Join(workDir, "env-missing.yaml"))
		_, stderr, code := captureOutput(t, func() int {
			return cmdStats(nil)
		})
		if code != 1 {
			t.Fatalf("expected exit code 1, got %d (stderr=%q)", code, stderr)
		}
		if !strings.Contains(stderr, "加载配置失败") {
			t.Fatalf("expected clear error on stderr, got %q", stderr)
		}
		if _, err := os.Stat(defaultDB); !os.IsNotExist(err) {
			t.Fatalf("default DB must not be created when WECOM_AGENT_DOCK_CONFIG fails: stat err=%v", err)
		}
	})

	t.Run("default_config_present_but_invalid_fails_without_creating_default_db", func(t *testing.T) {
		_, workDir, defaultDB := isolateEnv(t)
		if err := os.WriteFile(filepath.Join(workDir, "config.yaml"), []byte("concurrency:\n  max_global: [bad\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := captureOutput(t, func() int {
			return cmdStats(nil)
		})
		if code != 1 {
			t.Fatalf("expected exit code 1, got %d (stderr=%q)", code, stderr)
		}
		if !strings.Contains(stderr, "加载配置失败") {
			t.Fatalf("expected clear error on stderr, got %q", stderr)
		}
		if _, err := os.Stat(defaultDB); !os.IsNotExist(err) {
			t.Fatalf("default DB must not be created when existing config.yaml fails to parse: stat err=%v", err)
		}
	})

	t.Run("default_config_present_with_missing_credentials_file_fails", func(t *testing.T) {
		_, workDir, defaultDB := isolateEnv(t)
		yaml := "bots:\n  - name: main\n    credentials_file: missing-creds.yaml\n"
		if err := os.WriteFile(filepath.Join(workDir, "config.yaml"), []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := captureOutput(t, func() int {
			return cmdStats(nil)
		})
		if code != 1 {
			t.Fatalf("expected exit code 1, got %d (stderr=%q)", code, stderr)
		}
		if _, err := os.Stat(defaultDB); !os.IsNotExist(err) {
			t.Fatalf("default DB must not be created when credentials_file is missing: stat err=%v", err)
		}
	})

	t.Run("valid_explicit_config_opens_configured_data_dir", func(t *testing.T) {
		_, workDir, defaultDB := isolateEnv(t)
		customData := filepath.Join(workDir, "custom-data")
		cfgFile := filepath.Join(workDir, "ok.yaml")
		yaml := "data_dir: " + filepath.ToSlash(customData) + "\nbots:\n  - name: main\n    bot_id: b1\n    bot_secret: s1\n"
		if err := os.WriteFile(cfgFile, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		stdout, stderr, code := captureOutput(t, func() int {
			return cmdStats([]string{"-config", cfgFile})
		})
		if code != 0 {
			t.Fatalf("expected exit code 0, got %d (stdout=%q stderr=%q)", code, stdout, stderr)
		}
		if _, err := os.Stat(filepath.Join(customData, "bot.db")); err != nil {
			t.Fatalf("expected configured data_dir bot.db to be opened: %v", err)
		}
		if _, err := os.Stat(defaultDB); !os.IsNotExist(err) {
			t.Fatalf("default DB must not be created when valid explicit config is given: stat err=%v", err)
		}
	})

	t.Run("absent_default_config_falls_back_to_default", func(t *testing.T) {
		_, _, defaultDB := isolateEnv(t)
		stdout, stderr, code := captureOutput(t, func() int {
			return cmdStats(nil)
		})
		if code != 0 {
			t.Fatalf("expected fallback exit code 0 when no config exists, got %d (stdout=%q stderr=%q)", code, stdout, stderr)
		}
		if _, err := os.Stat(defaultDB); err != nil {
			t.Fatalf("expected default DB opened on clean fallback: %v", err)
		}
	})

	t.Run("stats_reports_draft_command_tokens_separately_from_qa", func(t *testing.T) {
		_, workDir, _ := isolateEnv(t)
		customData := filepath.Join(workDir, "draft-stats-data")
		cfgFile := filepath.Join(workDir, "ok.yaml")
		yaml := "data_dir: " + filepath.ToSlash(customData) + "\nbots:\n  - name: main\n    bot_id: b1\n    bot_secret: s1\n"
		if err := os.WriteFile(cfgFile, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(filepath.Join(customData, "bot.db"))
		if err != nil {
			t.Fatal(err)
		}
		if err := st.InsertAudit(&store.AuditLog{
			MsgID:        "cmd-draft-1",
			ChatID:       "g1",
			UserID:       "admin",
			Agent:        "codex",
			Status:       "command",
			InputTokens:  310,
			OutputTokens: 64,
		}); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		_ = st.Close()

		stdout, stderr, code := captureOutput(t, func() int {
			return cmdStats([]string{"-config", cfgFile})
		})
		if code != 0 {
			t.Fatalf("expected exit 0, got %d (stderr=%q)", code, stderr)
		}
		if !strings.Contains(stdout, "排查总数: 0") || !strings.Contains(stdout, "问答 Token: 输入 0 / 输出 0") || !strings.Contains(stdout, "整理命令 Token: 输入 310 / 输出 64 (1 次)") {
			t.Fatalf("unexpected cmdStats output:\n%s", stdout)
		}
	})
}

func TestWindowsCodexIsolationWarning(t *testing.T) {
	codexBotCfg := &config.Config{
		Bots: []config.BotConfig{{Name: "b1", DefaultAgent: "codex"}},
	}
	claudeBotCfg := &config.Config{
		Bots: []config.BotConfig{{Name: "b1", DefaultAgent: "claude"}},
	}

	if w := windowsCodexIsolationWarning("linux", codexBotCfg, map[string]bool{"codex": true}); w != "" {
		t.Fatalf("expected no warning on linux, got %q", w)
	}
	if w := windowsCodexIsolationWarning("windows", claudeBotCfg, map[string]bool{"claude": true}); w != "" {
		t.Fatalf("expected no warning when codex neither default nor available, got %q", w)
	}
	if w := windowsCodexIsolationWarning("windows", codexBotCfg, map[string]bool{}); !strings.Contains(w, "[WARN]") || !strings.Contains(w, "deny-read") {
		t.Fatalf("expected [WARN] deny-read warning when bot defaults to codex on Windows, got %q", w)
	}
	if w := windowsCodexIsolationWarning("windows", claudeBotCfg, map[string]bool{"codex": true}); !strings.Contains(w, "[WARN]") || !strings.Contains(w, "deny-read") {
		t.Fatalf("expected [WARN] deny-read warning when codex is available on Windows, got %q", w)
	}

	if runtime.GOOS == "windows" {
		dir := t.TempDir()
		cfgFile := filepath.Join(dir, "check.yaml")
		yaml := "data_dir: " + filepath.ToSlash(filepath.Join(dir, "data")) + "\n" +
			"default_agent: codex\n" +
			"bots:\n" +
			"  - name: main\n" +
			"    bot_id: fixture-id\n" +
			"    bot_secret: fixture-secret\n" +
			"agents:\n" +
			"  codex:\n" +
			"    binary: __missing_codex_binary_for_test__\n" +
			"  claude:\n" +
			"    binary: __missing_claude_binary_for_test__\n" +
			"  opencode:\n" +
			"    binary: __missing_opencode_binary_for_test__\n"
		if err := os.WriteFile(cfgFile, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		stdout, _, _ := captureOutput(t, func() int {
			return cmdCheck([]string{"-config", cfgFile})
		})
		if !strings.Contains(stdout, "[WARN]") || !strings.Contains(stdout, "deny-read") {
			t.Fatalf("expected cmdCheck on Windows to emit [WARN] deny-read notice, got:\n%s", stdout)
		}
	}
}
