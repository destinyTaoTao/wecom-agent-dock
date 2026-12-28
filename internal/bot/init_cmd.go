package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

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
}

func formatInitTemplateCard() string {
	return "📋 **初始化本群**\n请复制下面一整段，替换示例，删掉不需要的行再发给我。\n\n" +
		"```\n/init\n" +
		"项目：orders@release/1.0，payments@main\n" +
		"环境：SIT3\n" +
		"迭代：订单重试和支付回调联调\n" +
		"视角：dev\n" +
		"引擎：codex gpt-6.2-sol high\n" +
		"背景：重点核对重复下单、支付超时和退款规则。\n```\n\n" +
		"项目可以写 `仓库@分支` 或 `仓库`。环境填已配置的名称或 SIT 编号。\n" +
		"引擎格式为 `引擎 [模型] [推理强度]`，视角可选 `dev`、`pm`、`qa`。\n" +
		"只开群发 `/init`，只绑一个分支发 `/init orders main`。重新填模板会替换原有项目和背景。"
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
	var hasProjects, hasEnv bool
	var bgLines []string
	curKey := ""

	appendField := func(k, v string) {
		switch k {
		case "projects":
			hasProjects = true
			if v != "" {
				projectItems = append(projectItems, v)
			}
		case "env":
			hasEnv = true
			if v != "" {
				if spec.envRaw != "" {
					spec.envRaw += " " + v
				} else {
					spec.envRaw = v
				}
			}
		case "iteration":
			if v != "" {
				if spec.iteration != "" {
					spec.iteration += " " + v
				} else {
					spec.iteration = v
				}
			}
		case "role":
			if v != "" {
				spec.roleRaw = v
			}
		case "agent":
			if v != "" {
				spec.agentRaw = v
			}
		case "background":
			if v != "" {
				bgLines = append(bgLines, v)
			}
		}
	}

	for _, rawLine := range lines[firstIdx:] {
		if k, v, ok := splitInitKVLine(rawLine); ok {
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
		} else if curKey == "projects" {
			projectItems = append(projectItems, trimmed)
		} else if curKey != "" {
			appendField(curKey, trimmed)
		}
	}

	spec.background = strings.TrimSpace(strings.Join(bgLines, "\n"))
	for _, chunk := range projectItems {
		parts := strings.FieldsFunc(chunk, func(r rune) bool {
			return r == ',' || r == '，' || r == '、' || r == ';' || r == '；'
		})
		for _, item := range parts {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			var alias, branch string
			if left, right, hasAt := strings.Cut(item, "@"); hasAt {
				alias = strings.TrimSpace(left)
				branch = strings.TrimSpace(right)
				if alias == "" || branch == "" {
					spec.invalid = "仓库和分支都需要填写。只绑定仓库时请去掉 @。"
				}
			} else if toks := strings.Fields(item); len(toks) == 2 {
				alias = toks[0]
				branch = toks[1]
			} else {
				alias = item
			}
			if alias != "" {
				spec.projects = append(spec.projects, initProjectEntry{
					alias:  alias,
					branch: branch,
				})
			}
		}
	}
	if hasEnv && spec.envRaw == "" {
		spec.invalid = "环境不能为空。请填写环境名或 clear。"
	}
	if hasProjects && len(spec.projects) == 0 {
		spec.invalid = "请填写项目名，或删去项目这一行。"
	}
	return spec, true
}

func (b *Bot) handleInitCommand(ctx context.Context, msg *wecom.IncomingMessage, arg string) string {
	arg = strings.TrimSpace(arg)
	low := strings.ToLower(arg)
	if low == "模板" || low == "template" {
		return formatInitTemplateCard()
	}
	if spec, ok := parseStructuredInit(arg); ok {
		return b.handleStructuredInit(ctx, msg, spec)
	}
	return b.handleLegacyInit(ctx, msg, arg)
}

func (b *Bot) handleStructuredInit(ctx context.Context, msg *wecom.IncomingMessage, spec *structuredInitSpec) string {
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
	seenRepo := make(map[string]int, len(spec.projects))
	for _, p := range spec.projects {
		repoPath, err := b.resolveProject(cfg, p.alias)
		if err != nil {
			return "❌ " + err.Error() + "，未修改群配置。"
		}
		normKey := strings.ToLower(repoPath)
		if prevIdx, dup := seenRepo[normKey]; dup {
			if resolvedProjects[prevIdx].branch != p.branch {
				return fmt.Sprintf("❌ 同一仓库 `%s` 不能同时绑定多个分支（`%s` vs `%s`）。", p.alias, resolvedProjects[prevIdx].branch, p.branch)
			}
			continue
		}
		seenRepo[normKey] = len(resolvedProjects)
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
				return fmt.Sprintf("❌ 初始化项目 `%s` @ `%s` worktree 失败：%v", p.alias, p.branch, wtErr)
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
	g.Enabled = true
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
	if err := b.ws.CommitContext(msg.ChatID, ctxMD, func(hash string) error {
		g.ContextHash = hash
		return b.replaceWorkspace(g)
	}); err != nil {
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
	summary.WriteString("✅ **本群初始化完成，已开启研发排查助手**\n")
	if mode != "" {
		summary.WriteString("⚠️ " + mode.Notice() + "\n")
	}
	agentLabel := fmt.Sprintf("`%s`（%s）", effAgent, effModel)
	fmt.Fprintf(&summary, "- 引擎：%s | 视角：`%s`\n", agentLabel, role)
	if len(bound) == 0 {
		snapshot, _ := b.catalog(cfg, false)
		if len(snapshot.Paths) > 0 {
			fmt.Fprintf(&summary, "- 代码范围：发现 %d 个 Git 项目，提问时带上项目名即可。\n", len(snapshot.Paths))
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
	summary.WriteString("\n**群成员用法**：直接 `@我 + 问题`（支持图文、语音与引用）；换话题发 `@我 新问题 <问题>`，取消发 `@我 取消`。")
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
		likelyAlias := strings.Trim(fields[0], "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_.-") == "" || strings.ContainsAny(fields[0], "/\\@")
		likelyBranch := len(fields) > 1 && (fields[1] == "--" || fields[1] == "main" || fields[1] == "master" || strings.Contains(fields[1], "/"))
		if !isEnv && (likelyAlias || likelyBranch) {
			return "❌ " + lookupErr.Error() + "，未修改群配置。只设置背景可发 /init 背景：项目说明。"
		}
		spec.envRaw = arg
	}
	return b.handleStructuredInit(ctx, msg, spec)
}
