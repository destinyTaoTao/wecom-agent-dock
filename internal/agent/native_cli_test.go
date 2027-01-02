package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

const sampleNativeID = "00000000-0000-4000-8000-000000000001"

func TestPiFiltersOtherToolboxEnvironments(t *testing.T) {
	dir, work := t.TempDir(), t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	putFixture(t, filepath.Join(dir, "mcp.json"), `{"mcpServers":{"toolbox-sit6":{},"docs":{}}}`)
	a := newNativeCLI("pi", "Pi", config.NativeCLIConfig{})
	r := TurnRequest{WorkDir: work, NativeMode: config.NativeFull, PromptInput: PromptInput{IsGroup: true}}
	check := func(want ...string) {
		t.Helper()
		args := a.args(r, "")
		var blocked []string
		if i := slices.Index(args, "--exclude-tools"); i >= 0 {
			blocked = strings.Split(args[i+1], ",")
		}
		slices.Sort(want)
		if !slices.Equal(blocked, want) {
			t.Fatalf("targets %v, excluded %v, want %v", r.NativeEnvs, blocked, want)
		}
	}
	check()
	r.NativeEnvs = []string{}
	// Pi keeps the case of server names and matches patterns case-sensitively.
	putFixture(t, filepath.Join(work, ".pi", "mcp.json"), `{"mcpServers":{"Toolbox-SIT8":{},"docs":{}}}`)
	check("mcp__toolbox_sit6__*", "mcp__Toolbox_SIT8__*")
	r.NativeEnvs = []string{"sit2"}
	check("mcp__toolbox_sit6__*", "mcp__Toolbox_SIT8__*")
	putFixture(t, filepath.Join(work, ".pi", "mcp.json"), `{"mcpServers":{"toolbox-sit2":{},"toolbox_sit60":{},"toolbox-sit6":{}}}`)
	r.ThreadID = sampleNativeID
	check("mcp__toolbox_sit6__*", "mcp__toolbox_sit60__*")
	r.NativeEnvs = []string{"sit6"}
	check("mcp__toolbox_sit2__*", "mcp__toolbox_sit60__*")
	r.NativeEnvs = []string{"sit2", "sit6"}
	check("mcp__toolbox_sit60__*")
	putFixture(t, filepath.Join(work, ".pi", "mcp.json"), `{"mcpServers":{"toolbox-pre-test":{}}}`)
	r.NativeEnvs = []string{"pre-test"}
	check("mcp__toolbox_sit6__*")
	putFixture(t, filepath.Join(work, ".pi", "mcp.json"), `{"mcpServers":{"toolbox-sit4,read,*":{}}}`)
	check("mcp__toolbox_*")
	putFixture(t, filepath.Join(work, ".pi", "mcp.json"), "{")
	check("mcp__toolbox_*")
	r.draftRoot = t.TempDir()
	check()
}

func TestPiCustomHomeAndWindowsJSON(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	dir := filepath.Join(home, "pi-custom")
	putFixture(t, filepath.Join(dir, "mcp.json"), "\ufeff"+`{"mcpServers":{"toolbox-sit3":{"headers":{"Authorization":"Bearer fixture-pi-profile"}}}}`)
	req := TurnRequest{NativeEnvs: []string{"sit2"}, WorkDir: t.TempDir()}
	for _, p := range []string{"~/pi-custom", dir} {
		cfg := config.DefaultConfig()
		cfg.Agents.Pi.Env = map[string]string{"PI_CODING_AGENT_DIR": p}
		if got := piExcludedTools(cfg.Agents.Pi, req); got != "mcp__toolbox_sit3__*" {
			t.Errorf("excluded %q, want only SIT3", got)
		}
		if !slices.Contains(ProviderSecrets(cfg.Agents), "fixture-pi-profile") {
			t.Error("custom Pi MCP token missing from reply redaction")
		}
	}
}

func TestNativeCLINodeShimDoesNotShadowExecutable(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows npm shims")
	}
	shims, bin := t.TempDir(), t.TempDir()
	node := filepath.Join(bin, "node.exe")
	putFixture(t, filepath.Join(shims, "node.cmd"), "@exit /b 1")
	putFixture(t, node, "fixture")
	t.Setenv("PATH", shims+";"+bin)
	t.Setenv("PATHEXT", ".EXE;.CMD")
	for _, script := range []string{"cli.js", "codebuddy", "zcode.cjs"} {
		path := filepath.Join(shims, "bin", script)
		putFixture(t, path, "fixture")
		cmd := path
		if script != "zcode.cjs" {
			cmd = filepath.Join(shims, script+".cmd")
			putFixture(t, cmd, `"%_prog%" "%dp0%\bin\`+script+`" %*`)
		}
		got, prefix, err := ResolveCommand(cmd)
		if err != nil || !strings.EqualFold(got, node) || !slices.Equal(prefix, []string{path}) {
			t.Fatalf("resolve %s: %q %q %v", script, got, prefix, err)
		}
	}
}

func TestNativeCLIContracts(t *testing.T) {
	cfg := config.DefaultConfig()
	eng := NewEngine(cfg.Agents, PoolOptions{})
	defer eng.Close()
	for _, tc := range []struct{ name, full, resume, prefix string }{
		{"pi", "--approve", "--session", ""},
		{"dsh", "danger-full-access", "--session-id", "session-"},
		{"workbuddy", "--dangerously-skip-permissions", "--resume", ""},
		{"zcode", "yolo", "--resume", "sess_"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a0, err := eng.Get(tc.name)
			if err != nil {
				t.Fatal(err)
			}
			a := a0.(*nativeCLI)
			if !a.Capabilities().SupportsNativeGroup || !a.Capabilities().RequiresNativeGroup || a.Capabilities().SupportsDraft != (tc.name == "pi" || tc.name == "workbuddy") {
				t.Fatal("wrong capabilities")
			}
			cfg.DefaultAgent = tc.name
			cfg.Bots = []config.BotConfig{{Name: "sample"}}
			for _, mode := range []string{"restricted", "trusted", "native", "native-full"} {
				cfg.GroupMode = mode
				for _, dm := range []string{"admin_only", "open"} {
					cfg.DMPolicy = dm
					if ok := eng.ValidateGroupDefaults(cfg) == nil; ok != (cfg.NativeGroupMode() != "" && dm == "admin_only") {
						t.Fatalf("mode %v DM %v", mode, dm)
					}
				}
			}
			id := tc.prefix + sampleNativeID
			for _, mode := range []config.NativeMode{"", config.Native, config.NativeFull} {
				r := TurnRequest{ThreadID: id, UserPrompt: "private question", NativeMode: mode, GroupDir: "group", ExtraDirs: []string{"extra"}, SkillDirs: []string{"staged"}, FilePaths: []string{"my file.txt"}, PromptInput: PromptInput{IsGroup: mode != "", IsAdmin: mode == ""}}
				args := a.args(r, "file.txt")
				if slices.Contains(args, tc.full) != (mode == config.NativeFull) || !slices.Contains(args, tc.resume) || !slices.Contains(args, id) || slices.Contains(args, "--continue") || slices.Contains(args, "staged") || strings.Contains(strings.Join(args, " "), r.UserPrompt) {
					t.Fatal(args)
				}
				if tc.name == "zcode" && (slices.Contains(args, "guarded") != (mode != config.NativeFull) || !slices.Contains(args, "my file.txt")) {
					t.Fatal(args)
				}
				if tc.name == "pi" && !slices.Contains(args, "@my file.txt") {
					t.Fatal(args)
				}
				if tc.name == "workbuddy" && (!slices.Contains(args, "group") || !slices.Contains(args, "extra")) {
					t.Fatal(args)
				}
			}
			for _, r := range []TurnRequest{{}, {PromptInput: PromptInput{IsGroup: true, IsAdmin: true}}, {TrustedGroup: true, PromptInput: PromptInput{IsGroup: true}}, {NativeMode: config.NativeFull, PromptInput: PromptInput{IsAdmin: true}}, {AdminElevated: true, PromptInput: PromptInput{IsGroup: true}}} {
				if _, err := a.RunOneShot(t.Context(), r, nil); err == nil || err.Error() != nativeOnlyHint {
					t.Fatalf("launched scoped CLI: %v", err)
				}
			}
			if _, err := a.RunOneShot(t.Context(), TurnRequest{ThreadID: "../other.jsonl", PromptInput: PromptInput{IsAdmin: true}}, nil); !errors.Is(err, ErrStaleSession) {
				t.Fatal("accepted a session file path")
			}
		})
	}
	if s, err := eng.ParseSelection("codebuddy vendor/model high"); err != nil || s.Agent != "workbuddy" {
		t.Fatal(s, err)
	}
}

func TestNativeEventBoundaries(t *testing.T) {
	const pi = `{"type":"session","id":"` + sampleNativeID + `"}
{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"not for users"}}
{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"text","text":"interim"}],"usage":{"input":3,"output":1}}}
{"type":"tool_execution_start","toolName":"read","toolCallId":"a","args":{"path":"sample.txt"}}
{"type":"tool_execution_end","toolCallId":"a","isError":true}
{"type":"turn_start"}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"Here is the final response to the question."}}
{"type":"message_end","message":{"role":"assistant","stopReason":"stop","model":"tiny","content":[{"type":"thinking","text":"not for users"},{"type":"text","text":"final"}],"usage":{"input":4,"output":2,"cacheRead":2}}}
{"type":"agent_end","willRetry":false}
{"type":"agent_settled","aborted":false}`
	const dsh = `{"type":"session","sessionId":"session-` + sampleNativeID + `"}
{"type":"tool_call","tool":"skill","callId":"a","input":{"name":"sample"}}
{"type":"tool_result","callId":"a","status":"error","result":"not for users"}
{"type":"tool_result","callId":"orphan","status":"error"}
{"type":"status","phase":"step_end","usage":{"inputTokens":7,"outputTokens":3,"cacheReadTokens":2}}
{"type":"text","text":"final"}
{"type":"final","sessionId":"session-` + sampleNativeID + `","text":"final","reason":{"kind":"completed"}}`
	const wb = `{"type":"result","subtype":"success","session_id":"` + sampleNativeID + `","result":"final","is_error":false,"usage":{"input_tokens":7,"output_tokens":3}}`
	const z = `{
 "sessionId":"sess_` + sampleNativeID + `",
 "response":"final","projection":{"status":"idle"},
 "usage":{"inputTokens":7,"outputTokens":3}
}`
	for name, stream := range map[string]string{"pi": pi, "dsh": dsh, "workbuddy": wb, "zcode": z} {
		var seen []Event
		res, err := parseNativeCLI(name, strings.NewReader(stream), "", func(e Event) { seen = append(seen, e) })
		if err != nil || res.Answer != "final" || res.Usage.InputTokens != 7 || res.Usage.OutputTokens != 3 || res.Usage.Cumulative != (name == "workbuddy") || !res.confirmedResult {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
		if (name == "pi" || name == "dsh") && (res.ToolCalls != 1 || res.ToolFailures != 1 || res.ToolReturns != 0 || res.Usage.CachedTokens != 2 || len(seen) < 2 || strings.Contains(fmt.Sprint(seen), "not for users")) {
			t.Fatalf("%s: %+v %v", name, res, seen)
		}
		if _, err := parseNativeCLI(name, strings.NewReader(stream), strings.Replace(res.ThreadID, "00000001", "00000002", 1), nil); err == nil {
			t.Fatal("changed thread accepted", name)
		}
	}
	for _, tc := range []struct{ name, raw string }{
		{"pi", strings.Replace(pi, `"stop"`, `"error"`, 1)}, {"pi", strings.Replace(pi, "aborted\":false", "aborted\":true", 1)},
		{"pi", strings.Split(pi, `{"type":"agent_settled"`)[0]}, {"pi", strings.Replace(pi, "willRetry\":false", "willRetry\":true", 1)},
		{"dsh", strings.Replace(dsh, "completed", "cancelled", 1)}, {"dsh", strings.Split(dsh, `{"type":"final"`)[0]},
		{"workbuddy", strings.Replace(wb, "false", "true", 1)}, {"workbuddy", `{"type":"assistant","message":{"content":[]}}`},
		{"zcode", strings.Replace(z, "idle", "failed", 1)}, {"zcode", z + "extra"},
	} {
		if _, err := parseNativeCLI(tc.name, strings.NewReader(tc.raw), "", nil); err == nil {
			t.Fatal("accepted incomplete turn", tc.name)
		}
	}
}

func TestRejectWrongResumeBeforePreviewOrRecovery(t *testing.T) {
	const other = "00000000-0000-4000-8000-000000000002"
	for _, tc := range []struct{ name, prior, stream string }{
		{"pi", sampleNativeID, `{"type":"session","id":"` + other + `"}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"This response belongs to a different conversation."}}`},
		{"dsh", "session-" + sampleNativeID, `{"type":"session","sessionId":"session-` + other + `"}
{"type":"text","text":"wrong answer。"}`},
		{"workbuddy", sampleNativeID, `{"type":"system","subtype":"init","session_id":"` + other + `"}
{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"This response belongs to a different conversation."}}}`},
		{"zcode", "sess_" + sampleNativeID, `{"sessionId":"sess_` + other + `","projection":{"status":"idle"},"response":"wrong answer"}`},
		{"opencode", "ses_one", `{"type":"text","sessionID":"ses_one","part":{"sessionID":"ses_other","text":"wrong answer。"}}`},
		{"codex", "thread-one", `{"type":"thread.started","thread_id":"thread-other"}
{"type":"item.completed","item":{"type":"agent_message","text":"wrong answer。"}}`},
		{"claude", sampleNativeID, `{"type":"system","session_id":"` + other + `"}
{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Never publish an unconfirmed replacement."}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []Event
			emit := func(e Event) { events = append(events, e) }
			var res *TurnResult
			var err error
			r := strings.NewReader(tc.stream)
			switch tc.name {
			case "opencode":
				res, err = parseOpenCodeJSONL(r, tc.prior, emit)
			case "codex":
				res, err = parseCodexJSONL(r, tc.prior, emit)
			case "claude":
				res, err = parseClaudeStreamJSON(r, tc.prior, emit)
			default:
				res, err = parseNativeCLI(tc.name, r, tc.prior, emit)
			}
			if err == nil || errors.Is(err, ErrStaleSession) || len(events) > 0 || res != nil && (res.ThreadID != "" || res.Answer != "") {
				t.Fatalf("wrong session exposed: %+v, events=%v, err=%v", res, events, err)
			}
		})
	}
}

func TestNativeToolResultsAndSplitPreview(t *testing.T) {
	const stream = `{"type":"session","sessionId":"session-` + sampleNativeID + `"}
{"type":"tool_call","tool":"read","callId":"a"}
{"type":"tool_result","callId":"a","status":"completed"}
{"type":"text","text":"-----BEGIN PRIVATE KEY-----\n"}
{"type":"text","text":"fixture-private-body\n-----END PRIVATE KEY-----\n"}
{"type":"final","sessionId":"session-` + sampleNativeID + `","reason":{"kind":"completed"},"text":"done"}`
	res, err := parseNativeCLI("dsh", strings.NewReader(stream), "", func(e Event) {
		if strings.Contains(e.Text, "fixture-private-body") {
			t.Error("a later frame revealed the body of an open private key block")
		}
	})
	if err != nil || res.ToolCalls != 1 || res.ToolReturns != 1 || res.ToolFailures != 0 {
		t.Fatalf("unexpected tool counters: %+v, %v", res, err)
	}
}

func TestNoResumeReplayAfterToolActivity(t *testing.T) {
	for _, result := range []*TurnResult{{observedTool: true}, {ToolCalls: 1}} {
		a := &draftProbe{result: result, failure: ErrStaleSession}
		eng := NewEngine(config.DefaultConfig().Agents, PoolOptions{})
		eng.Register(a)
		_, err := eng.RunTurn(t.Context(), TurnRequest{Agent: a.Name(), ThreadID: "prior"}, nil)
		eng.Close()
		if !errors.Is(err, ErrStaleSession) || len(a.seen) != 1 {
			t.Fatalf("replayed after tool activity: calls=%d err=%v", len(a.seen), err)
		}
	}
}

// Invoked through a symlink to the test executable. No credentials or network.
func fakeNativeCLI(args []string) int {
	if slices.Contains(args, "--version") {
		fmt.Println("2.6.3")
		return 0
	}
	if slices.Contains(args, "--help") {
		fmt.Println("--profile --json --approval-policy --patch --permission-mode --session-id --mode --print --session --model --thinking --approve --resume --output-format --verbose --include-partial-messages --effort --dangerously-skip-permissions --prompt --attach --standalone --format --auto --file --add-dir")
		if _, err := os.Stat(os.Args[0] + ".legacy-pi"); os.IsNotExist(err) {
			fmt.Println("--exclude-tools")
		}
		return 0
	}
	name := os.Getenv("FAKE_NAME")
	if slices.Contains(args, "--no-session") || slices.Contains(args, "--no-session-persistence") {
		if name != "" || os.Getenv("HOST_EXTENSION") != "" || !strings.Contains(os.Getenv("HOME"), "dock-draft-") {
			return 9
		}
		if slices.Contains(args, "--no-session") {
			name = "pi"
			for _, flag := range []string{"--no-tools", "--no-extensions", "--no-approve", "--no-mcp", "--no-context-files", "--no-skills"} {
				if !slices.Contains(args, flag) {
					return 10
				}
			}
			dir := os.Getenv("PI_CODING_AGENT_DIR")
			if !hasRegularNonEmptyFile(filepath.Join(dir, "auth.json")) || hasRegularNonEmptyFile(filepath.Join(dir, "models.json")) {
				return 11
			}
		} else {
			name = "workbuddy"
			idx := slices.Index(args, "--tools")
			if os.Getenv("CODEBUDDY_API_KEY") != "synthetic-key" || idx < 0 || args[idx+1] != "" || !slices.Contains(args, "--strict-mcp-config") || !slices.Contains(args, "dontAsk") {
				return 12
			}
		}
	}
	if name == "" || os.Getenv("WECOM_BOT_SECRET") != "" || strings.Contains(strings.Join(args, " "), "fixture-question") {
		return 1
	}
	raw, _ := io.ReadAll(os.Stdin)
	if name == "zcode" {
		at := slices.Index(args, "--attach")
		if at < 0 || len(raw) > 0 {
			return 2
		}
		raw, _ = os.ReadFile(args[at+1])
		_ = os.WriteFile("input-path", []byte(args[at+1]), 0600)
	}
	if !strings.Contains(string(raw), "fixture-question") {
		return 3
	}
	if name == "pi" && strings.Contains(string(raw), "fixture-switch") {
		if !slices.Contains(args, "mcp__toolbox_sit6__*") || !strings.Contains(string(raw), "本轮 Toolbox 仅限 SIT2") {
			return 13
		}
	}
	if name == "pi" && strings.Contains(string(raw), "fixture-return") {
		if slices.Contains(args, "--exclude-tools") || !strings.Contains(string(raw), "本轮 Toolbox 仅限 SIT6") {
			return 14
		}
	}
	if strings.Contains(string(raw), "fixture-stale") {
		switch name {
		case "pi":
			fmt.Fprintf(os.Stderr, "No session found matching '%s'", sampleNativeID)
		case "dsh":
			fmt.Fprintf(os.Stderr, "dsh: session \"session-%s\" does not exist", sampleNativeID)
		case "workbuddy":
			fmt.Printf(`{"type":"error","error":"No conversation found with session ID: %s"}`+"\n", sampleNativeID)
			return 0
		case "zcode":
			fmt.Fprint(os.Stderr, "Error: Session not found: sess_"+sampleNativeID)
		default:
			fmt.Fprint(os.Stderr, "session not found")
		}
		return 1
	}
	if strings.Contains(string(raw), "wait-for-stop") {
		_ = os.WriteFile("started", []byte("1"), 0600)
		time.Sleep(25 * time.Second)
		return 4
	}
	switch name {
	case "pi":
		fmt.Println(`{"type":"session","id":"` + sampleNativeID + `"}
{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"done"}]}}
{"type":"agent_end","willRetry":false}
{"type":"agent_settled","aborted":false}`)
	case "dsh":
		at := slices.Index(args, "--patch")
		if at < 0 {
			return 5
		}
		data, _ := os.ReadFile(args[at+1])
		if !strings.Contains(string(data), `"provider":"fixture"`) || !strings.Contains(string(data), `"reasoningEffort":"high"`) {
			return 6
		}
		_ = os.WriteFile("input-path", []byte(args[at+1]), 0600)
		fmt.Println(`{"type":"session","sessionId":"session-` + sampleNativeID + `"}
{"type":"final","sessionId":"session-` + sampleNativeID + `","reason":{"kind":"completed"},"text":"done"}`)
	case "workbuddy":
		fmt.Println(`{"type":"result","subtype":"success","is_error":false,"session_id":"` + sampleNativeID + `","result":"done"}`)
	case "zcode":
		fmt.Println(`{"sessionId":"sess_` + sampleNativeID + `","projection":{"status":"idle"},"response":"done"}`)
	case "opencode":
		fmt.Println(`{"type":"text","sessionID":"ses_fixture","part":{"text":"done"}}
{"type":"step_finish","sessionID":"ses_fixture","part":{"reason":"stop"}}`)
	default:
		return 7
	}
	return 0
}

func TestNativeCLITurnAndCancellation(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, "native-fixture"+filepath.Ext(exe))
	if err := os.Symlink(exe, bin); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WECOM_BOT_SECRET", "dummy")
	cfg := config.DefaultConfig()
	cfg.GroupMode = "native-full"
	eng := NewEngine(cfg.Agents, PoolOptions{})
	defer eng.Close()
	for _, name := range []string{"opencode", "pi", "dsh", "workbuddy", "zcode"} {
		t.Run(name, func(t *testing.T) {
			opts := config.NativeCLIConfig{Binary: bin, Env: map[string]string{"FAKE_NAME": name}}
			if name == "dsh" {
				opts.Model, opts.Effort = "fixture/tiny", "high"
			}
			if name == "opencode" {
				cfg.Agents.OpenCode = config.OpenCodeConfig{Binary: bin, Env: opts.Env}
			} else {
				*cfg.Agents.NativeCLI(name) = opts
			}
			eng.UpdateConfig(cfg.Agents)
			if st := eng.CheckSelection(t.Context(), cfg, Selection{Agent: name}); !st.Available {
				t.Fatal(st.Hint())
			}
			if name == "pi" {
				marker := putFixture(t, bin+".legacy-pi", "")
				t.Cleanup(func() { os.Remove(marker) })
				if st := eng.CheckSelection(t.Context(), cfg, Selection{Agent: name}); st.Available || !strings.Contains(st.Hint(), "--exclude-tools") {
					t.Fatal("missing Pi tool filter not detected", st.Hint())
				}
			}
			work := t.TempDir()
			req := TurnRequest{Agent: name, WorkDir: work, GroupDir: work, NativeMode: config.NativeFull, PromptInput: PromptInput{IsGroup: true, Question: "fixture-question"}}
			if name == "pi" {
				putFixture(t, filepath.Join(work, ".pi", "mcp.json"), `{"mcpServers":{"toolbox-sit6":{}}}`)
				req.NativeEnvs = []string{"sit2"}
				req.PromptInput.Question += " fixture-switch"
			}
			for range 2 {
				res, err := eng.RunTurn(t.Context(), req, nil)
				if err != nil || res.Answer != "done" || res.ThreadID == "" || res.WarmHit || req.ThreadID != "" && req.ThreadID != res.ThreadID {
					t.Fatalf("result %+v err %v", res, err)
				}
				req.ThreadID = res.ThreadID
			}
			if name == "pi" {
				req.NativeEnvs = []string{"sit6"}
				req.PromptInput.Question = "fixture-question fixture-return"
				if res, err := eng.RunTurn(t.Context(), req, nil); err != nil || res.ThreadID != req.ThreadID {
					t.Fatalf("resume with only the requested server: %v", err)
				}
			}
			req.PromptInput.Question = "fixture-question fixture-stale"
			if _, err := eng.RunTurn(t.Context(), req, nil); !errors.Is(err, ErrStaleSession) {
				t.Fatalf("stale session not recognized: %v", err)
			}
			req.PromptInput.Question = "fixture-question wait-for-stop"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := eng.RunTurn(ctx, req, nil); done <- err }()
			until := time.Now().Add(5 * time.Second)
			for !hasRegularNonEmptyFile(filepath.Join(work, "started")) {
				if time.Now().After(until) {
					t.Fatal("invocation did not start")
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cancel did not stop CLI")
			}
			if name == "zcode" || name == "dsh" {
				path, err := os.ReadFile(filepath.Join(work, "input-path"))
				if err != nil || len(path) == 0 {
					t.Fatal("missing fixture input")
				}
				if _, err := os.Stat(string(path)); !os.IsNotExist(err) {
					t.Fatal("left temporary input on cancellation")
				}
			}
		})
	}
}

func TestNativeCLIDraftIsolation(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	t.Setenv("CODEBUDDY_API_KEY", "synthetic-key")
	t.Setenv("HOST_EXTENSION", "must-not-inherit")
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "other"))
	auth := filepath.Join(home, ".pi", "agent", "auth.json")
	putFixture(t, auth, `{"fixture":{"type":"api_key","key":"synthetic-key"}}`)
	putFixture(t, filepath.Join(home, ".pi", "agent", "models.json"), `{"fixture":"never-load"}`)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, "native-fixture"+filepath.Ext(exe))
	if err := os.Symlink(exe, bin); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig().Agents
	cfg.Pi = config.NativeCLIConfig{Binary: bin, Env: map[string]string{"FAKE_NAME": "untrusted"}}
	cfg.WorkBuddy = cfg.Pi
	eng := NewEngine(cfg, PoolOptions{})
	defer eng.Close()
	for _, name := range []string{"pi", "workbuddy"} {
		res, err := eng.DraftTurn(t.Context(), Selection{Agent: name}, "summarize", "fixture-question", nil)
		if err != nil || res.Answer != "done" || res.ThreadID != "" {
			t.Fatal(name, res, err)
		}
	}
	putFixture(t, auth, `{"fixture":{"type":"api_key","key":"!command"}}`)
	for _, name := range []string{"pi", "workbuddy", "dsh", "zcode"} {
		if _, err := eng.DraftTurn(t.Context(), Selection{Agent: name}, "summarize", "fixture-question", []string{"CODEBUDDY_API_KEY"}); err == nil {
			t.Fatal("accepted unsafe or unavailable draft", name)
		}
	}
}

func TestNativeCLIConfigAndRedaction(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.DSH.Model = "vendor/model"
	cfg.Agents.DSH.Env = map[string]string{"DEEPSEEK_API_KEY": "fixture-dsh-key"}
	eng := NewEngine(cfg.Agents, PoolOptions{})
	defer eng.Close()
	if got, err := eng.ParseSelection("dsh default off"); err != nil || got.Model != "" || got.Effort != "off" {
		t.Fatal("configured DSH model should support a separate effort override", err)
	}
	if _, err := eng.ParseSelection("dsh vendor/model medium"); err == nil {
		t.Fatal("invalid DSH effort")
	}
	if _, err := eng.ParseSelection("zcode vendor/model"); err == nil {
		t.Fatal("unsupported ZCode model")
	}
	home := t.TempDir()
	testcli.Isolate(t, home)
	t.Setenv("ZCODE_DATA_BASE_DIR", "~/user-profile")
	putFixture(t, filepath.Join(home, "user-profile", ".zcode", "v2", "credential-secret"), "fixture-zcode-home-relative-secret")
	cfg.Agents.ZCode.Env = map[string]string{"ZCODE_DATA_BASE_DIR": filepath.Join(home, "custom")}
	cfg.Agents.ZCode.Env["ZCODE_CREDENTIAL_SECRET_FILE"] = putFixture(t, filepath.Join(home, "private", "store-key"), "fixture-zcode-managed-store-secret\n")
	cfg.Agents.ZCode.Env["ZCODE_CREDENTIALS_FILE"] = putFixture(t, filepath.Join(home, "private", "assigned.json"), `{"refreshToken":"fixture-zcode-refresh","zcodejwttoken":"fixture-zcode-legacy"}`)
	putFixture(t, filepath.Join(home, ".zcode", "v2", "credential-secret"), "fixture-default-zcode-credential-secret")
	putFixture(t, filepath.Join(home, "private", "credential-secret"), "fixture-alternate-zcode-credential-secret")
	putFixture(t, filepath.Join(home, ".zcode", "cli", "config.json"), `{"mcp":{"servers":{"demo":{"headers":{"Authorization":"Bearer fixture-zcode-mcp"}}}}}`)
	cfg.Agents.DSH.Env["DSH_HOME"] = filepath.Join(home, "custom-dsh")
	putFixture(t, filepath.Join(home, "custom", ".zcode", "v2", "provider_config.json"), `{"apiKey":"fixture-zcode-custom-key"}`)
	putFixture(t, filepath.Join(home, "custom-dsh", ".credentials.yaml"), "version: 1\nrefs:\n  alias: fixture-dsh-file-key\nrecords:\n  sample:\n    payload:\n      access: fixture-dsh-access\n      refresh: fixture-dsh-refresh\n")
	putFixture(t, filepath.Join(home, ".pi", "agent", "auth.json"), `{"local":{"type":"api_key","key":"fixture-pi-key"}}`)
	putFixture(t, filepath.Join(home, ".pi", "agent", "mcp.json"), `{"mcpServers":{"demo":{"headers":{"authorization":"Bearer fixture-mcp-bearer","X-API-Key":"fixture-mcp-api-key"}}}}`)
	putFixture(t, filepath.Join(home, ".pi", "agent", "models.json"), `{"providers":{"demo":{"models":[{"id":"small"},{"id":"sk-not-a-model"}]}}}`)
	putFixture(t, filepath.Join(home, ".codebuddy", "models.json"), `{"models":[{"id":"tiny","apiKey":"fixture-workbuddy-key","url":"https://example.invalid"}]}`)
	putFixture(t, filepath.Join(home, ".zcode", "v2", "provider_config.json"), `{"config":{"providerConfigRules":{"providerRules":[{"config":{"access":{"apiKey":"fixture-zcode-key"}}}]}}}`)
	putFixture(t, filepath.Join(home, ".config", "opencode", "opencode.json"), `{"providers":{"demo":{"settings":{"apiKey":"fixture-opencode-key"}}}}`)
	for name, want := range map[string]string{"pi": "demo/small", "workbuddy": "tiny"} {
		if got := LocalModelHints(cfg, name).Models; !slices.Equal(got, []string{want}) {
			t.Fatalf("unexpected model hints for %s", name)
		}
	}
	secrets := ProviderSecrets(cfg.Agents)
	for _, secret := range []string{
		"fixture-zcode-custom-key", "fixture-zcode-managed-store-secret", "fixture-zcode-refresh", "fixture-zcode-mcp",
		"fixture-default-zcode-credential-secret", "fixture-alternate-zcode-credential-secret", "fixture-zcode-legacy", "fixture-zcode-home-relative-secret",
		"fixture-dsh-file-key", "fixture-dsh-access", "fixture-dsh-refresh", "fixture-mcp-bearer", "fixture-mcp-api-key",
	} {
		if !slices.Contains(secrets, secret) {
			t.Error("missing redaction for", secret)
		}
	}
	for _, name := range []string{"pi", "workbuddy", "zcode", "opencode", "dsh"} {
		if !slices.Contains(secrets, "fixture-"+name+"-key") {
			t.Error("missing redaction for", name)
		}
	}
}
