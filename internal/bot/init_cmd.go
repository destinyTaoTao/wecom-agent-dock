package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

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
}

func formatInitTemplateCard() string {
	return strings.TrimSpace(`📋 **群初始化模板（复制修改后直接发送即可）**

` + "```" + `
/init
项目：repoA@release/1.0，repoB@main
环境：SIT3
迭代：2026Q1 活动联调
视角：dev
引擎：claude
背景：简述本群负责的核心业务、联调入口与注意事项
` + "```" + `

- **项目**：支持逗号/顿号分隔多个 ` + "`仓库@分支`" + ` 或 ` + "`仓库`" + `（带分支自动建独立 git worktree）
- **环境** / **迭代** / **视角**（` + "`dev|pm|qa`" + `）/ **引擎**（` + "`codex|claude|opencode [model]`" + `）/ **背景** 均为可选项
- 也完全兼容单行快捷用法：` + "`/init`" + `、` + "`/init <仓库> <分支> [环境说明]`" + `、` + "`/init <仓库> -- [环境说明]`")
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

	appendField := func(k, v string) {
		switch k {
		case "projects":
			if v != "" {
				projectItems = append(projectItems, v)
			}
		case "env":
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

	// 1. Validate optional role / agent / projects before mutating workspace or DB.
	var targetRole string
	if spec.roleRaw != "" {
		targetRole = config.NormalizeRole(spec.roleRaw)
		if targetRole == "" {
			return fmt.Sprintf("❌ 无效视角 `%s`（可选：`dev` 研发 / `pm` 产品 / `qa` 测试）。", spec.roleRaw)
		}
	}

	var targetAgent, targetModel string
	var setAgent bool
	if spec.agentRaw != "" {
		fields := strings.Fields(spec.agentRaw)
		targetAgent = config.NormalizeAgent(fields[0])
		if targetAgent == "" {
			return fmt.Sprintf("❌ 不支持的引擎 `%s`（可选：`codex`、`claude`、`opencode`）。", fields[0])
		}
		if _, err := b.engine.Get(targetAgent); err != nil {
			return "❌ " + err.Error()
		}
		if len(fields) >= 2 && !strings.EqualFold(fields[1], "default") && fields[1] != "默认" {
			targetModel = fields[1]
		}
		setAgent = true
	}

	resolvedProjects := make([]initProjectEntry, 0, len(spec.projects))
	seenRepo := make(map[string]int, len(spec.projects))
	for _, p := range spec.projects {
		repoPath, ok := cfg.ResolveRepoAlias(p.alias)
		if !ok {
			return fmt.Sprintf("❌ 未找到仓库别名 `%s`，未修改群配置。请核对 `config.yaml` 的 `repos` 或 `project_root`。", p.alias)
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
	clearEnv := false
	if spec.envRaw != "" {
		el := strings.ToLower(strings.TrimSpace(spec.envRaw))
		if el == "clear" || el == "none" || el == "无" || el == "清除" {
			clearEnv = true
			spec.envRaw = ""
		} else if key := environmentKey(cfg, spec.envRaw); key != "" {
			detectedEnv = key
		} else if single := detectSingleEnvironment(cfg, spec.envRaw); single != "" {
			detectedEnv = single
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
	anyWorktree := false
	for _, p := range resolvedProjects {
		bp := boundProject{entry: p}
		if p.branch != "" {
			wtDir, sres, wtErr := b.bindProject(ctx, msg.ChatID, msg.UserID, p.repo, p.branch)
			if wtErr != nil {
				if ctx.Err() == nil && errors.Is(wtErr, context.Canceled) {
					return "⏹️ 初始化分支同步已取消。"
				}
				return fmt.Sprintf("❌ 初始化项目 `%s` @ `%s` worktree 失败：%v", p.alias, p.branch, wtErr)
			}
			bp.wtDir = wtDir
			bp.syncOK = true
			bp.commit = sres.Commit
			bp.subj = sres.Subject
			anyWorktree = true
		}
		bound = append(bound, bp)
	}

	// 3. Commit group record and render structured CONTEXT.md atomically.
	room := b.room(msg.ChatID)
	room.mu.Lock()
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		room.mu.Unlock()
		return "初始化失败：" + err.Error()
	}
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
	if anyWorktree {
		g.LastSyncAt = time.Now().Unix()
	}
	if setAgent {
		g.Agent = targetAgent
		g.Model = targetModel
	}
	if targetRole != "" {
		g.Role = targetRole
	}
	if clearEnv {
		g.DefaultEnv = ""
	} else if detectedEnv != "" {
		g.DefaultEnv = detectedEnv
	}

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
	hash, err := b.ws.WriteContext(msg.ChatID, ctxMD)
	if err != nil {
		room.mu.Unlock()
		return "写入 CONTEXT.md 失败：" + err.Error()
	}
	g.ContextHash = hash
	if err := b.replaceWorkspace(g); err != nil {
		room.mu.Unlock()
		return "保存群配置失败：" + err.Error()
	}
	effAgent := b.effectiveAgent(g, msg.BotName)
	effModel := g.Model
	role := g.Role
	defaultEnv := g.DefaultEnv
	room.mu.Unlock()

	var summary strings.Builder
	summary.WriteString("✅ **本群初始化完成，已开启研发排查助手**\n")
	agentLabel := fmt.Sprintf("`%s`", effAgent)
	if effModel != "" {
		agentLabel = fmt.Sprintf("`%s`（%s）", effAgent, effModel)
	}
	fmt.Fprintf(&summary, "- 引擎：%s | 视角：`%s`\n", agentLabel, role)
	if len(bound) == 0 {
		summary.WriteString("- 代码范围：默认项目库（按需自动定位）\n")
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

func (b *Bot) handleLegacyInit(ctx context.Context, msg *wecom.IncomingMessage, arg string) string {
	// Parse first line tokens to detect `<repo> [branch] [envNote]`.
	// Bare `/init` initializes with auto-discovery under project_root and opens the group immediately.
	firstLine, restLines, _ := strings.Cut(arg, "\n")
	fields := strings.Fields(firstLine)

	var repoAlias, repoPath, branch, worktreePath, envNote string
	var syncNote string

	if len(fields) >= 1 {
		if resolved, ok := b.config().ResolveRepoAlias(fields[0]); ok {
			repoAlias = fields[0]
			repoPath = resolved
			if len(fields) >= 2 && fields[1] != "--" && !environmentNote(fields[1]) {
				branch = fields[1]
				noteFirst := strings.Join(fields[2:], " ")
				envNote = strings.TrimSpace(noteFirst + "\n" + restLines)
			} else {
				noteFirst := strings.TrimPrefix(strings.Join(fields[1:], " "), "--")
				envNote = strings.TrimSpace(noteFirst + "\n" + restLines)
			}
		} else {
			envNote = arg
		}
	}

	if _, err := b.ws.EnsureGroupLayout(msg.ChatID); err != nil {
		return "创建群目录失败：" + err.Error()
	}

	if repoPath != "" && branch != "" {
		wtPath, sres, wtErr := b.bindProject(ctx, msg.ChatID, msg.UserID, repoPath, branch)
		if wtErr != nil {
			if ctx.Err() == nil && errors.Is(wtErr, context.Canceled) {
				return "⏹️ 初始化分支同步已取消。"
			}
			return fmt.Sprintf("❌ 初始化分支 worktree 失败：%v", wtErr)
		}
		worktreePath = wtPath
		syncNote = fmt.Sprintf("（已同步 `%s` %s）", sres.Commit, sres.Subject)
	}

	room := b.room(msg.ChatID)
	room.mu.Lock()
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		room.mu.Unlock()
		return "初始化失败：" + err.Error()
	}
	g.Enabled = true
	g.RepoAlias = repoAlias
	g.RepoOriginPath = repoPath
	g.Branch = branch
	g.WorktreePath = worktreePath
	g.RelatedDirs = nil
	g.Projects = nil
	if worktreePath != "" {
		g.LastSyncAt = time.Now().Unix()
	}
	if detectedEnv := detectSingleEnvironment(b.config(), envNote); detectedEnv != "" {
		g.DefaultEnv = detectedEnv
	}

	ctxMD := b.ws.DefaultContextTemplate(repoAlias, branch, envNote)
	hash, err := b.ws.WriteContext(msg.ChatID, ctxMD)
	if err != nil {
		room.mu.Unlock()
		return "写入 CONTEXT.md 失败：" + err.Error()
	}
	g.ContextHash = hash
	if err := b.replaceWorkspace(g); err != nil {
		room.mu.Unlock()
		return "保存群配置失败：" + err.Error()
	}
	effAgent := b.effectiveAgent(g, msg.BotName)
	role := g.Role
	defaultEnv := g.DefaultEnv
	room.mu.Unlock()

	var summary strings.Builder
	summary.WriteString("✅ **本群初始化完成，已开启研发排查助手**\n")
	summary.WriteString(fmt.Sprintf("- 引擎：`%s` | 视角：`%s`\n", effAgent, role))
	if worktreePath != "" {
		summary.WriteString(fmt.Sprintf("- 绑定分支：`%s` @ `%s` %s\n", repoAlias, branch, syncNote))
	} else if repoAlias != "" {
		summary.WriteString(fmt.Sprintf("- 绑定仓库：`%s`\n", repoAlias))
	} else {
		summary.WriteString("- 代码范围：默认项目库（按需自动定位）\n")
	}
	if envNote != "" {
		summary.WriteString(fmt.Sprintf("- 群背景：%s\n", strings.ReplaceAll(envNote, "\n", " / ")))
	}
	if defaultEnv != "" {
		summary.WriteString(fmt.Sprintf("- 默认环境：`%s`\n", strings.ToUpper(defaultEnv)))
	}
	summary.WriteString("\n**群成员用法**：直接 `@我 + 问题`（支持图文、语音与引用）；换话题发 `@我 新问题 <问题>`，取消发 `@我 取消`。")
	return summary.String()
}
