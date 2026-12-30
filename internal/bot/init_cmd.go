package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

type initProjectEntry struct {
	alias  string
	repo   string
	branch string
}

type structuredInitSpec struct {
	projects   []initProjectEntry
	envRaw     string
	iteration  string
	roleRaw    string
	agentRaw   string
	background string
	invalid    string
	legacy     bool
	bare       bool
	preview    bool
	groupLabel bool
}

func formatInitTemplateCard(defaultRole string) string {
	return "📋 **初始化本群**\n请复制下面一整段，替换示例，删掉不需要的行再发给我。\n\n" +
		"```\n/init\n" +
		"projects: orders@release/1.0, payments@main\n" +
		"env: SIT3\n" +
		"iteration: 订单重试和支付回调联调\n" +
		"role: " + defaultRole + "\n" +
		"agent: default\n" +
		"background: 重点核对重复下单、支付超时和退款规则。\n```\n\n" +
		"项目写 `repo@branch` 或 `repo`，同仓多分支可写 `orders@main, orders@release/1.0`。环境填已配置的名称或 SIT 编号。\n" +
		"引擎格式为 `agent [model] [effort]`，视角可选 `dev`、`pm`、`qa`。\n" +
		"只开群发 `/init`。重新填模板会替换原有项目、环境和背景。只追加分支发 `/project add orders main`，查看绑定发 `/project list`。"
}

func canonicalInitFieldKey(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "项目", "仓库", "project", "projects", "repo", "repos":
		return "projects"
	case "环境", "env", "environment":
		return "env"
	case "迭代", "版本", "iteration", "sprint":
		return "iteration"
	case "视角", "角色", "role":
		return "role"
	case "引擎", "模型", "agent":
		return "agent"
	case "背景", "说明", "备注", "background", "context":
		return "background"
	default:
		return ""
	}
}

func splitInitKVLine(line string) (key, val string, ok bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", "", false
	}
	idxASCII := strings.IndexByte(trimmed, ':')
	idxCN := strings.Index(trimmed, "：")
	idx := -1
	sepLen := 1
	switch {
	case idxASCII >= 0 && idxCN >= 0:
		if idxASCII < idxCN {
			idx = idxASCII
			sepLen = 1
		} else {
			idx = idxCN
			sepLen = len("：")
		}
	case idxASCII >= 0:
		idx = idxASCII
		sepLen = 1
	case idxCN >= 0:
		idx = idxCN
		sepLen = len("：")
	default:
		return "", "", false
	}
	k := canonicalInitFieldKey(trimmed[:idx])
	if k == "" {
		return "", "", false
	}
	return k, strings.TrimSpace(trimmed[idx+sepLen:]), true
}

func parseStructuredInit(arg string) (*structuredInitSpec, bool) {
	normalized := strings.ReplaceAll(strings.ReplaceAll(arg, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(normalized, "\n")

	firstIdx := -1
	for i, line := range lines {
		if strings.TrimSpace(line) != "" {
			firstIdx = i
			break
		}
	}
	if firstIdx < 0 {
		return nil, false
	}
	if _, _, ok := splitInitKVLine(lines[firstIdx]); !ok {
		return nil, false
	}

	spec := &structuredInitSpec{}
	var projectItems []string
	var bgLines []string
	curKey := ""
	seen := map[string]bool{}

	appendField := func(k, v string) {
		switch k {
		case "projects":
			if v != "" {
				projectItems = append(projectItems, v)
			}
		case "env":
			spec.envRaw = v
		case "iteration":
			if v != "" {
				if spec.iteration != "" {
					spec.iteration += " " + v
				} else {
					spec.iteration = v
				}
			}
		case "role":
			spec.roleRaw = v
		case "agent":
			spec.agentRaw = v
		case "background":
			if v != "" {
				bgLines = append(bgLines, v)
			}
		}
	}

	for _, rawLine := range lines[firstIdx:] {
		if k, v, ok := splitInitKVLine(rawLine); ok {
			if seen[k] && (k == "env" || k == "role" || k == "agent") {
				spec.invalid = "环境、视角和引擎各填一行，未指定的请删除整行。"
			}
			seen[k] = true
			curKey = k
			appendField(k, v)
			continue
		}
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			if curKey == "background" && len(bgLines) > 0 {
				bgLines = append(bgLines, "")
			}
			continue
		}
		if curKey == "background" {
			bgLines = append(bgLines, trimmed)
		} else if strings.ContainsAny(trimmed, ":：") ||
			curKey == "role" && spec.roleRaw != "" || curKey == "agent" && spec.agentRaw != "" ||
			curKey == "env" && spec.envRaw != "" {
			spec.invalid = "无法识别单独一行的字段，请检查 /init template。"
		} else if curKey != "" {
			appendField(curKey, trimmed)
		}
	}

	spec.background = strings.TrimSpace(strings.Join(bgLines, "\n"))
	for _, chunk := range projectItems {
		spec.addProjectList(chunk, true)
	}
	if seen["env"] && spec.envRaw == "" || seen["role"] && spec.roleRaw == "" || seen["agent"] && spec.agentRaw == "" {
		spec.invalid = "环境、视角和引擎不能为空，未指定的请删除整行。"
	}
	if seen["projects"] && len(spec.projects) == 0 {
		spec.invalid = "请填写项目名，或删去项目这一行。"
	}
	return spec, true
}

func (b *Bot) handleInitCommand(ctx context.Context, msg *wecom.IncomingMessage, arg string) string {
	arg = strings.TrimSpace(arg)
	low := strings.ToLower(arg)
	if low == "模板" || low == "template" {
		return formatInitTemplateCard(b.config().DefaultRole)
	}
	// A new initialization supersedes this owner's pending proposal even
	// when the replacement turns out to be malformed.
	if msg.ChatType == "group" {
		room := b.room(msg.ChatID)
		room.mu.Lock()
		room.discardDraft(msg)
		room.mu.Unlock()
	}
	if spec, ok := parseStructuredInit(arg); ok {
		return b.handleStructuredInit(ctx, msg, spec)
	}
	first, _ := splitFirstToken(arg)
	if msg.ChatType == "group" && b.needsInitDraft(first, arg) {
		return b.proposeContext(ctx, msg, arg, true)
	}
	if spec, ok := parseInitExpression(arg); ok {
		return b.handleStructuredInit(ctx, msg, spec)
	}
	return b.handleLegacyInit(ctx, msg, arg)
}

// Keep short project commands, template fields and the local binding grammar
// deterministic. Only explicit AI requests or free prose need an agent.
func (b *Bot) needsInitDraft(first, arg string) bool {
	if strings.EqualFold(first, "ai") {
		return true
	}
	if first == "" || naturalBinding.MatchString(arg) || strings.Contains(arg, " -- ") ||
		environmentNote(first) || environmentKey(b.config(), first) != "" {
		return false
	}
	if strings.HasPrefix(arg, "这个群") || strings.HasPrefix(arg, "本群") || strings.HasPrefix(arg, "请帮我") {
		return true
	}
	if strings.Contains(first, "@") {
		return false
	}
	prose := strings.ContainsAny(arg, "。！？") || strings.Contains(arg, "负责") || strings.Contains(arg, "联调")
	if !strings.Contains(arg, "\n") && !(utf8.RuneCountInString(arg) >= 10 && prose) {
		return false
	}
	_, err := b.resolveProject(b.config(), first)
	return err != nil
}

func (b *Bot) handleStructuredInit(ctx context.Context, msg *wecom.IncomingMessage, spec *structuredInitSpec) string {
	return b.runInitPlan(ctx, msg, spec, nil)
}

func (b *Bot) runInitPlan(ctx context.Context, msg *wecom.IncomingMessage, spec *structuredInitSpec, draft *contextDraft) string {
	cfg := b.config()

	if spec.invalid != "" {
		return "❌ " + spec.invalid + "未修改群配置。"
	}
	// Validate the complete request before changing files or database state.
	var targetRole string
	if spec.roleRaw != "" {
		targetRole = config.NormalizeRole(spec.roleRaw)
		if targetRole == "" {
			return fmt.Sprintf("❌ 无效视角 `%s`（可选：`dev` 研发 / `pm` 产品 / `qa` 测试）。", spec.roleRaw)
		}
	}

	var selection agent.Selection
	if spec.agentRaw != "" {
		var err error
		selection, err = b.engine.ParseSelection(spec.agentRaw)
		if err != nil {
			return "❌ " + err.Error() + "，未修改群配置。"
		}
	}

	mode := cfg.NativeGroupMode()
	if msg.ChatType != "group" {
		mode = ""
	}
	if mode != "" && spec.agentRaw != "" {
		name := selection.Agent
		if name == "" {
			name = b.effectiveAgent(nil, msg.BotName)
		}
		if !b.engine.Capabilities(name).SupportsNativeGroup {
			return "该引擎不支持原生群模式，请用 /agent 查看可用引擎。未修改群配置。"
		}
	}
	resolvedProjects := make([]initProjectEntry, 0, len(spec.projects))
	branchCount := 0
	seen := make(projectBranches)
	for _, p := range spec.projects {
		if p.branch != "" {
			if !validInitBranch(p.branch) {
				return "❌ 分支名不明确或格式有误，请使用 repo@branch。未修改群配置。"
			}
			branchCount++
		}
		repoPath, err := b.resolveProject(cfg, p.alias)
		if err != nil {
			return "❌ " + err.Error() + "，未修改群配置。"
		}
		if p.repo != "" && projectBindingKey(p.repo) != projectBindingKey(repoPath) {
			return "仓库别名指向已变化，请重新核对项目。"
		}
		if err := seen.add(repoPath, p.branch); err != nil {
			return "❌ " + p.alias + " " + err.Error() + "未修改群配置。"
		}
		p.repo = repoPath
		resolvedProjects = append(resolvedProjects, p)
	}

	var detectedEnv string
	if spec.envRaw != "" {
		el := strings.ToLower(strings.TrimSpace(spec.envRaw))
		if el == "clear" || el == "none" || el == "无" || el == "清除" {
			spec.envRaw = ""
		} else if key := environmentKey(cfg, spec.envRaw); key != "" {
			detectedEnv = key
		} else if single := detectSingleEnvironment(cfg, spec.envRaw); single != "" {
			detectedEnv = single
		} else if mode != "" && !spec.legacy && nativeEnvironmentName(spec.envRaw) != "" {
			detectedEnv = nativeEnvironmentName(spec.envRaw)
		} else if !spec.legacy || len(extractExplicitEnvTargets(spec.envRaw)) > 1 || len(selectScopedMCP(cfg, spec.envRaw)) > 0 {
			return "❌ 无法确定唯一环境。请填写一个已配置的环境名或 SIT 编号，清空用 clear。未修改群配置。"
		}
	}

	if spec.preview {
		spec.projects = resolvedProjects
		if draft != nil && draft.open && mode != "" && spec.agentRaw == "" && !b.engine.Capabilities(b.effectiveAgent(draft.group, msg.BotName)).SupportsNativeGroup {
			return "当前引擎不支持原生群模式，请先用 /agent 切换。"
		}
		if draft == nil {
			preview := spec.formatPreview(targetRole, selection)
			if msg.ChatType != "group" {
				return preview
			}
			var err error
			draft, err = b.newDraft(msg, true)
			if err != nil {
				return "无法读取本群设置。"
			}
			return b.rememberDraft(msg, draft, *spec, preview)
		}
		return b.rememberDraft(msg, draft, *spec, draft.preview(spec, detectedEnv))
	}
	if draft != nil && draft.keepBindings {
		return b.commitBackground(ctx, msg, draft, detectedEnv)
	}
	if _, err := b.ws.EnsureGroupLayout(msg.ChatID); err != nil {
		return "创建群目录失败：" + err.Error()
	}

	// 2. Bind detached worktrees for every branched project (outside room.mu).
	type boundProject struct {
		entry  initProjectEntry
		wtDir  string
		syncOK bool
		commit string
		subj   string
	}
	bound := make([]boundProject, 0, len(resolvedProjects))
	var op *projectSync
	for _, p := range resolvedProjects {
		bp := boundProject{entry: p}
		if p.branch != "" {
			if op == nil {
				var err error
				op, err = b.beginProjectSync(ctx, msg, cfg)
				if err != nil {
					return err.Error()
				}
				defer op.close()
				if branchCount > 1 {
					for _, target := range resolvedProjects {
						if target.branch == "" || workspace.BranchExistsInRepo(op.ctx, target.repo, target.branch) {
							continue
						}
						if op.ctx.Err() != nil {
							return "⏹️ 分支检查已取消或超时，未修改群配置。"
						}
						return fmt.Sprintf("❌ 无法确认分支 `%s@%s`，请检查分支名和仓库访问权限。未同步工作树或修改群配置。", target.alias, target.branch)
					}
				}
			}
			if mode != "" {
				if err := b.ws.CleanBranchWorktree(op.ctx, msg.ChatID, p.repo, p.branch); err != nil {
					return "初始化失败，无法确认工作树状态：" + err.Error()
				}
			}
			wtDir, sres, wtErr := b.ws.EnsureWorktree(op.ctx, msg.ChatID, p.repo, p.branch)
			if wtErr != nil {
				if errors.Is(op.ctx.Err(), context.Canceled) {
					return "⏹️ 初始化分支同步已取消。"
				}
				note := ""
				if len(bound) > 0 && branchCount > 1 {
					note = " 群绑定未更改，已同步的工作树可能已刷新。"
				}
				return fmt.Sprintf("❌ 初始化项目 `%s` @ `%s` worktree 失败：%v%s", p.alias, p.branch, wtErr, note)
			}
			bp.wtDir = wtDir
			bp.syncOK = true
			bp.commit = sres.Commit
			bp.subj = sres.Subject
		}
		bound = append(bound, bp)
	}

	// Recheck the in-flight operation under the same lock as the commit.
	room := b.room(msg.ChatID)
	room.mu.Lock()
	if op != nil {
		if err := op.verify(b, msg); err != nil {
			room.mu.Unlock()
			return err.Error()
		}
	}
	if ctx.Err() != nil || cfg != b.config() || !b.IsAdmin(msg.UserID) {
		room.mu.Unlock()
		return "初始化已取消或权限已变化，未修改群配置。"
	}
	if draft != nil && (!draft.ownedBy(msg) || !draft.current(b, msg.ChatID)) {
		room.mu.Unlock()
		return draftChanged
	}
	// Preserve the legacy first-time "/init <群名>" shortcut only when it
	// cannot overwrite an existing room or a binding created concurrently.
	if spec.groupLabel {
		if g, err := b.store.GetGroup(msg.ChatID); err != nil || g != nil {
			room.mu.Unlock()
			return "无法确定项目。未修改群配置。只设置背景请发 /init background: 群说明。"
		}
	}
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		room.mu.Unlock()
		return "初始化失败：" + err.Error()
	}
	if mode != "" && spec.agentRaw == "" && !b.engine.Capabilities(b.effectiveAgent(g, msg.BotName)).SupportsNativeGroup {
		room.mu.Unlock()
		return "当前引擎不支持原生群模式，请用 /agent 切换。未修改群配置。"
	}
	if spec.bare && (g.RepoOriginPath != "" || b.ws.ReadContext(msg.ChatID) != "") {
		reply := b.handleToggleCommand(msg, true)
		room.mu.Unlock()
		return reply + " 原有项目和背景已保留。"
	}
	previous := projects(g)
	prior := contextRevision(cfg, g, b.ws.ReadContext(msg.ChatID))
	if draft != nil {
		prior = draft.prior
	}
	g.Enabled = g.Enabled || draft == nil || draft.open
	g.RepoAlias = ""
	g.RepoOriginPath = ""
	g.Branch = ""
	g.WorktreePath = ""
	g.RelatedDirs = nil
	g.Projects = nil

	if len(bound) > 0 {
		first := bound[0]
		g.RepoAlias = first.entry.alias
		g.RepoOriginPath = first.entry.repo
		g.Branch = first.entry.branch
		g.WorktreePath = first.wtDir
		for _, extra := range bound[1:] {
			if extra.wtDir != "" {
				g.Projects = append(g.Projects, store.Project{
					Alias:  extra.entry.alias,
					Repo:   extra.entry.repo,
					Branch: extra.entry.branch,
					Dir:    extra.wtDir,
				})
			} else {
				g.RelatedDirs = append(g.RelatedDirs, extra.entry.repo)
			}
		}
	}
	g.LastSyncAt = 0
	if op != nil {
		g.LastSyncAt = time.Now().Unix()
	}
	if spec.agentRaw != "" {
		g.Agent, g.Model, g.Effort = selection.Agent, selection.Model, selection.Effort
	}
	if targetRole != "" {
		g.Role = targetRole
	}
	// Replacing the project context also retires the previous default
	// environment. Never silently attach a new project to a stale data source.
	g.DefaultEnv = detectedEnv

	projSummaries := make([]workspace.ProjectSummary, 0, len(bound))
	for _, bp := range bound {
		projSummaries = append(projSummaries, workspace.ProjectSummary{
			Alias:  bp.entry.alias,
			Branch: bp.entry.branch,
		})
	}
	ctxMD := b.ws.RenderContextTemplate(workspace.ContextTemplateSpec{
		Projects:   projSummaries,
		Iteration:  spec.iteration,
		EnvNote:    spec.envRaw,
		Background: spec.background,
		Role:       g.Role,
	})
	if draft != nil && draft.rollback != nil {
		ctxMD = draft.rollback.Text
	}
	if err := b.saveContext(g, ctxMD, prior, true); err != nil {
		room.mu.Unlock()
		return "保存群配置失败：" + err.Error()
	}
	effAgent := b.effectiveAgent(g, msg.BotName)
	effModel := agent.ResolveProfile(cfg.Agents, effAgent, g.Model, g.Effort).Label()
	role := g.Role
	defaultEnv := g.DefaultEnv
	room.mu.Unlock()
	if op != nil {
		b.pruneUnusedWorktrees(ctx, msg.ChatID, g, previous)
	} else {
		b.tryPruneUnusedWorktrees(ctx, msg.ChatID, previous)
	}

	var summary strings.Builder
	if draft != nil && !draft.open {
		return "✅ 本群背景和项目绑定已更新，开关状态保持不变。用 /project list 和 /context 查看。"
	}
	summary.WriteString("✅ **本群初始化完成，已开启研发排查助手**\n")
	if mode != "" {
		summary.WriteString("⚠️ " + mode.Notice() + "\n")
	}
	agentLabel := fmt.Sprintf("`%s`（%s）", effAgent, effModel)
	fmt.Fprintf(&summary, "- 引擎：%s | 视角：`%s`\n", agentLabel, role)
	if len(bound) == 0 {
		snapshot, _ := b.catalog(cfg, false)
		if len(snapshot.Projects) > 0 {
			fmt.Fprintf(&summary, "- 代码范围：发现 %d 个 Git 项目，提问时带上项目名即可。\n", len(snapshot.Projects))
		} else {
			summary.WriteString("- 暂未发现 Git 项目。可先查群文档，或由管理员用 /dir 绑定目录。\n")
		}
	} else {
		var projLines []string
		for _, bp := range bound {
			if bp.syncOK {
				projLines = append(projLines, fmt.Sprintf("`%s` @ `%s`（`%s` %s）", bp.entry.alias, bp.entry.branch, bp.commit, bp.subj))
			} else {
				projLines = append(projLines, fmt.Sprintf("`%s`", bp.entry.alias))
			}
		}
		summary.WriteString("- 绑定项目：" + strings.Join(projLines, "；") + "\n")
	}
	if spec.iteration != "" {
		fmt.Fprintf(&summary, "- 当前迭代：%s\n", spec.iteration)
	}
	if defaultEnv != "" {
		fmt.Fprintf(&summary, "- 默认环境：`%s`\n", strings.ToUpper(defaultEnv))
	} else if spec.envRaw != "" {
		fmt.Fprintf(&summary, "- 环境说明：%s\n", spec.envRaw)
	}
	if spec.background != "" {
		preview := strings.ReplaceAll(spec.background, "\n", " / ")
		fmt.Fprintf(&summary, "- 群背景：%s\n", truncateForLog(preview, 120))
	}
	summary.WriteString("\n**群成员用法**：直接 `@我 + 问题`（支持图文、语音与引用）；换话题发 `@我 /new <question>`，取消发 `@我 /stop`。")
	return summary.String()
}

// Normalize the short form into the same validated plan and commit path.
// Free-form background remains available through /init 背景：... .
func (b *Bot) handleLegacyInit(ctx context.Context, msg *wecom.IncomingMessage, arg string) string {
	first, more, _ := strings.Cut(arg, "\n")
	fields := strings.Fields(first)
	spec := &structuredInitSpec{legacy: true}
	cfg := b.config()
	if len(fields) == 0 {
		spec.bare = true
	} else if _, lookupErr := b.resolveProject(cfg, fields[0]); lookupErr == nil {
		p := initProjectEntry{alias: fields[0]}
		start := 1
		if len(fields) > 1 {
			if fields[1] == "--" {
				start = 2
			} else if !environmentNote(fields[1]) && environmentKey(cfg, fields[1]) == "" {
				p.branch = fields[1]
				start = 2
			}
		}
		spec.projects = []initProjectEntry{p}
		spec.envRaw = strings.TrimSpace(strings.Join(fields[start:], " ") + "\n" + more)
	} else {
		isEnv := environmentNote(fields[0]) || environmentKey(cfg, fields[0]) != ""
		spec.groupLabel = !isEnv && len(fields) == 1 && more == "" && strings.HasSuffix(first, "群")
		// A partial scan cannot rule out a repository. Preserve only explicit
		// numbered environments with an optional group label, never an
		// arbitrary configured alias (e.g. dev) or a branch-like argument.
		partialEnv := errors.Is(lookupErr, errPartialNoCandidate) && numberedEnvironment(fields[0]) != "" &&
			more == "" && (len(fields) == 1 || len(fields) == 2 && strings.HasSuffix(fields[1], "群") && !strings.ContainsAny(fields[1], "/\\@"))
		if !partialEnv && (!errors.Is(lookupErr, errProjectNotFound) || (!isEnv && !spec.groupLabel)) {
			return "❌ " + lookupErr.Error() + "，未修改群配置。只设置背景可发 /init background: 项目说明。"
		}
		spec.envRaw = arg
	}
	return b.handleStructuredInit(ctx, msg, spec)
}
