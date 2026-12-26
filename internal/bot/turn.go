package bot

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func (b *Bot) executeTurn(
	slotCtx context.Context,
	log *slog.Logger,
	msg *wecom.IncomingMessage,
	g *store.Group,
	capturedEpoch int64,
	effAgent string,
	batch *pendingMedia,
	stream *wecom.StreamResponder,
	audit *store.AuditLog,
	startedAt time.Time,
	isAdmin bool,
	forceFresh bool,
	adminElevated bool,
	elevatedMode string,
) {
	cfg, historicalDropEnvVars := b.configAndDroppedEnvVars()
	room := b.room(msg.ChatID)
	// Hard defense-in-depth: never allow elevation unless caller is an
	// authenticated admin in a group with admin_group_takeover enabled and
	// sent direct text (no voice/quote/media).
	if adminElevated {
		if !isAdmin || !b.IsAdmin(msg.UserID) || msg.ChatType != "group" || !cfg.AdminGroupTakeover || msg.FromVoice || msg.HasQuote || msg.HasMedia() {
			audit.Status = "rejected"
			audit.DurationMS = time.Since(startedAt).Milliseconds()
			_ = b.store.InsertAudit(audit)
			_, _ = stream.Finish(context.Background(), "🔒 管理员接管权限校验未通过，本次高权执行已中止。")
			return
		}
	}
	sessionAgent := effAgent
	if adminElevated {
		sessionAgent = effAgent + ":exec"
		audit.Agent = sessionAgent
		// One-shot /exec must leave zero privileged warm process behind after completion
		// unless an explicit /takeover window is currently active for this admin.
		if elevatedMode == "exec" {
			defer func() {
				if !b.isTakeoverActive(msg.ChatID, msg.UserID) {
					b.evictExecSessions(msg.ChatID, msg.UserID)
				}
			}()
		}
	}
	// Limit invalidation to changes in the actual access policy. A model-only
	// reload must not discard an answer that has already been computed.
	sameAccess := func() bool {
		current := b.config()
		if current == cfg {
			return true
		}
		if current.GroupMode != cfg.GroupMode || !reflect.DeepEqual(current.Access, cfg.Access) {
			return false
		}
		if !slices.Equal(current.DelegableSkills, cfg.DelegableSkills) ||
			!slices.Equal(current.PrivilegedSkills, cfg.PrivilegedSkills) ||
			!slices.Equal(current.TrustedSkillExcludePrefixes, cfg.TrustedSkillExcludePrefixes) {
			return false
		}
		if adminElevated && !current.AdminGroupTakeover {
			return false
		}
		return true
	}
	finish := func(status, text string) {
		audit.Status = status
		audit.DurationMS = time.Since(startedAt).Milliseconds()
		_ = b.store.InsertAudit(audit)
		_, _ = stream.Finish(context.Background(), text)
	}
	valid := func() (*store.Group, bool) {
		latest, err := b.store.GetGroup(msg.ChatID)
		if err != nil || latest == nil || slotCtx.Err() != nil || latest.Epoch != capturedEpoch || !sameAccess() {
			return nil, false
		}
		curAdmin := b.IsAdmin(msg.UserID)
		if curAdmin != isAdmin {
			return nil, false
		}
		if adminElevated {
			if !curAdmin || !b.config().AdminGroupTakeover {
				return nil, false
			}
			if elevatedMode == "takeover" && !b.isTakeoverActive(msg.ChatID, msg.UserID) {
				return nil, false
			}
		}
		if !curAdmin && !b.allowBotUser(msg.BotName, msg.UserID) {
			return nil, false
		}
		if msg.ChatType != "group" {
			if !b.allowDM(msg.UserID, curAdmin) {
				return nil, false
			}
		} else if !curAdmin && (!latest.Enabled || !b.allowGroupMember(latest, msg.UserID)) {
			return nil, false
		}
		return latest, true
	}
	var ok bool
	if g, ok = valid(); !ok {
		finish("cancelled", "会话或权限已变更，本次任务已取消。")
		return
	}
	timeout := time.Duration(cfg.Concurrency.TurnTimeoutSeconds) * time.Second
	// Keep stale requests from starting, but give an admitted turn its full
	// execution budget. The WeCom stream window still starts on receipt.
	waited := time.Since(startedAt)
	if waited >= timeout {
		finish("timeout", "排队等待超时，尚未调用模型，请稍后重试。")
		return
	}
	turnCtx, cancel := context.WithTimeout(slotCtx, timeout)
	log = log.With("queue_ms", waited.Milliseconds())
	log.Info("turn started", "agent", effAgent)
	defer cancel()
	if batch != nil {
		msg.Text = batch.take(turnCtx)
		audit.Prompt = truncateForLog(b.replyText(msg.Text, false), 1000)
	}
	if turnCtx.Err() != nil {
		finish("cancelled", "任务已取消或等待附件超时。")
		return
	}
	if err := msg.LoadMedia(turnCtx); err != nil {
		if turnCtx.Err() != nil {
			finish("cancelled", "附件处理已取消或超时。")
			return
		}
		finish("error", err.Error())
		return
	}
	staged, err := b.ws.StageAttachments(msg.ChatID, msg.MsgID, msg.Images, msg.Files)
	if err != nil {
		finish("error", "附件保存失败，请重新发送。")
		return
	}

	access := b.member(turnCtx, cfg, msg, isAdmin)
	if turnCtx.Err() != nil || !sameAccess() {
		finish("cancelled", "会话或权限已变更，本次任务已取消。")
		return
	}
	replyText := func(text string) string {
		return b.replyText(text, access.raw && sameAccess() && b.IsAdmin(msg.UserID) == isAdmin && slotCtx.Err() == nil)
	}
	// A recovery command participates in the same FIFO and authorization checks.
	recoverCmd := strings.TrimSpace(msg.Text)
	resumeOnly := false
	if !forceFresh && !msg.HasMedia() && !msg.HasQuote && !msg.FromVoice && (recoverCmd == "/last" || recoverCmd == "/continue" || recoverCmd == "继续") {
		text, pending, err := b.store.Recovery(msg.ChatID, msg.UserID, sessionAgent)
		if err != nil {
			finish("error", "读取历史答案失败。")
			return
		}
		if text != "" && (pending || recoverCmd == "/last") {
			_, err = stream.Finish(slotCtx, "（重发最近一次完整答案，部分内容可能已送达）\n"+replyText(text))
			if err == nil {
				room.mu.Lock()
				if _, ok := valid(); ok {
					_ = b.store.ConfirmRecovery(msg.ChatID, msg.UserID, sessionAgent)
				}
				room.mu.Unlock()
			}
			audit.Status = "command"
			if err != nil {
				audit.Status = "delivery_unknown"
			}
			_ = b.store.InsertAudit(audit)
			return
		}
		if recoverCmd == "/last" {
			finish("command", "近 30 分钟没有可重发的答案。")
			return
		}
		resumeOnly = true
		msg.Text = "继续上次排查。先核实已完成的步骤和未知结果，禁止重做任何写操作。"
	}

	// Refresh only with exclusive access; keep the exact checked commits stable
	// across the model call. Concurrent turns may share a verified checkout.
	// Elevated admin takeover turns never touch or lock shared detached worktrees.
	refs := ""
	locked := false
	release := func() {
		if locked {
			room.code.RUnlock()
			locked = false
		}
	}
	defer release()
	if !adminElevated && len(projects(g)) > 0 {
		ttl := time.Duration(cfg.Sync.TTLMinutes) * time.Minute
		if ttl > 0 && (g.LastSyncAt == 0 || time.Since(time.Unix(g.LastSyncAt, 0)) >= ttl) {
			stream.UpdateStage("正在同步项目分支…")
			var syncErr error
			validNow := true
			if room.code.TryLock() {
				var needSync bool
				var syncList []store.Project
				room.mu.Lock()
				fresh, ok := valid()
				if !ok {
					validNow = false
				} else if fresh.LastSyncAt == 0 || time.Since(time.Unix(fresh.LastSyncAt, 0)) >= ttl {
					needSync = true
					syncList = projects(fresh)
				}
				room.mu.Unlock()

				if needSync {
					syncCtx, stop := context.WithTimeout(turnCtx, 45*time.Second)
					_, syncErr = b.syncProjectList(syncCtx, msg.ChatID, syncList, true)
					stop()
					if syncErr == nil {
						room.mu.Lock()
						if _, ok := valid(); ok {
							syncErr = b.store.UpdateGroupLastSync(msg.ChatID, time.Now().Unix())
						} else {
							validNow = false
						}
						room.mu.Unlock()
					}
				}
				room.code.Unlock()
			} else {
				// Concurrent turn is actively reading this checkout; reuse
				// the verified snapshot instead of aborting this user's turn.
				log.Info("skipping automatic ttl sync while another turn reads worktree")
			}
			if !validNow {
				finish("cancelled", "会话已变更。")
				return
			}
			if syncErr != nil {
				if slotCtx.Err() != nil {
					finish("cancelled", "⏹️ 本次排查已停止。")
					return
				}
				finish("error", "分支同步失败，已停止排查。"+b.replyText(syncErr.Error(), false))
				return
			}
		}
		room.code.RLock()
		locked = true
		refs, err = b.syncProjectList(turnCtx, msg.ChatID, projects(g), false)
		if err != nil {
			if slotCtx.Err() != nil {
				finish("cancelled", "⏹️ 本次排查已停止。")
				return
			}
			finish("error", "无法核对工作树，请重新同步。")
			return
		}
	}
	if _, ok := valid(); !ok {
		finish("cancelled", "会话已变更。")
		return
	}

	// Resolve work directory and group context bundle before session boundary
	// calculation so path/policy/grant boundaries are exact and CONTEXT.md / FAQ.md /
	// docs/ are read in a single pass.
	var workDir string
	if adminElevated {
		expected := g.RepoOriginPath
		if expected == "" {
			expected = cfg.ProjectRoot
		}
		if expected != "" {
			if info, statErr := os.Stat(expected); statErr == nil && info.IsDir() {
				workDir = expected
			}
		}
		if workDir == "" {
			finish("error", "高权接管工作目录不可用（已跳过共享 worktree），请联系管理员检查仓库路径或 project_root。")
			return
		}
	} else {
		workDir = b.resolveGroupWorkDir(g)
		expected := g.WorktreePath
		if expected == "" {
			expected = g.RepoOriginPath
		}
		if expected == "" {
			expected = cfg.ProjectRoot
		}
		if expected == "" || workDir != expected {
			finish("error", "指定工作目录不可用，请联系管理员检查项目绑定。")
			return
		}
	}
	workDir, err = filepath.Abs(workDir)
	if err != nil {
		finish("error", "工作目录无效。")
		return
	}
	groupDir, err := filepath.Abs(b.ws.GroupDir(msg.ChatID))
	if err != nil || os.MkdirAll(groupDir, 0700) != nil {
		finish("error", "群目录不可用。")
		return
	}

	var imgPaths, filePaths []string
	if staged != nil {
		imgPaths = staged.ImagePaths
		filePaths = staged.FilePaths
	}
	relatedDirs := append([]string{}, g.RelatedDirs...)
	if adminElevated {
		// Never expose detached worktree directories to elevated write-capable sessions;
		// pass source repository origins for reference instead.
		for _, p := range g.Projects {
			if p.Repo != "" {
				relatedDirs = append(relatedDirs, p.Repo)
			}
		}
	} else {
		for _, p := range g.Projects {
			relatedDirs = append(relatedDirs, p.Dir)
		}
	}
	// GroupDir already encloses groups/<chat>/tmp/<msgid>; omit per-message
	// staged.Dir from ExtraDirs so attachment turns do not churn warm-session fingerprints.
	extraDirs := append([]string{}, relatedDirs...)

	// Collect original business repo paths strictly for write protection (never
	// passed to CLI --add-dir read expansion): bound main repo, bound extra
	// project repos, and configured repo aliases.
	var protectedDirs []string
	protectedSeen := map[string]struct{}{}
	addProtected := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if abs, aerr := filepath.Abs(p); aerr == nil {
			p = filepath.Clean(abs)
		}
		key := strings.ToLower(filepath.ToSlash(p))
		if _, ok := protectedSeen[key]; ok {
			return
		}
		protectedSeen[key] = struct{}{}
		protectedDirs = append(protectedDirs, p)
	}
	addProtected(g.RepoOriginPath)
	for _, p := range projects(g) {
		addProtected(p.Repo)
	}
	for _, repoPath := range cfg.Repos {
		addProtected(repoPath)
	}
	sort.Strings(protectedDirs)

	caps := b.engine.Capabilities(effAgent)
	scopedTurn := (msg.ChatType == "group" && !adminElevated) || !isAdmin
	trustedGroup := !adminElevated && cfg.IsTrustedGroupMode() && msg.ChatType == "group" && caps.SupportsTrustedGroup

	var grantedSkills []string
	if trustedGroup {
		grantedSkills = b.effectiveGrantedSkills(cfg, msg.ChatID, msg.UserID)
	}

	// Single-pass disk read for CONTEXT.md, FAQ.md, docs/ filenames, and unified hash.
	ctxBundle := b.ws.ReadContextBundle(msg.ChatID)
	contextMD := ctxBundle.ContextMD
	faqMD := ctxBundle.FAQMD

	// A broad implicit Glob from the multi-repo root can take tens of seconds.
	// Keep explicit cross-project reads, and provide a shallow directory index.
	var projectNames []string
	if scopedTurn && g.RepoAlias == "" && g.RepoOriginPath == "" && g.WorktreePath == "" &&
		caps.UseGroupDirWhenUnbound {
		if entries, e := os.ReadDir(workDir); e == nil {
			for _, entry := range entries {
				name := entry.Name()
				if entry.IsDir() && !strings.HasPrefix(name, ".") && len(name) <= 80 && strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.") == "" {
					projectNames = append(projectNames, name)
					if len(projectNames) == 60 {
						break
					}
				}
			}
		}
		extraDirs = append(extraDirs, workDir)
		workDir = groupDir
	}

	// Step B: Smart session lookup (idle TTL + turn-cap rotation).
	// Git refs are intentionally excluded from boundary so new commits on a
	// bound branch trigger contextChanged=true without evicting the warm pool
	// or dropping ThreadID. Only path, security policy, role/access, or skill
	// delegation changes invalidate boundary.
	sessionKey := store.SessionKey(msg.ChatID, msg.UserID, sessionAgent)
	if adminElevated {
		b.recordExecSession(msg.ChatID, msg.UserID, sessionKey)
	}
	if forceFresh {
		b.engine.EvictUser(msg.ChatID, msg.UserID)
		if _, err := b.store.DeleteUserSessions(msg.ChatID, msg.UserID); err != nil {
			finish("error", "清空会话失败，未执行新问题。")
			return
		}
		log.Info("inline reset cleared session before fresh turn")
	}
	sess, err := b.store.GetSession(msg.ChatID, msg.UserID, sessionAgent)
	if err != nil {
		finish("error", "读取会话失败。")
		return
	}
	threadID := ""
	contextChanged := false
	var previous turnRoute
	sortedRelated := slices.Clone(relatedDirs)
	sort.Strings(sortedRelated)
	policy, _ := json.Marshal([]any{
		cfg.ReadOnlyMCP,
		cfg.ReadOnlySkills,
		cfg.ReadOnlySkillTriggers,
		sortedStringsCopy(cfg.TrustedSkillExcludePrefixes),
		sortedStringsCopy(cfg.PrivilegedSkills),
		sortedStringsCopy(cfg.DelegableSkills),
		grantedSkills,
		sortedStringsCopy(cfg.TrustedStateDirs),
		sortedStringsCopy(cfg.TrustedDropEnvVars),
		cfg.Agents.Claude.AdminInjectReadOnlyMCP,
		access.role,
		access.raw,
		trustedGroup,
		adminElevated,
		caps.SupportsScopedMCP,
		caps.SupportsTrustedGroup,
		g.DefaultEnv,
		sortedRelated,
	})
	boundary := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("v7:%v:%v:%v:%s:%s:%s:%s:%s", isAdmin, msg.ChatType == "group", adminElevated, cfg.ProjectRoot, workDir, g.RepoOriginPath, g.Model, policy))))
	role := g.Role
	if access.role == "dev" || access.role == "qa" || access.role == "pm" {
		role = access.role
	}
	refsHash := fmt.Sprintf("%x", sha256.Sum256([]byte(refs)))[:16]
	curBaseHash := boundary + ":" + role + ":" + ctxBundle.Hash
	curHash := curBaseHash + ":" + refsHash
	if sess != nil && !strings.HasPrefix(sess.ContextHash, boundary+":") {
		b.engine.EvictSession(sessionKey)
		sess = nil
	}
	if sess != nil && sess.ThreadID != "" {
		idleExpired := cfg.Sync.SessionIdleMinutes > 0 &&
			!msg.HasQuote &&
			time.Since(time.Unix(sess.LastActiveAt, 0)) > time.Duration(cfg.Sync.SessionIdleMinutes)*time.Minute
		turnsExceeded := cfg.Sync.SessionMaxTurns > 0 &&
			sess.TurnCount >= int64(cfg.Sync.SessionMaxTurns)
		if !idleExpired && !turnsExceeded {
			threadID = sess.ThreadID
			storedHash, routeJSON, _ := strings.Cut(sess.ContextHash, "\n")
			contextChanged = storedHash != curHash
			sameBase := storedHash == curBaseHash || strings.HasPrefix(storedHash, curBaseHash+":")
			if sameBase && routeJSON != "" {
				if json.Unmarshal([]byte(routeJSON), &previous) != nil {
					previous = turnRoute{}
				}
			}
		} else {
			log.Info("auto-rotating session for freshness",
				"agent", sessionAgent, "idle_expired", idleExpired, "turns", sess.TurnCount)
			b.engine.EvictSession(sessionKey)
		}
	}

	if resumeOnly && (threadID == "" || time.Since(time.Unix(sess.LastActiveAt, 0)) > 30*time.Minute) {
		finish("command", "近 30 分钟没有可安全续接的线程，未重新执行原任务。")
		return
	}
	relatedGroupQA := ""
	if msg.ChatType == "group" && !adminElevated {
		relatedGroupQA = b.findRelatedGroupQA(msg.ChatID, msg.UserID, msg.Text, msg.QuoteText)
	}

	var index strings.Builder
	var currentSkill string
	var activeEnvNote string
	var turnMCP map[string]config.ReadOnlyServer
	var dropEnvVars []string
	var skillDirs []string
	if scopedTurn {
		dropEnvVars = mergeDropEnvVars(historicalDropEnvVars, cfg.TrustedDropEnvVars)
		groupFallback := contextMD + "\n" + g.Branch
		var names []string
		for name := range cfg.ReadOnlySkills {
			names = append(names, name)
		}
		sort.Strings(names)
		name := selectTurnSkill(msg.Text, names, cfg.ReadOnlySkillTriggers)
		rr := selectRouteWithEnvCaps(cfg, g.DefaultEnv, groupFallback, msg.Text, previous, name, resumeOnly, caps.SupportsScopedMCP)
		turnMCP = rr.MCP
		name = rr.Skill
		activeEnvNote = rr.EnvNote
		// Keep routing metadata in the same atomic session write, including timed-out turns.
		// Only store canonical server names, skill names, and normalized env IDs.
		route := turnRoute{
			Servers:     rr.ScopedServers,
			MissingEnvs: rr.MissingEnvs,
			Skill:       name,
		}
		raw, _ := json.Marshal(route)
		curHash += "\n" + string(raw)
		if name != "" {
			if content, err := loadTurnSkill(cfg.DataDir, name, trustedGroup); err == nil {
				currentSkill = content
				log.Info("skill loaded", "skill", name)
			} else {
				log.Warn("skill unavailable", "skill", name)
				finish("error", "本轮匹配的技能文档不可读取，请管理员核对 "+name+"。")
				return
			}
		}
		for _, name := range names {
			dir, skillFile := resolveTurnSkillPath(cfg.DataDir, name, trustedGroup)
			skillDirs = append(skillDirs, dir)
			fmt.Fprintf(&index, "- %s: %s\n", cfg.ReadOnlySkills[name], skillFile)
		}
	} else {
		// Unscoped admin DM / elevated group takeover: preserve native host MCP
		// by default; only inject read_only_mcp for Claude when explicitly opted in.
		if effAgent == "claude" && cfg.Agents.Claude.AdminInjectReadOnlyMCP && len(cfg.ReadOnlyMCP) > 0 {
			turnMCP = cfg.ReadOnlyMCP
		}
		if adminElevated {
			if g.RepoAlias != "" && g.Branch != "" {
				activeEnvNote = fmt.Sprintf("管理员群内高权接管模式：当前工作目录为源仓库 `%s`（未挂载群共享只读 worktree）；群绑定参考分支为 `%s` @ `%s`。", workDir, g.RepoAlias, g.Branch)
			} else if len(g.Projects) > 0 {
				var refsNote []string
				for _, p := range g.Projects {
					refsNote = append(refsNote, fmt.Sprintf("%s@%s", p.Alias, p.Branch))
				}
				activeEnvNote = fmt.Sprintf("管理员群内高权接管模式：当前工作目录 `%s`（未挂载群共享只读 worktree）；群关联分支参考：%s。", workDir, strings.Join(refsNote, "、"))
			}
		}
	}
	req := agent.TurnRequest{
		ReadOnlyMCP:          turnMCP,
		DropEnvVars:          dropEnvVars,
		TrustedGroup:         trustedGroup,
		AdminElevated:        adminElevated,
		SkillExcludePrefixes: cfg.TrustedSkillExcludePrefixes,
		PrivilegedSkills:     cfg.PrivilegedSkills,
		DelegableSkills:      cfg.DelegableSkills,
		GrantedSkills:        grantedSkills,
		DocNames:             ctxBundle.DocNames,
		StateDirs:            cfg.TrustedStateDirs,
		OnPreview:            func(s string) { stream.UpdatePreview(replyText(s)) },
		NoReplay:             resumeOnly,
		Agent:                effAgent,
		SessionKey:           sessionKey,
		ThreadID:             threadID,
		Model:                g.Model,
		WorkDir:              workDir,
		GroupDir:             groupDir,
		ExtraDirs:            extraDirs,
		ProtectedDirs:        protectedDirs,
		SkillDirs:            skillDirs,
		ImagePaths:           imgPaths,
		FilePaths:            filePaths,
		PromptInput: agent.PromptInput{
			ProjectNames:     projectNames,
			CurrentSkill:     currentSkill,
			SkillIndex:       index.String(),
			AdminName:        cfg.AdminDisplayName,
			AdminUserID:      b.primaryAdminUserID(),
			Role:             role,
			OriginalBusiness: access.raw,
			WorkOnly:         cfg.WorkOnlyEnabled(),
			IsGroup:          msg.ChatType == "group",
			IsAdmin:          isAdmin,
			AdminElevated:    adminElevated,
			TrustedGroup:     trustedGroup,
			PrivilegedSkills: cfg.PrivilegedSkills,
			DelegableSkills:  cfg.DelegableSkills,
			GrantedSkills:    grantedSkills,
			DocNames:         ctxBundle.DocNames,
			ContextChanged:   contextChanged,
			GroupDir:         groupDir,
			WorkDir:          workDir,
			ProjectRoot:      cfg.ProjectRoot,
			RepoAlias:        g.RepoAlias,
			Branch:           g.Branch,
			Revisions:        refs,
			RelatedDirs:      relatedDirs,
			ContextMD:        contextMD,
			FAQMD:            faqMD,
			ActiveEnvNote:    activeEnvNote,
			RelatedGroupQA:   relatedGroupQA,
			Question:         msg.Text,
			QuoteText:        msg.QuoteText,
			ImagePaths:       imgPaths,
			FilePaths:        filePaths,
		},
	}

	if adminElevated {
		slog.Warn("admin group elevated turn started",
			"chat", msg.ChatID,
			"user", msg.UserID,
			"agent", sessionAgent,
			"mode", elevatedMode,
			"work_dir", workDir,
		)
	}

	stream.UpdateStage(b.formatWorkingStage(g, effAgent, adminElevated))
	// A new question supersedes a prior automatic recovery suggestion; /last
	// remains available until that earlier answer expires.
	if !resumeOnly {
		_ = b.store.ConfirmRecovery(msg.ChatID, msg.UserID, sessionAgent)
	}

	// Step C: Execute via unified Agent Engine (handles warm pool, fallback, and stale-session retry).
	execStartedAt := time.Now()
	res, runErr := b.engine.RunTurn(turnCtx, req, func(stage string) {
		stream.UpdateStage(replyText(stage))
	})
	release()
	execDuration := time.Since(execStartedAt)
	audit.DurationMS = execDuration.Milliseconds()
	notice := b.contactNotice(cfg)
	if res != nil && res.Grant.Valid() && cfg.Access.WeComCLI != "" && sameAccess() && turnCtx.Err() == nil {
		b.grants.remember(msg.BotName, res.GrantService, res.Grant)
		notice = "\n\n企微 " + res.GrantService + " 权限不足，请管理员私聊机器人发送 /auth。"
	}
	if res != nil && res.ToolCalls > 0 {
		log.Info("tool results", "agent", effAgent, "tools", res.Tools, "calls", res.ToolCalls, "returned", res.ToolReturns, "failed", res.ToolFailures, "unconfirmed", res.ToolCalls-res.ToolReturns-res.ToolFailures)
	}
	if runErr == nil && turnCtx.Err() != nil {
		runErr = turnCtx.Err()
	}
	if runErr != nil {
		// A confirmed thread ID permits manual continuation even if the first
		// turn timed out. Never publish failed text or replay the original request.
		canContinue := false
		if res != nil && res.ThreadID != "" && !errors.Is(runErr, agent.ErrStaleSession) {
			room.mu.Lock()
			if _, ok := valid(); ok {
				count := int64(1)
				if sess != nil && sess.ThreadID == res.ThreadID {
					count += sess.TurnCount
				}
				canContinue = b.store.SaveSession(&store.Session{ChatID: msg.ChatID, UserID: msg.UserID, Agent: sessionAgent, ThreadID: res.ThreadID, ContextHash: curHash, TurnCount: count}) == nil
			}
			room.mu.Unlock()
		}
		var reply string
		switch {
		case errors.Is(turnCtx.Err(), context.DeadlineExceeded):
			audit.Status = "timeout"
			audit.ErrorMsg = "turn timeout"
			reply = fmt.Sprintf("⏱️ 本次排查超过 %d 秒超时已自动中止。建议缩小排查范围或附上具体单号/TraceId 后重试。", cfg.Concurrency.TurnTimeoutSeconds)
		case errors.Is(slotCtx.Err(), context.Canceled):
			audit.Status = "cancelled"
			audit.ErrorMsg = "cancelled"
			reply = "⏹️ 本次排查已停止。"
		default:
			audit.Status = "error"
			audit.ErrorMsg = truncateForLog(b.replyText(runErr.Error(), false), 500)
			if res != nil && res.Answer != "" {
				audit.Status = "partial"
			}
			reply = "❌ 本次排查未完成，请先核实工具执行状态。"
			if isAdmin && (msg.ChatType != "group" || adminElevated) {
				reply += " " + audit.ErrorMsg
			}
		}
		if canContinue {
			reply += " 可在 30 分钟内发 /continue 续接。"
		}
		if audit.Status == "partial" || audit.Status == "error" {
			reply += notice
		}
		if adminElevated {
			reply = "🛡️ [管理员接管模式] " + reply
		}
		_ = b.store.InsertAudit(audit)
		_, _ = stream.Finish(context.Background(), reply)
		if adminElevated {
			slog.Warn("admin group elevated turn failed", "chat", msg.ChatID, "user", msg.UserID, "agent", sessionAgent, "mode", elevatedMode, "status", audit.Status, "duration_ms", audit.DurationMS, "err", audit.ErrorMsg)
		} else {
			log.Warn("turn failed", "agent", effAgent, "status", audit.Status, "duration_ms", audit.DurationMS, "err", audit.ErrorMsg)
		}
		return
	}

	room.mu.Lock()
	if _, ok := valid(); !ok {
		room.mu.Unlock()
		b.engine.EvictSession(sessionKey)
		finish("cancelled", "会话已变更，旧结果已丢弃。")
		return
	}
	if res.ThreadID != "" {
		nextCount := int64(1)
		if sess != nil && sess.ThreadID == res.ThreadID {
			nextCount = sess.TurnCount + 1
		}
		err = b.store.SaveSession(&store.Session{
			ChatID:       msg.ChatID,
			UserID:       msg.UserID,
			Agent:        sessionAgent,
			ThreadID:     res.ThreadID,
			ContextHash:  curHash,
			TurnCount:    nextCount,
			LastActiveAt: time.Now().Unix(),
		})
	}

	if err != nil {
		log.Warn("session save failed")
		b.engine.EvictSession(sessionKey)
	}
	cleanAnswer := strings.TrimSpace(res.Answer) + notice
	evidenceLine := formatEvidenceFooter(res.Tools, refs)
	if evidenceLine != "" {
		cleanAnswer += "\n\n> " + evidenceLine
	}
	cleanAnswer = replyText(cleanAnswer)
	if err = b.store.SaveRecovery(msg.ChatID, msg.UserID, sessionAgent, cleanAnswer, true); err != nil {
		log.Warn("cannot cache answer for recovery")
	}
	room.mu.Unlock()
	deliverText := cleanAnswer
	if cfg.ShowFooterEnabled() && cleanAnswer != "" {
		sec := execDuration.Seconds()
		timing := fmt.Sprintf("%.1fs", sec)
		if waited >= 3*time.Second {
			timing = fmt.Sprintf("%.1fs（排队 %.1fs）", sec, waited.Seconds())
		}
		hint := "追问直接回复，换话题发「新问题」"
		if msg.ChatType == "group" {
			hint = "追问直接 @我，换话题发「新问题」"
		}
		if adminElevated {
			hint = "独立高权会话，发 `/takeover off` 退出接管"
		}
		warmBadge := ""
		if res.WarmHit {
			warmBadge = " ⚡"
		}
		sep := "\n\n> "
		if evidenceLine != "" {
			sep = "\n> "
		}
		elevatedPrefix := ""
		if adminElevated {
			elevatedPrefix = "🛡️ [管理员接管模式] · "
		}
		deliverText = fmt.Sprintf("%s%s%s⏱ %s · %s%s · %s",
			cleanAnswer, sep, elevatedPrefix, timing, b.engine.DisplayName(effAgent), warmBadge, hint)
	} else if adminElevated && cleanAnswer != "" {
		sep := "\n\n> "
		if evidenceLine != "" {
			sep = "\n> "
		}
		deliverText = cleanAnswer + sep + "🛡️ [管理员接管模式]"
	}

	inline, finishErr := stream.Finish(slotCtx, deliverText)
	if finishErr != nil {
		log.Error("deliver final reply failed", "err", b.replyText(finishErr.Error(), false))
		audit.Status = "delivery_unknown"
		if slotCtx.Err() != nil {
			audit.Status = "cancelled"
		}
		audit.ErrorMsg = b.replyText(finishErr.Error(), false)
	} else {
		audit.Status = "ok"
	}
	audit.Model = res.Model
	audit.InputTokens = res.Usage.InputTokens
	audit.OutputTokens = res.Usage.OutputTokens
	audit.ReplyPreview = truncateForLog(wecom.MaskBusiness(cleanAnswer), 300)
	_ = b.store.InsertAudit(audit)

	if finishErr == nil {
		room.mu.Lock()
		defer room.mu.Unlock()
		if _, ok := valid(); !ok {
			return
		}
		_ = b.store.ConfirmRecovery(msg.ChatID, msg.UserID, sessionAgent)
		if !adminElevated {
			_ = b.store.SaveRecentReply(&store.RecentReply{
				StreamID:  stream.StreamID(),
				ChatID:    msg.ChatID,
				UserID:    msg.UserID,
				Agent:     effAgent,
				Model:     res.Model,
				Role:      role,
				Question:  truncateForLog(b.replyText(msg.Text, false), 500),
				Answer:    truncateForLog(wecom.MaskBusiness(cleanAnswer), 4000),
				CreatedAt: time.Now().Unix(),
			})
		}
		if adminElevated {
			slog.Warn("admin group elevated turn completed",
				"chat", msg.ChatID,
				"user", msg.UserID,
				"agent", sessionAgent,
				"mode", elevatedMode,
				"warm_hit", res.WarmHit,
				"inline", inline,
				"duration_ms", audit.DurationMS,
				"in_tok", res.Usage.InputTokens,
				"out_tok", res.Usage.OutputTokens,
			)
		} else {
			log.Info("turn completed",
				"agent", effAgent,
				"warm_hit", res.WarmHit,
				"inline", inline,
				"duration_ms", audit.DurationMS,
				"in_tok", res.Usage.InputTokens,
				"out_tok", res.Usage.OutputTokens,
			)
		}
	}
}

func sortedStringsCopy(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out
}

func mergeDropEnvVars(base, extra []string) []string {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	seen := make(map[string]string, len(base)+len(extra))
	add := func(list []string) {
		for _, k := range list {
			k = strings.TrimSpace(k)
			if k == "" {
				continue
			}
			nk := envVarNormKey(k)
			if _, ok := seen[nk]; !ok {
				seen[nk] = k
			}
		}
	}
	add(base)
	add(extra)
	out := make([]string, 0, len(seen))
	for _, k := range seen {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func formatEvidenceFooter(tools []string, refs string) string {
	var parts []string
	if len(tools) > 0 {
		shown := tools
		suffix := ""
		if len(tools) > 6 {
			shown = tools[:6]
			suffix = fmt.Sprintf(" 等 %d 项", len(tools))
		}
		parts = append(parts, "工具："+strings.Join(shown, "、")+suffix)
	}
	if refs != "" {
		parts = append(parts, "快照："+refs)
	}
	return strings.Join(parts, " · ")
}

func selectTurnSkill(text string, enabled []string, triggers map[string][]string) string {
	q := strings.ToLower(text)
	for _, name := range enabled {
		if len(name) > 0 && strings.Contains(q, strings.ToLower(name)) {
			return name
		}
	}
	for _, name := range enabled {
		if matchTriggerRules(q, triggers[name]) {
			return name
		}
	}
	return ""
}

// matchTriggerRules checks OR-ed keyword rules; a rule containing "+" requires
// all sub-terms to appear (e.g. "业务+gitnexus" or "sit+表结构").
func matchTriggerRules(qLower string, rules []string) bool {
	for _, rule := range rules {
		r := strings.ToLower(strings.TrimSpace(rule))
		if r == "" {
			continue
		}
		terms := strings.Split(r, "+")
		all := true
		for _, term := range terms {
			t := strings.TrimSpace(term)
			if t == "" || !strings.Contains(qLower, t) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

func resolveTurnSkillPath(dataDir, name string, trustedGroup bool) (string, string) {
	if trustedGroup {
		if user, err := os.UserHomeDir(); err == nil && user != "" {
			for _, base := range []string{
				filepath.Join(user, ".agents", "skills"),
				filepath.Join(user, ".codex", "skills"),
				filepath.Join(user, ".claude", "skills"),
			} {
				dir := filepath.Join(base, name)
				cand := filepath.Join(dir, "SKILL.md")
				if info, statErr := os.Stat(cand); statErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
					return dir, cand
				}
			}
		}
	}
	dir := filepath.Join(dataDir, "skills", name)
	return dir, filepath.Join(dir, "SKILL.md")
}

func loadTurnSkill(dataDir, name string, trustedGroup bool) (string, error) {
	const maxBytes = 24 * 1024
	if trustedGroup {
		_, cand := resolveTurnSkillPath(dataDir, name, true)
		if !strings.HasPrefix(strings.ToLower(filepath.Clean(cand)), strings.ToLower(filepath.Clean(filepath.Join(dataDir, "skills")))) {
			if info, statErr := os.Stat(cand); statErr == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= maxBytes {
				if raw, rerr := os.ReadFile(cand); rerr == nil && len(strings.TrimSpace(string(raw))) > 0 {
					return cand + "\n" + string(raw), nil
				}
			}
		}
	}
	root, err := os.OpenRoot(filepath.Join(dataDir, "skills"))
	if err != nil {
		return "", err
	}
	defer root.Close()
	rel := filepath.Join(name, "SKILL.md")
	file, err := root.Open(rel)
	if err != nil {
		return "", err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil || len(raw) > maxBytes || len(strings.TrimSpace(string(raw))) == 0 {
		return "", errors.New("invalid skill content")
	}
	return filepath.Join(dataDir, "skills", rel) + "\n" + string(raw), nil
}
