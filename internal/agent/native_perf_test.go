package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

type captureAdapter struct {
	name            string
	nativeSys       bool
	supportsTrusted bool
	supportsMCP     bool
	lastReq         TurnRequest
}

func (a *captureAdapter) Name() string        { return a.name }
func (a *captureAdapter) DisplayName() string { return a.name }
func (a *captureAdapter) Capabilities() Capabilities {
	return Capabilities{
		NativeSystemPrompt:   a.nativeSys,
		SupportsTrustedGroup: a.supportsTrusted,
		SupportsScopedMCP:    a.supportsMCP,
	}
}
func (a *captureAdapter) Check(_ context.Context) CheckStatus {
	return CheckStatus{Name: a.name, Available: true}
}
func (a *captureAdapter) RunOneShot(_ context.Context, req TurnRequest, _ EventFunc) (*TurnResult, error) {
	a.lastReq = req
	return &TurnResult{ThreadID: "cap-tid", Answer: "ok"}, nil
}

func extractAddDirs(args []string) []string {
	var out []string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--add-dir" {
			out = append(out, args[i+1])
		}
	}
	return out
}

func containsNormPath(paths []string, target string) bool {
	want := normalizePathForCompare(target)
	for _, p := range paths {
		if normalizePathForCompare(p) == want {
			return true
		}
	}
	return false
}

func TestNonAdminNeverElevatedGuardrail(t *testing.T) {
	cfg := config.DefaultConfig().Agents
	cfg.Claude.PermissionMode = "bypassPermissions"
	cfg.Codex.SandboxMode = "yolo"
	cfg.Claude.ExtraArgs = []string{"--admin-only-arg"}
	cfg.Codex.ExtraArgs = []string{"--admin-only-arg"}
	cfg.OpenCode.ExtraArgs = []string{"--admin-only-arg"}

	// 1. Direct policy & adapter guardrails: non-admin with AdminElevated=true MUST stay scoped.
	for _, isGroup := range []bool{false, true} {
		for _, trusted := range []bool{false, true} {
			r := TurnRequest{
				TrustedGroup:  trusted,
				AdminElevated: true,
				PromptInput: PromptInput{
					IsGroup:       isGroup,
					IsAdmin:       false,
					AdminElevated: true,
					TrustedGroup:  trusted,
				},
			}
			if !r.scoped() || r.adminElevated() {
				t.Fatalf("non-admin escalated (isGroup=%v trusted=%v): scoped=%v elevated=%v", isGroup, trusted, r.scoped(), r.adminElevated())
			}
			if isGroup && trusted && !r.trustedOperator() {
				t.Fatal("non-admin in trusted group should remain trustedOperator")
			}
			if (!isGroup || !trusted) && !r.restricted() {
				t.Fatalf("non-admin (isGroup=%v trusted=%v) should remain restricted", isGroup, trusted)
			}
			for name, args := range map[string][]string{
				"claude":   NewClaudeAdapter(cfg.Claude).buildBaseArgs(r, "", true),
				"codex":    NewCodexAdapter(cfg.Codex).buildArgs(r),
				"opencode": NewOpenCodeAdapter(cfg.OpenCode).buildArgs(r),
			} {
				joined := strings.Join(args, " ")
				for _, bad := range []string{"--dangerously", "--admin-only-arg", "--auto"} {
					if strings.Contains(joined, bad) {
						t.Errorf("%s leaked admin flag %q for non-admin (isGroup=%v trusted=%v): %s", name, bad, isGroup, trusted, joined)
					}
				}
			}
		}
	}

	// 2. Engine.RunTurn forces AdminElevated=false on both TurnRequest & PromptInput for non-admins.
	eng := NewEngine(cfg, PoolOptions{MaxSessions: 0})
	defer eng.Close()
	capA := &captureAdapter{name: "claude", nativeSys: true, supportsTrusted: true, supportsMCP: true}
	eng.Register(capA)

	_, err := eng.RunTurn(context.Background(), TurnRequest{
		Agent:         "claude",
		TrustedGroup:  true,
		AdminElevated: true,
		PromptInput: PromptInput{
			IsGroup:       true,
			IsAdmin:       false,
			AdminElevated: true,
			TrustedGroup:  true,
			Question:      "帮我查日志",
		},
	}, nil)
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if capA.lastReq.AdminElevated || capA.lastReq.PromptInput.AdminElevated {
		t.Fatalf("Engine.RunTurn failed to clear AdminElevated for non-admin: req=%v prompt=%v", capA.lastReq.AdminElevated, capA.lastReq.PromptInput.AdminElevated)
	}
	if !strings.Contains(capA.lastReq.SystemPrompt, "默认只读排查") {
		t.Fatalf("non-admin must receive scoped read-only prompt, got:\n%s", capA.lastReq.SystemPrompt)
	}

	// 3. Admin in group WITH AdminElevated=true gets unscoped native access across all 3 adapters.
	for _, trusted := range []bool{false, true} {
		rAdminExec := TurnRequest{
			TrustedGroup:  trusted,
			AdminElevated: true,
			PromptInput: PromptInput{
				IsGroup:       true,
				IsAdmin:       true,
				AdminElevated: true,
				TrustedGroup:  trusted,
			},
		}
		if rAdminExec.scoped() || rAdminExec.trustedOperator() || rAdminExec.restricted() || !rAdminExec.adminElevated() {
			t.Fatalf("admin elevated group (trusted=%v) should be unscoped: scoped=%v trustedOp=%v restricted=%v", trusted, rAdminExec.scoped(), rAdminExec.trustedOperator(), rAdminExec.restricted())
		}
		cArgs := strings.Join(NewClaudeAdapter(cfg.Claude).buildBaseArgs(rAdminExec, "", true), " ")
		if !strings.Contains(cArgs, "--dangerously-skip-permissions") || !strings.Contains(cArgs, "--admin-only-arg") || strings.Contains(cArgs, "--strict-mcp-config") {
			t.Fatalf("elevated admin Claude args wrong (trusted=%v): %s", trusted, cArgs)
		}
		xArgs := strings.Join(NewCodexAdapter(cfg.Codex).buildArgs(rAdminExec), " ")
		if !strings.Contains(xArgs, "--dangerously-bypass-approvals-and-sandbox") || strings.Contains(xArgs, "--strict-config") {
			t.Fatalf("elevated admin Codex args wrong (trusted=%v): %s", trusted, xArgs)
		}
		oArgs := strings.Join(NewOpenCodeAdapter(cfg.OpenCode).buildArgs(rAdminExec), " ")
		if !strings.Contains(oArgs, "--auto") || strings.Contains(oArgs, "--standalone") {
			t.Fatalf("elevated admin OpenCode args wrong (trusted=%v): %s", trusted, oArgs)
		}
	}

	// 4. Admin in group WITHOUT AdminElevated stays scoped.
	rAdminNormalGroup := TurnRequest{
		TrustedGroup:  true,
		AdminElevated: false,
		PromptInput:   PromptInput{IsGroup: true, IsAdmin: true, TrustedGroup: true},
	}
	if !rAdminNormalGroup.scoped() || !rAdminNormalGroup.trustedOperator() {
		t.Fatal("admin normal group message must stay scoped")
	}
}

func TestAdminNativeCapabilitiesClaudeCodexOpenCode(t *testing.T) {
	base := t.TempDir()
	t.Setenv("USERPROFILE", base)
	t.Setenv("HOME", base)

	// 1. Claude Auto-Memory: preserved in admin DM & admin elevated, allowed to be overridden via cfg.Env,
	//    and strictly disabled (=1) in scoped turns.
	adminDM := TurnRequest{
		SessionKey:  "dm:admin:claude",
		GroupDir:    filepath.Join(base, "bot", "groups", "dm"),
		WorkDir:     filepath.Join(base, "work"),
		PromptInput: PromptInput{IsGroup: false, IsAdmin: true},
	}
	clDefault := NewClaudeAdapter(config.ClaudeConfig{Env: map[string]string{"CLAUDECODE": "1", "CUSTOM_FLAG": "yes"}})
	envDM, err := clDefault.buildEnv(adminDM)
	if err != nil {
		t.Fatalf("admin DM buildEnv failed: %v", err)
	}
	if _, exists := envDM["CLAUDE_CODE_DISABLE_AUTO_MEMORY"]; exists {
		t.Fatalf("admin DM must preserve native Auto-Memory, got %+v", envDM)
	}
	if envDM["CUSTOM_FLAG"] != "yes" || envDM["CLAUDECODE"] != "" {
		t.Fatalf("admin DM env filtering wrong: %+v", envDM)
	}

	// Admin elevated in group also preserves Auto-Memory.
	adminElev := TurnRequest{
		TrustedGroup:  true,
		AdminElevated: true,
		SessionKey:    "g:admin:exec:claude",
		GroupDir:      filepath.Join(base, "bot", "groups", "g"),
		WorkDir:       filepath.Join(base, "work"),
		PromptInput:   PromptInput{IsGroup: true, IsAdmin: true, AdminElevated: true, TrustedGroup: true},
	}
	envElev, err := clDefault.buildEnv(adminElev)
	if err != nil {
		t.Fatalf("admin elevated buildEnv failed: %v", err)
	}
	if _, exists := envElev["CLAUDE_CODE_DISABLE_AUTO_MEMORY"]; exists {
		t.Fatalf("admin elevated group must preserve native Auto-Memory, got %+v", envElev)
	}

	// Admin DM allows explicit cfg.Env override of CLAUDE_CODE_DISABLE_AUTO_MEMORY.
	clOverride := NewClaudeAdapter(config.ClaudeConfig{Env: map[string]string{"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "0"}})
	envOverride, err := clOverride.buildEnv(adminDM)
	if err != nil {
		t.Fatalf("admin DM override buildEnv failed: %v", err)
	}
	if envOverride["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] != "0" {
		t.Fatalf("expected cfg.Env override to take effect in admin DM, got %+v", envOverride)
	}

	// Scoped turns (restricted & trusted group) force CLAUDE_CODE_DISABLE_AUTO_MEMORY=1.
	for _, tc := range []struct {
		name string
		req  TurnRequest
	}{
		{"restricted_group", TurnRequest{SessionKey: "g:u:claude", GroupDir: filepath.Join(base, "bot", "groups", "g"), WorkDir: filepath.Join(base, "work"), PromptInput: PromptInput{IsGroup: true, IsAdmin: false}}},
		{"trusted_group", TurnRequest{TrustedGroup: true, SessionKey: "g:u2:claude", GroupDir: filepath.Join(base, "bot", "groups", "g"), WorkDir: filepath.Join(base, "work"), PromptInput: PromptInput{IsGroup: true, IsAdmin: false, TrustedGroup: true}}},
	} {
		envScoped, err := clOverride.buildEnv(tc.req)
		if err != nil {
			t.Fatalf("%s buildEnv failed: %v", tc.name, err)
		}
		if envScoped["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] != "1" {
			t.Fatalf("%s must force CLAUDE_CODE_DISABLE_AUTO_MEMORY=1, got %+v", tc.name, envScoped)
		}
	}

	// 2. Codex args: no redundant approval_policy in scoped(), danger-full-access fresh & resume,
	//    and default branch includes approval_policy="never".
	scopedReq := TurnRequest{PromptInput: PromptInput{IsGroup: true, IsAdmin: false}}
	scopedCodexArgs := strings.Join(NewCodexAdapter(config.CodexConfig{}).buildArgs(scopedReq), " ")
	if !strings.Contains(scopedCodexArgs, "--ignore-rules") || !strings.Contains(scopedCodexArgs, "--strict-config") {
		t.Fatalf("scoped codex missing strict flags: %s", scopedCodexArgs)
	}
	if strings.Contains(scopedCodexArgs, `approval_policy="never"`) {
		t.Fatalf("scoped codex should not pass redundant -c approval_policy: %s", scopedCodexArgs)
	}

	adminCodexFresh := TurnRequest{WorkDir: filepath.Join(base, "work"), PromptInput: PromptInput{IsGroup: false, IsAdmin: true}}
	adminCodexResume := adminCodexFresh
	adminCodexResume.ThreadID = "th-1"

	dfaAdapter := NewCodexAdapter(config.CodexConfig{SandboxMode: "danger-full-access"})
	dfaFresh := strings.Join(dfaAdapter.buildArgs(adminCodexFresh), " ")
	if !strings.Contains(dfaFresh, "--sandbox danger-full-access") || !strings.Contains(dfaFresh, `approval_policy="never"`) {
		t.Fatalf("danger-full-access fresh args wrong: %s", dfaFresh)
	}
	dfaResume := strings.Join(dfaAdapter.buildArgs(adminCodexResume), " ")
	if !strings.Contains(dfaResume, `sandbox_mode="danger-full-access"`) || !strings.Contains(dfaResume, `approval_policy="never"`) {
		t.Fatalf("danger-full-access resume args wrong: %s", dfaResume)
	}

	defaultAdapter := NewCodexAdapter(config.CodexConfig{SandboxMode: "custom-unknown"})
	defArgs := strings.Join(defaultAdapter.buildArgs(adminCodexFresh), " ")
	if !strings.Contains(defArgs, `sandbox_mode="read-only"`) || !strings.Contains(defArgs, `approval_policy="never"`) {
		t.Fatalf("default codex sandbox branch missing read-only or approval_policy=never: %s", defArgs)
	}

	// 3. OpenCode OPENCODE_PERMISSION: cfg.Env takes priority over host os.Getenv and merges question=deny.
	t.Setenv("OPENCODE_PERMISSION", `{"bash":"deny","from_host":"yes"}`)
	ocWithCfg := NewOpenCodeAdapter(config.OpenCodeConfig{
		Env: map[string]string{
			"OPENCODE_PERMISSION": `{"bash":"allow","edit":"allow","question":"allow"}`,
		},
	})
	_, ocEnv, err := ocWithCfg.buildEnv(TurnRequest{WorkDir: filepath.Join(base, "work"), PromptInput: PromptInput{IsAdmin: true, IsGroup: false}})
	if err != nil {
		t.Fatalf("opencode buildEnv failed: %v", err)
	}
	var perms map[string]any
	if err := json.Unmarshal([]byte(ocEnv["OPENCODE_PERMISSION"]), &perms); err != nil {
		t.Fatalf("invalid OPENCODE_PERMISSION json %q: %v", ocEnv["OPENCODE_PERMISSION"], err)
	}
	if perms["bash"] != "allow" || perms["edit"] != "allow" || perms["question"] != "deny" || perms["from_host"] != nil {
		t.Fatalf("cfg.Env OPENCODE_PERMISSION was clobbered or missing question=deny: %+v", perms)
	}

	// When unset in cfg.Env, inherits host os.Getenv and merges question=deny.
	ocInherit := NewOpenCodeAdapter(config.OpenCodeConfig{})
	_, ocEnvHost, err := ocInherit.buildEnv(TurnRequest{WorkDir: filepath.Join(base, "work"), PromptInput: PromptInput{IsAdmin: true, IsGroup: false}})
	if err != nil {
		t.Fatalf("opencode inherit buildEnv failed: %v", err)
	}
	var hostPerms map[string]any
	if err := json.Unmarshal([]byte(ocEnvHost["OPENCODE_PERMISSION"]), &hostPerms); err != nil {
		t.Fatalf("invalid host OPENCODE_PERMISSION json: %v", err)
	}
	if hostPerms["from_host"] != "yes" || hostPerms["question"] != "deny" {
		t.Fatalf("host OPENCODE_PERMISSION merge wrong: %+v", hostPerms)
	}
}

func TestPromptAdminNativeScopedPrivacyDelegationDocsAndRoleResume(t *testing.T) {
	// 1. Admin DM uses concise native prompt without read-only bans or self-escalation ticket.
	adminSys := BuildSystemPrompt(PromptInput{IsAdmin: true, IsGroup: false, Role: "dev", AdminName: "张三"})
	for _, unwanted := range []string{"默认只读排查", "升级单规则", "工作范围限制"} {
		if strings.Contains(adminSys, unwanted) {
			t.Fatalf("admin DM system prompt should not contain %q:\n%s", unwanted, adminSys)
		}
	}
	if !strings.Contains(adminSys, "原生") {
		t.Fatalf("admin DM system prompt missing native guidance:\n%s", adminSys)
	}

	// 2. Admin elevated in group also uses concise native prompt with elevated group hygiene note.
	elevSys := BuildSystemPrompt(PromptInput{IsAdmin: true, IsGroup: true, AdminElevated: true, Role: "dev"})
	if strings.Contains(elevSys, "默认只读排查") || strings.Contains(elevSys, "升级单规则") {
		t.Fatalf("admin elevated prompt should not inject read-only/ticket boilerplate:\n%s", elevSys)
	}
	if !strings.Contains(elevSys, "群内高权接管") {
		t.Fatalf("admin elevated prompt missing group takeover hygiene note:\n%s", elevSys)
	}

	// 3. Scoped trusted group prompt includes privacy redline, granted skills release (filtering privileged),
	//    and anti-false-positive work_only copy.
	scopedSys := BuildSystemPrompt(PromptInput{
		IsGroup:          true,
		IsAdmin:          false,
		TrustedGroup:     true,
		WorkOnly:         true,
		Role:             "qa",
		PrivilegedSkills: []string{"ops-git-*"},
		DelegableSkills:  []string{"ops-ci-*"},
		GrantedSkills:    []string{"ops-ci-deploy", "ops-git-push"},
	})
	for _, want := range []string{
		"~/.ssh", "config.yaml", "bot.db",
		"本群管理员已明确授权本轮可执行委派技能：ops-ci-deploy",
		"工作范围限制", "口语化业务咨询", "测试/QA 视角",
	} {
		if !strings.Contains(scopedSys, want) {
			t.Fatalf("scoped prompt missing %q:\n%s", want, scopedSys)
		}
	}
	if strings.Contains(scopedSys, "ops-git-push") {
		t.Fatalf("privileged skill leaked into granted skills prompt:\n%s", scopedSys)
	}

	// 4. BuildUserPrompt: DocNames capped at 20 + IsResume && ContextChanged role hint for Claude (IncludeSystemInUser=false).
	var manyDocs []string
	for i := 1; i <= 25; i++ {
		manyDocs = append(manyDocs, fmt.Sprintf("doc-%02d.md", i))
	}
	userResumed := BuildUserPrompt(PromptInput{
		IsGroup:             true,
		IsResume:            true,
		ContextChanged:      true,
		IncludeSystemInUser: false,
		Role:                "qa",
		DocNames:            manyDocs,
		Question:            "复测一下",
	})
	if !strings.Contains(userResumed, "doc-01.md") || !strings.Contains(userResumed, "doc-20.md") {
		t.Fatalf("expected first 20 docs in user prompt:\n%s", userResumed)
	}
	if strings.Contains(userResumed, "doc-21.md") || !strings.Contains(userResumed, "共 25 项") {
		t.Fatalf("expected DocNames cap at 20 with total count:\n%s", userResumed)
	}
	if !strings.Contains(userResumed, "最新回复视角") || !strings.Contains(userResumed, "测试/QA 视角") {
		t.Fatalf("resumed Claude user prompt missing updated role perspective:\n%s", userResumed)
	}
}

func TestEmptyDelegableFailClosedAndNonAdminDMDefenseInDepth(t *testing.T) {
	// 1. Empty DelegableSkills must fail-closed: GrantedSkills are completely dropped
	//    in both policy.effectiveGrantedSkills and BuildSystemPrompt / Engine.RunTurn.
	pEmpty := skillFilterPolicy{
		delegableSkills: nil,
		grantedSkills:   []string{"ops-ci-deploy", "any-skill"},
	}
	if got := pEmpty.effectiveGrantedSkills(); len(got) != 0 {
		t.Fatalf("expected nil effectiveGrantedSkills when delegableSkills is empty, got %v", got)
	}
	sysEmptyDelegable := BuildSystemPrompt(PromptInput{
		IsGroup:         true,
		IsAdmin:         false,
		TrustedGroup:    true,
		DelegableSkills: nil,
		GrantedSkills:   []string{"ops-ci-deploy"},
	})
	if strings.Contains(sysEmptyDelegable, "可执行委派技能") || strings.Contains(sysEmptyDelegable, "ops-ci-deploy") {
		t.Fatalf("BuildSystemPrompt failed-open with empty DelegableSkills:\n%s", sysEmptyDelegable)
	}

	eng := NewEngine(config.DefaultConfig().Agents, PoolOptions{MaxSessions: 0})
	defer eng.Close()
	capA := &captureAdapter{name: "claude", nativeSys: true, supportsTrusted: true, supportsMCP: true}
	eng.Register(capA)

	_, err := eng.RunTurn(context.Background(), TurnRequest{
		Agent:           "claude",
		TrustedGroup:    true,
		DelegableSkills: nil,
		GrantedSkills:   []string{"ops-ci-deploy"},
		PromptInput: PromptInput{
			IsGroup:       true,
			IsAdmin:       false,
			TrustedGroup:  true,
			GrantedSkills: []string{"ops-ci-deploy"},
			Question:      "帮我部署",
		},
	}, nil)
	if err != nil {
		t.Fatalf("RunTurn (empty delegable) failed: %v", err)
	}
	if len(capA.lastReq.GrantedSkills) != 0 || len(capA.lastReq.PromptInput.GrantedSkills) != 0 {
		t.Fatalf("Engine.RunTurn leaked GrantedSkills when DelegableSkills is empty: req=%v prompt=%v",
			capA.lastReq.GrantedSkills, capA.lastReq.PromptInput.GrantedSkills)
	}
	if strings.Contains(capA.lastReq.SystemPrompt, "可执行委派技能") {
		t.Fatalf("Engine system prompt leaked delegation notice when DelegableSkills is empty:\n%s", capA.lastReq.SystemPrompt)
	}

	// 2. Non-admin DM with misconfigured TrustedGroup=true and GrantedSkills must be stripped
	//    to strictly restricted mode in both direct prompt rendering and Engine.RunTurn.
	directDMSys := BuildSystemPrompt(PromptInput{
		IsGroup:         false,
		IsAdmin:         false,
		TrustedGroup:    true,
		DelegableSkills: []string{"ops-ci-*"},
		GrantedSkills:   []string{"ops-ci-deploy"},
	})
	if strings.Contains(directDMSys, "公司内部可信群") || strings.Contains(directDMSys, "可执行委派技能") {
		t.Fatalf("non-admin DM BuildSystemPrompt leaked trusted/delegated prompt:\n%s", directDMSys)
	}
	if !strings.Contains(directDMSys, "当前会话受限") {
		t.Fatalf("non-admin DM BuildSystemPrompt missing restricted notice:\n%s", directDMSys)
	}
	directDMUser := BuildUserPrompt(PromptInput{
		IsGroup:      false,
		IsAdmin:      false,
		TrustedGroup: true,
		CurrentSkill: "skill-body",
		Question:     "查一下",
	})
	if strings.Contains(directDMUser, "自学习、自沉淀") || !strings.Contains(directDMUser, "只读权限始终优先") {
		t.Fatalf("non-admin DM BuildUserPrompt leaked trusted skill guidance:\n%s", directDMUser)
	}

	_, err = eng.RunTurn(context.Background(), TurnRequest{
		Agent:           "claude",
		TrustedGroup:    true,
		DelegableSkills: []string{"ops-ci-*"},
		GrantedSkills:   []string{"ops-ci-deploy"},
		PromptInput: PromptInput{
			IsGroup:         false,
			IsAdmin:         false,
			TrustedGroup:    true,
			DelegableSkills: []string{"ops-ci-*"},
			GrantedSkills:   []string{"ops-ci-deploy"},
			Question:        "非管理员私聊测试",
		},
	}, nil)
	if err != nil {
		t.Fatalf("RunTurn (non-admin DM) failed: %v", err)
	}
	if capA.lastReq.TrustedGroup || capA.lastReq.PromptInput.TrustedGroup {
		t.Fatalf("Engine.RunTurn failed to clear TrustedGroup for non-admin DM: req=%v prompt=%v",
			capA.lastReq.TrustedGroup, capA.lastReq.PromptInput.TrustedGroup)
	}
	if len(capA.lastReq.GrantedSkills) != 0 || len(capA.lastReq.PromptInput.GrantedSkills) != 0 {
		t.Fatalf("Engine.RunTurn failed to clear GrantedSkills for non-admin DM: req=%v prompt=%v",
			capA.lastReq.GrantedSkills, capA.lastReq.PromptInput.GrantedSkills)
	}
	if strings.Contains(capA.lastReq.SystemPrompt, "公司内部可信群") || strings.Contains(capA.lastReq.SystemPrompt, "可执行委派技能") {
		t.Fatalf("Engine.RunTurn non-admin DM leaked trusted/delegated prompt:\n%s", capA.lastReq.SystemPrompt)
	}
}

func TestThreeTierSkillsMirrorAddDirAndCodexPermissions(t *testing.T) {
	InvalidateLiveSkillCache()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	skillsRoot := filepath.Join(home, ".agents", "skills")
	stateDir := filepath.Join(home, ".skill-state")
	dataDir := filepath.Join(base, "bot")
	groupDir := filepath.Join(dataDir, "groups", "g1")
	workDir := filepath.Join(base, "repo")

	skillNames := []string{
		"regular-logs-query",
		"lark-doc",
		"ops-git-push",
		"ops-ci-deploy",
		"ops-ci-rollback",
	}
	for _, d := range []string{stateDir, groupDir, workDir} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range skillNames {
		dir := filepath.Join(skillsRoot, name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# "+name+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	cl := NewClaudeAdapter(config.ClaudeConfig{})
	baseReq := TurnRequest{
		TrustedGroup:         true,
		SessionKey:           "g1:alice:claude",
		GroupDir:             groupDir,
		WorkDir:              workDir,
		StateDirs:            []string{".skill-state"},
		SkillExcludePrefixes: []string{"lark-"},
		PrivilegedSkills:     []string{"ops-git-*"},
		DelegableSkills:      []string{"ops-ci-*"},
		PromptInput:          PromptInput{IsGroup: true, IsAdmin: false, TrustedGroup: true},
	}

	// Phase 1: Before /grant — only regular-logs-query is mirrored & visible in --add-dir;
	// delegable, privileged, excluded skills are physically absent and parent root is NOT exposed.
	env1, err := cl.buildEnv(baseReq)
	if err != nil {
		t.Fatalf("phase1 buildEnv failed: %v", err)
	}
	mirrorDir := filepath.Join(env1["CLAUDE_CONFIG_DIR"], "skills")
	if _, err := os.Stat(filepath.Join(mirrorDir, "regular-logs-query", "SKILL.md")); err != nil {
		t.Fatalf("regular skill not mirrored: %v", err)
	}
	for _, hidden := range []string{"lark-doc", "ops-git-push", "ops-ci-deploy", "ops-ci-rollback"} {
		if _, err := os.Lstat(filepath.Join(mirrorDir, hidden)); !os.IsNotExist(err) {
			t.Fatalf("hidden skill %q must not be mirrored before /grant", hidden)
		}
	}
	addDirs1 := extractAddDirs(cl.buildBaseArgs(baseReq, "", true))
	if !containsNormPath(addDirs1, filepath.Join(skillsRoot, "regular-logs-query")) || !containsNormPath(addDirs1, stateDir) {
		t.Fatalf("phase1 missing regular skill or stateDir in --add-dir: %v", addDirs1)
	}
	for _, forbidden := range []string{
		skillsRoot,
		filepath.Join(skillsRoot, "lark-doc"),
		filepath.Join(skillsRoot, "ops-git-push"),
		filepath.Join(skillsRoot, "ops-ci-deploy"),
		filepath.Join(skillsRoot, "ops-ci-rollback"),
	} {
		if containsNormPath(addDirs1, forbidden) {
			t.Fatalf("phase1 --add-dir leaked %q: %v", forbidden, addDirs1)
		}
	}

	// Codex permissions before /grant (both native OS codexHome and simulated Unix deny check).
	cxReq1 := baseReq
	cxReq1.SessionKey = "g1:alice:codex"
	cxHome1, err := cxReq1.codexHome("")
	if err != nil {
		t.Fatalf("phase1 codexHome failed: %v", err)
	}
	cxWrites1 := parseCodexWritePaths(t, filepath.Join(cxHome1, "config.toml"))
	if !containsNormPath(cxWrites1, filepath.Join(skillsRoot, "regular-logs-query")) {
		t.Fatalf("phase1 regular skill missing codex write grant: %v", cxWrites1)
	}
	for _, hidden := range []string{"lark-doc", "ops-git-push", "ops-ci-deploy", "ops-ci-rollback"} {
		if containsNormPath(cxWrites1, filepath.Join(skillsRoot, hidden)) {
			t.Fatalf("phase1 hidden skill %q got codex write grant: %v", hidden, cxWrites1)
		}
	}
	unixPaths1 := map[string]string{}
	cxReq1.grantCodexWritesForOS(false, unixPaths1, home, dataDir, filepath.Join(home, ".codex"), cxHome1, map[string]string{
		"regular-logs-query": filepath.Join(skillsRoot, "regular-logs-query"),
	})
	for _, hidden := range []string{"lark-doc", "ops-git-push", "ops-ci-deploy", "ops-ci-rollback"} {
		hp := filepath.ToSlash(filepath.Join(skillsRoot, hidden))
		if unixPaths1[hp] != "deny" {
			t.Fatalf("phase1 non-Windows codex missing explicit deny for %q: %v", hp, unixPaths1)
		}
	}

	// Phase 2: After /grant ops-ci-deploy (plus attempted unauthorized grants for excluded & privileged).
	grantedReq := baseReq
	grantedReq.GrantedSkills = []string{"ops-ci-deploy", "lark-doc", "ops-git-push"}
	if _, err := cl.buildEnv(grantedReq); err != nil {
		t.Fatalf("phase2 buildEnv failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mirrorDir, "ops-ci-deploy", "SKILL.md")); err != nil {
		t.Fatalf("granted delegable skill not mirrored: %v", err)
	}
	for _, stillHidden := range []string{"lark-doc", "ops-git-push", "ops-ci-rollback"} {
		if _, err := os.Lstat(filepath.Join(mirrorDir, stillHidden)); !os.IsNotExist(err) {
			t.Fatalf("non-granted/excluded/privileged skill %q leaked after /grant", stillHidden)
		}
	}
	addDirs2 := extractAddDirs(cl.buildBaseArgs(grantedReq, "", true))
	if !containsNormPath(addDirs2, filepath.Join(skillsRoot, "ops-ci-deploy")) || !containsNormPath(addDirs2, filepath.Join(skillsRoot, "regular-logs-query")) {
		t.Fatalf("phase2 missing granted skill in --add-dir: %v", addDirs2)
	}
	for _, stillForbidden := range []string{
		skillsRoot,
		filepath.Join(skillsRoot, "lark-doc"),
		filepath.Join(skillsRoot, "ops-git-push"),
		filepath.Join(skillsRoot, "ops-ci-rollback"),
	} {
		if containsNormPath(addDirs2, stillForbidden) {
			t.Fatalf("phase2 --add-dir leaked %q: %v", stillForbidden, addDirs2)
		}
	}

	// Codex permissions after /grant: delegated skill gets self-learning write grant (and NOT deny on Unix);
	// other hidden skills stay protected / denied.
	cxReq2 := grantedReq
	cxReq2.SessionKey = "g1:alice:codex"
	cxHome2, err := cxReq2.codexHome("")
	if err != nil {
		t.Fatalf("phase2 codexHome failed: %v", err)
	}
	cxWrites2 := parseCodexWritePaths(t, filepath.Join(cxHome2, "config.toml"))
	if !containsNormPath(cxWrites2, filepath.Join(skillsRoot, "ops-ci-deploy")) {
		t.Fatalf("granted delegable skill missing codex self-learning write grant: %v", cxWrites2)
	}
	for _, stillHidden := range []string{"lark-doc", "ops-git-push", "ops-ci-rollback"} {
		if containsNormPath(cxWrites2, filepath.Join(skillsRoot, stillHidden)) {
			t.Fatalf("still-hidden skill %q got codex write grant: %v", stillHidden, cxWrites2)
		}
	}
	unixPaths2 := map[string]string{}
	deployReal, _ := canonicalPath(filepath.Join(skillsRoot, "ops-ci-deploy"))
	cxReq2.grantCodexWritesForOS(false, unixPaths2, home, dataDir, filepath.Join(home, ".codex"), cxHome2, map[string]string{
		"regular-logs-query": filepath.Join(skillsRoot, "regular-logs-query"),
		"ops-ci-deploy":      deployReal,
	})
	if unixPaths2[filepath.ToSlash(deployReal)] != "write" {
		t.Fatalf("phase2 non-Windows granted skill should be write, got %q (%v)", unixPaths2[filepath.ToSlash(deployReal)], unixPaths2)
	}
	for _, stillHidden := range []string{"lark-doc", "ops-git-push", "ops-ci-rollback"} {
		hp := filepath.ToSlash(filepath.Join(skillsRoot, stillHidden))
		if unixPaths2[hp] != "deny" {
			t.Fatalf("phase2 non-Windows codex missing deny for %q: %v", hp, unixPaths2)
		}
	}

	// Phase 3: After /revoke (back to empty GrantedSkills) — sync cache must NOT return stale Phase 1
	// without pruning the ops-ci-deploy symlink from disk!
	if _, err := cl.buildEnv(baseReq); err != nil {
		t.Fatalf("phase3 revoke buildEnv failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(mirrorDir, "ops-ci-deploy")); !os.IsNotExist(err) {
		t.Fatal("revoked skill symlink remained on disk after /revoke")
	}

	// Phase 4: When NO filtering rules are configured and 0 skills are hidden, parent root is used cleanly.
	unfilteredReq := baseReq
	unfilteredReq.SkillExcludePrefixes = nil
	unfilteredReq.PrivilegedSkills = nil
	unfilteredReq.DelegableSkills = nil
	addDirsUnfiltered := extractAddDirs(cl.buildBaseArgs(unfilteredReq, "", true))
	if !containsNormPath(addDirsUnfiltered, skillsRoot) {
		t.Fatalf("expected parent skills root when no filtering rules apply, got %v", addDirsUnfiltered)
	}

	// Phase 5: large catalogs keep the same per-directory policy as small ones.
	for i := 0; i < 122; i++ {
		dir := filepath.Join(skillsRoot, fmt.Sprintf("bulk-skill-%03d", i))
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# bulk\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	InvalidateLiveSkillCache()
	addDirsBulk := extractAddDirs(cl.buildBaseArgs(baseReq, "", true))
	if containsNormPath(addDirsBulk, skillsRoot) || containsNormPath(addDirsBulk, filepath.Join(skillsRoot, "ops-ci-deploy")) {
		t.Fatal("large skill catalog exposed a hidden skill or the entire parent directory")
	}
	for i := 0; i < 122; i++ {
		if !containsNormPath(addDirsBulk, filepath.Join(skillsRoot, fmt.Sprintf("bulk-skill-%03d", i))) {
			t.Fatalf("missing allowed bulk skill %d", i)
		}
	}
}

func TestClaudeSessionFingerprintSkillTiersAndRoleStability(t *testing.T) {
	cl := NewClaudeAdapter(config.ClaudeConfig{Model: "sonnet"})
	makeReq := func(role string, mutate func(*TurnRequest)) TurnRequest {
		r := TurnRequest{
			TrustedGroup:     true,
			WorkDir:          "/repo",
			GroupDir:         "/groups/g1",
			PrivilegedSkills: []string{"priv-b", "priv-a"},
			DelegableSkills:  []string{"deleg-b", "deleg-a"},
			GrantedSkills:    []string{"deleg-b", "deleg-a"},
			PromptInput: PromptInput{
				IsGroup:          true,
				IsAdmin:          true,
				TrustedGroup:     true,
				Role:             role,
				PrivilegedSkills: []string{"priv-b", "priv-a"},
				DelegableSkills:  []string{"deleg-b", "deleg-a"},
				GrantedSkills:    []string{"deleg-b", "deleg-a"},
			},
		}
		if mutate != nil {
			mutate(&r)
		}
		r.SystemPrompt = BuildSystemPrompt(r.PromptInput)
		return r
	}

	fpDev := cl.SessionFingerprint(makeReq("dev", nil))
	fpQA := cl.SessionFingerprint(makeReq("qa", nil))
	fpPM := cl.SessionFingerprint(makeReq("pm", nil))
	if fpDev != fpQA || fpDev != fpPM {
		t.Fatalf("role-only change must not bust Claude warm fingerprint: dev=%s qa=%s pm=%s", fpDev, fpQA, fpPM)
	}

	// Reordering skill slices must keep fingerprint stable.
	fpReordered := cl.SessionFingerprint(makeReq("dev", func(r *TurnRequest) {
		r.PrivilegedSkills = []string{"priv-a", "priv-b"}
		r.DelegableSkills = []string{"deleg-a", "deleg-b"}
		r.GrantedSkills = []string{"deleg-a", "deleg-b"}
		r.PromptInput.PrivilegedSkills = slices.Clone(r.PrivilegedSkills)
		r.PromptInput.DelegableSkills = slices.Clone(r.DelegableSkills)
		r.PromptInput.GrantedSkills = slices.Clone(r.GrantedSkills)
	}))
	if fpReordered != fpDev {
		t.Fatalf("reordered skill lists changed fingerprint: %s vs %s", fpReordered, fpDev)
	}

	// Security-sensitive changes MUST alter fingerprint.
	for _, tc := range []struct {
		name   string
		mutate func(*TurnRequest)
	}{
		{"admin_elevated", func(r *TurnRequest) { r.AdminElevated = true; r.PromptInput.AdminElevated = true }},
		{"privileged_skills", func(r *TurnRequest) { r.PrivilegedSkills = []string{"priv-a", "priv-c"} }},
		{"delegable_skills", func(r *TurnRequest) { r.DelegableSkills = []string{"deleg-a"} }},
		{"granted_skills", func(r *TurnRequest) {
			r.GrantedSkills = []string{"deleg-a"}
			r.PromptInput.GrantedSkills = []string{"deleg-a"}
		}},
		{"original_business", func(r *TurnRequest) { r.PromptInput.OriginalBusiness = true }},
	} {
		fpChanged := cl.SessionFingerprint(makeReq("dev", tc.mutate))
		if fpChanged == fpDev {
			t.Errorf("changing %s did not alter SessionFingerprint (%s)", tc.name, fpChanged)
		}
	}
}

func TestWriteFileIfChangedAndCodexModelMtimeCache(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.toml")
	data := []byte("model = \"gpt-5\"\n")
	if err := writeFileIfChanged(target, data, 0600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-2 * time.Minute).Truncate(time.Second)
	if err := os.Chtimes(target, past, past); err != nil {
		t.Fatal(err)
	}
	// Identical content must NOT rewrite the file (mtime stays at past).
	if err := writeFileIfChanged(target, data, 0600); err != nil {
		t.Fatal(err)
	}
	st1, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if !st1.ModTime().Equal(past) {
		t.Fatalf("writeFileIfChanged rewrote unchanged file: got mtime=%v want=%v", st1.ModTime(), past)
	}

	// Changed content must rewrite the file.
	data2 := []byte("model = \"gpt-6\"\n")
	if err := writeFileIfChanged(target, data2, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != string(data2) {
		t.Fatalf("writeFileIfChanged did not persist updated content: %q err=%v", string(got), err)
	}

	// codexModelFromConfig mtime+size cache.
	InvalidateLiveSkillCache()
	if m := codexModelFromConfig(dir); m != "gpt-6" {
		t.Fatalf("expected gpt-6, got %q", m)
	}
	// Second read hits cache.
	if m := codexModelFromConfig(dir); m != "gpt-6" {
		t.Fatalf("cached read expected gpt-6, got %q", m)
	}
	// Updating file with new size/mtime invalidates cache entry cleanly.
	if err := os.WriteFile(target, []byte("model = \"gpt-7-turbo\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if m := codexModelFromConfig(dir); m != "gpt-7-turbo" {
		t.Fatalf("expected updated model gpt-7-turbo, got %q", m)
	}

	// pathCanonicalizer caches repeated resolutions.
	pc := newPathCanonicalizer()
	r1, ok1 := pc.canonical(dir)
	r2, ok2 := pc.canonical(dir)
	if !ok1 || !ok2 || r1 != r2 || len(pc.cache) == 0 {
		t.Fatalf("pathCanonicalizer failed: r1=%q (%v) r2=%q (%v)", r1, ok1, r2, ok2)
	}
}

func TestSessionPoolUpdateOptionsAndReturnToPoolLRU(t *testing.T) {
	// 1. Dynamic enable from MaxSessions=0 -> 2, shrink to 1, disable back to 0.
	eng := NewEngine(config.DefaultConfig().Agents, PoolOptions{MaxSessions: 0, IdleTTL: time.Minute})
	defer eng.Close()
	stub := &stubPersistentAdapter{}
	eng.Register(stub)

	if eng.PoolStats().Enabled {
		t.Fatal("expected pool initially disabled")
	}
	resOneShot, err := eng.RunTurn(context.Background(), TurnRequest{
		Agent: "claude", SessionKey: "c:u1:claude", WorkDir: "/w",
		PromptInput: PromptInput{Question: "q0"},
	}, nil)
	if err != nil || !strings.HasPrefix(resOneShot.Answer, "oneshot:") {
		t.Fatalf("disabled pool should use one-shot, got %+v err=%v", resOneShot, err)
	}

	// Hot-enable pool with MaxSessions=2.
	eng.UpdatePoolOptions(PoolOptions{MaxSessions: 2, IdleTTL: 30 * time.Second})
	if st := eng.PoolStats(); !st.Enabled || st.MaxSessions != 2 {
		t.Fatalf("UpdatePoolOptions did not enable pool: %+v", st)
	}
	r1, err := eng.RunTurn(context.Background(), TurnRequest{
		Agent: "claude", SessionKey: "c:u1:claude", WorkDir: "/w",
		PromptInput: PromptInput{Question: "q1"},
	}, nil)
	if err != nil || r1.WarmHit {
		t.Fatalf("turn 1 expected warm miss: %+v err=%v", r1, err)
	}
	r2, err := eng.RunTurn(context.Background(), TurnRequest{
		Agent: "claude", SessionKey: "c:u1:claude", ThreadID: r1.ThreadID, WorkDir: "/w",
		PromptInput: PromptInput{Question: "q2"},
	}, nil)
	if err != nil || !r2.WarmHit {
		t.Fatalf("turn 2 expected warm hit after UpdatePoolOptions: %+v err=%v", r2, err)
	}
	// Add second user u2 to fill pool (2/2).
	if _, err := eng.RunTurn(context.Background(), TurnRequest{
		Agent: "claude", SessionKey: "c:u2:claude", WorkDir: "/w",
		PromptInput: PromptInput{Question: "q3"},
	}, nil); err != nil {
		t.Fatalf("u2 turn failed: %v", err)
	}
	if st := eng.PoolStats(); st.Current != 2 {
		t.Fatalf("expected 2 pooled sessions, got %+v", st)
	}

	// Shrink MaxSessions to 1 -> oldest idle (u1) must be evicted immediately.
	eng.UpdatePoolOptions(PoolOptions{MaxSessions: 1, IdleTTL: 30 * time.Second})
	if st := eng.PoolStats(); st.MaxSessions != 1 || st.Current != 1 {
		t.Fatalf("shrink to 1 failed: %+v", st)
	}
	if !stub.opened[0].closed.Load() || stub.opened[1].closed.Load() {
		t.Fatalf("expected u1 closed and u2 alive after shrink: u1=%v u2=%v", stub.opened[0].closed.Load(), stub.opened[1].closed.Load())
	}

	// Disable pool (MaxSessions=0) -> remaining idle u2 must be closed immediately.
	eng.UpdatePoolOptions(PoolOptions{MaxSessions: 0, IdleTTL: time.Minute})
	if st := eng.PoolStats(); st.Enabled || st.Current != 0 {
		t.Fatalf("disable pool failed: %+v", st)
	}
	if !stub.opened[1].closed.Load() {
		t.Fatal("expected u2 closed when pool disabled")
	}

	// 2. Cold-started unpooled entry retries admission on return and LRU-evicts an idle entry!
	eng2 := NewEngine(config.DefaultConfig().Agents, PoolOptions{MaxSessions: 1, IdleTTL: time.Minute})
	defer eng2.Close()
	blk := &reloadTestAdapter{}
	eng2.Register(blk)

	aStarted := make(chan struct{}, 1)
	aRelease := make(chan struct{})
	blk.mu.Lock()
	blk.nextStarted = aStarted
	blk.nextRelease = aRelease
	blk.mu.Unlock()

	type out struct {
		res *TurnResult
		err error
	}
	aDone := make(chan out, 1)
	go func() {
		res, err := eng2.RunTurn(context.Background(), TurnRequest{
			Agent: "claude", SessionKey: "c:A:claude", WorkDir: "/w",
			PromptInput: PromptInput{Question: "a1"},
		}, nil)
		aDone <- out{res: res, err: err}
	}()
	select {
	case <-aStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("turn A did not start")
	}

	// Turn B starts while A occupies the sole slot -> B opens unpooled.
	bStarted := make(chan struct{}, 1)
	bRelease := make(chan struct{})
	blk.mu.Lock()
	blk.nextStarted = bStarted
	blk.nextRelease = bRelease
	blk.mu.Unlock()

	bDone := make(chan out, 1)
	go func() {
		res, err := eng2.RunTurn(context.Background(), TurnRequest{
			Agent: "claude", SessionKey: "c:B:claude", WorkDir: "/w",
			PromptInput: PromptInput{Question: "b1"},
		}, nil)
		bDone <- out{res: res, err: err}
	}()
	select {
	case <-bStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("turn B did not start")
	}

	// Let A finish first so A becomes idle in the pool, then let B finish.
	close(aRelease)
	outA := <-aDone
	if outA.err != nil {
		t.Fatalf("turn A failed: %v", outA.err)
	}
	close(bRelease)
	outB := <-bDone
	if outB.err != nil || outB.res == nil {
		t.Fatalf("turn B failed: %v", outB.err)
	}

	// B must have evicted idle A and entered the pool!
	blk.mu.Lock()
	sessA, sessB := blk.opened[0], blk.opened[1]
	blk.mu.Unlock()
	if !sessA.closed.Load() {
		t.Fatal("expected idle session A to be LRU-evicted when unpooled session B returned")
	}
	if sessB.closed.Load() {
		t.Fatal("expected returning session B to stay warm in pool")
	}
	resB2, err := eng2.RunTurn(context.Background(), TurnRequest{
		Agent: "claude", SessionKey: "c:B:claude", ThreadID: outB.res.ThreadID, WorkDir: "/w",
		PromptInput: PromptInput{Question: "b2"},
	}, nil)
	if err != nil || !resB2.WarmHit {
		t.Fatalf("expected warm hit on follow-up turn for B after return-to-pool admission, got %+v err=%v", resB2, err)
	}

	// 3. Unpooled entry evicted mid-flight must NOT be admitted on return.
	cStarted := make(chan struct{}, 1)
	cRelease := make(chan struct{})
	blk.mu.Lock()
	blk.nextStarted = cStarted
	blk.nextRelease = cRelease
	blk.mu.Unlock()

	// Make B inUse first so C starts unpooled.
	b2Started := make(chan struct{}, 1)
	b2Release := make(chan struct{})
	sessB.started = b2Started
	sessB.release = b2Release
	b2Done := make(chan out, 1)
	go func() {
		res, err := eng2.RunTurn(context.Background(), TurnRequest{
			Agent: "claude", SessionKey: "c:B:claude", ThreadID: outB.res.ThreadID, WorkDir: "/w",
			PromptInput: PromptInput{Question: "b3"},
		}, nil)
		b2Done <- out{res: res, err: err}
	}()
	<-b2Started

	cDone := make(chan out, 1)
	go func() {
		res, err := eng2.RunTurn(context.Background(), TurnRequest{
			Agent: "claude", SessionKey: "c:C:claude", WorkDir: "/w",
			PromptInput: PromptInput{Question: "c1"},
		}, nil)
		cDone <- out{res: res, err: err}
	}()
	<-cStarted

	// Evict C while unpooled and in-flight, release B then C.
	eng2.EvictSession("c:C:claude")
	close(b2Release)
	<-b2Done
	close(cRelease)
	<-cDone

	blk.mu.Lock()
	sessC := blk.opened[len(blk.opened)-1]
	blk.mu.Unlock()
	if !sessC.closed.Load() {
		t.Fatal("evicted unpooled session C must be closed on return, never admitted")
	}
}

func TestCodexCommentaryStageAndMultiSegmentPreview(t *testing.T) {
	longLine := strings.Repeat("排查", 60) // 120 runes
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th-preview"}`,
		`{"type":"item.completed","item":{"type":"agent_message","phase":"commentary","text":"正在核对订单接口 Authorization: Bearer sk-super-secret-token-1234567890\n第二行细节不应进入阶段摘要"}}`,
		`{"type":"item.completed","item":{"type":"agent_message","phase":"commentary","text":"` + longLine + `"}}`,
		`{"type":"item.completed","item":{"type":"agent_message","phase":"final_answer","text":"第一段结论：已定位调用链。"}}`,
		`{"type":"item.completed","item":{"type":"agent_message","phase":"final_answer","text":"第二段结论：CouponService.java:88 判空缺失。"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":50}}`,
	}, "\n")

	var stages, previews []string
	res, err := parseCodexJSONL(strings.NewReader(stream), "", func(ev Event) {
		switch ev.Kind {
		case EventStage:
			stages = append(stages, ev.Stage)
		case EventPreview:
			previews = append(previews, ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("parseCodexJSONL error: %v", err)
	}
	if len(stages) != 2 {
		t.Fatalf("expected 2 commentary stages, got %v", stages)
	}
	if strings.Contains(stages[0], "sk-super-secret-token-1234567890") || strings.Contains(stages[0], "第二行细节") || !strings.Contains(stages[0], "正在核对订单接口") {
		t.Fatalf("commentary stage redaction/first-line extraction failed: %q", stages[0])
	}
	if utf8.RuneCountInString(stages[1]) > 80 {
		t.Fatalf("commentary stage exceeded 80 runes (%d): %q", utf8.RuneCountInString(stages[1]), stages[1])
	}
	if len(previews) != 2 {
		t.Fatalf("expected 2 incremental final_answer previews, got %v", previews)
	}
	if previews[0] != "第一段结论：已定位调用链。" || !strings.Contains(previews[1], "第一段结论") || !strings.Contains(previews[1], "CouponService.java:88") {
		t.Fatalf("unexpected codex previews: %v", previews)
	}
	if res.Answer != "第一段结论：已定位调用链。\n\n第二段结论：CouponService.java:88 判空缺失。" {
		t.Fatalf("unexpected codex combined answer: %q", res.Answer)
	}
}

func TestOpenCodeTextIncrementalPreview(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"step_start","sessionID":"oc-prev"}`,
		`{"type":"text","part":{"synthetic":true,"text":"synthetic internal note must not preview"}}`,
		`{"type":"text","part":{"text":"第一段排查：检查回调日志 Authorization: Bearer sk-secret-token-abcdefghij"}}`,
		`{"type":"text","part":{"text":"第二段排查：确认字段更新遗漏。"}}`,
		`{"type":"step_finish","part":{"reason":"stop","tokens":{"input":200,"output":80}}}`,
	}, "\n")

	var previews []string
	res, err := parseOpenCodeJSONL(strings.NewReader(stream), "", func(ev Event) {
		if ev.Kind == EventPreview {
			previews = append(previews, ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("parseOpenCodeJSONL error: %v", err)
	}
	if len(previews) != 2 {
		t.Fatalf("expected 2 non-synthetic previews, got %v", previews)
	}
	for _, p := range previews {
		if strings.Contains(p, "synthetic internal note") {
			t.Fatalf("synthetic text leaked into preview: %q", p)
		}
		if strings.Contains(p, "sk-secret-token-abcdefghij") {
			t.Fatalf("secret leaked into opencode preview: %q", p)
		}
	}
	if !strings.Contains(previews[0], "第一段排查") || !strings.Contains(previews[1], "第一段排查") || !strings.Contains(previews[1], "第二段排查") {
		t.Fatalf("unexpected opencode previews: %v", previews)
	}
	if !strings.Contains(res.Answer, "第二段排查") || strings.Contains(res.Answer, "synthetic internal note") {
		t.Fatalf("unexpected opencode answer: %q", res.Answer)
	}
}
