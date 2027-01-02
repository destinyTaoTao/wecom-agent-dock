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

// Admission and execution must agree on which requests never use a checkout.
// Only /last is cache-only. A continuation can still invoke the model.
func recoveryCommand(msg *wecom.IncomingMessage, forceFresh bool, elevatedMode string) string {
	if elevatedMode == "exec" || forceFresh || msg.HasMedia() || msg.HasQuote || msg.QuoteText != "" || msg.FromVoice {
		return ""
	}
	switch cmd := strings.TrimSpace(msg.Text); cmd {
	case "/last", "/continue":
		return cmd
	}
	return ""
}

// The second line of Session.ContextHash used to contain just the route.
// Keep its JSON fields so unchanged workspaces can resume across upgrades.
type sessionMetadata struct {
	turnRoute
	Access    string
	Discovery string `json:",omitempty"`
}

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
	longTurn bool,
	adminElevated bool,
	elevatedMode, authorizationID string,
	admittedCfg *config.Config,
	admittedMode config.NativeMode,
) {
	cfg, historicalDropEnvVars := b.configAndDroppedEnvVars()
	room := b.room(msg.ChatID)
	// Hard defense-in-depth: never allow elevation unless caller is an
	// authenticated admin in a group with admin_group_takeover enabled and
	// sent direct text (no voice/quote/media).
	if adminElevated {
		if !isAdmin || !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) || msg.ChatType != "group" || !cfg.AdminGroupTakeover || msg.FromVoice || msg.HasQuote || msg.HasMedia() {
			audit.Status = "rejected"
			audit.DurationMS = time.Since(startedAt).Milliseconds()
			b.recordAudit(audit)
			_, _ = stream.Finish(context.Background(), "🔒 管理员接管权限校验未通过，本次高权执行已中止。")
			return
		}
	}
	sessionAgent := effAgent
	if adminElevated {
		sessionAgent = effAgent + ":exec"
		audit.Agent = sessionAgent // Aggregate elevated usage without a per-window identifier.
		if elevatedMode == "takeover" {
			sessionAgent = windowAgent(effAgent, authorizationID)
		}
	}
	caps := b.engine.Capabilities(effAgent)
	profile := agent.ResolveProfile(cfg.Agents, effAgent, g.Model, g.Effort)
	audit.Details.Effort = profile.Effort
	var nativeMode config.NativeMode
	if msg.ChatType == "group" && !adminElevated {
		nativeMode = cfg.NativeGroupMode()
	}
	scopedTurn := nativeMode == "" && ((msg.ChatType == "group" && !adminElevated) || !isAdmin)
	trustedGroup := !adminElevated && cfg.IsTrustedGroupMode() && msg.ChatType == "group" && caps.SupportsTrustedGroup

	// Limit invalidation to changes in the actual access policy. A model-only
	// reload must not discard an answer that has already been computed.
	policy := dataPolicy(cfg, effAgent, scopedTurn)
	sameAccess := func() bool {
		current := b.config()
		if current == cfg {
			return true
		}
		if b.IsAdmin(msg.UserID) != isAdmin || !reflect.DeepEqual(current.Access, cfg.Access) {
			return false
		}
		if !reflect.DeepEqual(dataPolicy(current, effAgent, scopedTurn), policy) {
			return false
		}
		if adminElevated && !current.AdminGroupTakeover {
			return false
		}
		return b.allowBotUser(msg.BotName, msg.UserID) && (msg.ChatType == "group" || b.allowDM(msg.UserID, isAdmin))
	}
	slotCtx, stopWatching := b.watchAccess(slotCtx, sameAccess)
	defer stopWatching()
	var releaseCheckout func()
	finish := func(status, text string) {
		if releaseCheckout != nil {
			releaseCheckout()
		}
		audit.Status = status
		audit.DurationMS = time.Since(startedAt).Milliseconds()
		b.recordAudit(audit)
		_, _ = stream.Finish(context.Background(), text)
	}
	if admittedMode != nativeMode {
		finish("cancelled", "排队期间群执行权限已变更，未调用模型。请重新提问。")
		return
	}
	if admittedCfg != nil && admittedCfg != cfg {
		if !reflect.DeepEqual(admittedCfg.Access, cfg.Access) ||
			!reflect.DeepEqual(dataPolicy(admittedCfg, effAgent, scopedTurn), policy) ||
			(adminElevated && !cfg.AdminGroupTakeover) {
			finish("cancelled", "排队期间群执行权限已变更，未调用模型。请重新提问。")
			return
		}
	}
	if scopedTurn && caps.RequiresNativeGroup {
		finish("rejected", "当前引擎无法用于受控会话，请管理员用 /agent list 查看兼容引擎。")
		return
	}
	if nativeMode != "" && !caps.SupportsNativeGroup {
		finish("rejected", "当前引擎不支持本机原生群模式，请管理员用 /agent 切换引擎。")
		return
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
			if elevatedMode == "takeover" {
				window := b.takeoverWindow(msg.ChatID, msg.UserID)
				if window == nil || window.id != authorizationID {
					return nil, false
				}
			}
		}
		if !b.allowBotUser(msg.BotName, msg.UserID) {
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
	// Both deadlines use the config at admission. A reload must not alter
	// a queued task's limits or carry /long over to a later turn.
	timeoutSeconds := admittedCfg.Concurrency.TurnTimeoutSeconds
	if longTurn {
		timeoutSeconds = config.LongTurnTimeoutSec
	}
	// Keep stale requests from starting, but give an admitted turn its full
	// execution budget. The WeCom stream window still starts on receipt.
	waited := time.Since(startedAt)
	audit.Details.QueueMS = waited.Milliseconds()
	if waited >= time.Duration(admittedCfg.Concurrency.QueueTimeoutSeconds)*time.Second {
		finish("timeout", "排队等待超时，尚未调用模型，请稍后重试。")
		return
	}
	var grantedSkills []string
	if trustedGroup {
		var releaseGrants func()
		var err error
		slotCtx, grantedSkills, releaseGrants, err = b.bindGrantedSkills(slotCtx, cfg, msg.ChatID, msg.UserID)
		if err != nil {
			finish("error", "无法核验本群技能授权，请联系管理员。")
			return
		}
		defer releaseGrants()
	}

	turnCtx, cancel := context.WithTimeout(slotCtx, time.Duration(timeoutSeconds)*time.Second)
	stream.BindProgress(turnCtx)
	log = log.With("queue_ms", waited.Milliseconds())
	log.Info("turn started", "agent", effAgent)
	if waited >= time.Second {
		stream.UpdateStage("📂 正在读取会话和项目背景")
	}
	defer cancel()
	if batch != nil {
		msg.Text = batch.take(turnCtx)
		audit.Prompt = truncateForLog(b.replyText(msg.Text, false), 1000)
	}
	if turnCtx.Err() != nil {
		finish("cancelled", "任务已取消或等待附件超时。")
		return
	}
	if cfg.WorkOnlyEnabled() && !isAdmin && !msg.HasQuote && !msg.HasMedia() && offTopic(msg.Text) {
		finish("rejected", "我只处理工作问题。可以问我项目需求、业务规则、代码或故障排查。")
		return
	}
	if msg.HasMedia() {
		stream.UpdateStage("📎 正在读取附件")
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
	// Release downloaded attachment bytes once staged on disk while keeping metadata
	// so msg.HasMedia() remains accurate for subsequent checks in this turn.
	for i := range msg.Images {
		msg.Images[i].Data = nil
	}
	for i := range msg.Files {
		msg.Files[i].Data = nil
	}

	access := b.member(turnCtx, cfg, msg, isAdmin)
	if turnCtx.Err() != nil || !sameAccess() {
		finish("cancelled", "会话或权限已变更，本次任务已取消。")
		return
	}
	replyText := func(text string) string {
		return b.replyText(text, access.raw && sameAccess() && b.IsAdmin(msg.UserID) == isAdmin && slotCtx.Err() == nil)
	}
	// Use the same validated project set for answer recovery, thread reuse
	// and this turn's tools. A cached name is not a filesystem permission.
	unbound := g.RepoAlias == "" && g.RepoOriginPath == "" && g.WorktreePath == ""
	scopedDiscovery := unbound && scopedTurn && msg.ChatType == "group" && caps.SupportsWorkspaceMCP
	var discovered []string
	if scopedDiscovery {
		snapshot, _ := b.catalog(cfg, false)
		discovered = snapshot.readPaths(cfg)
	}
	// A delivery retry may survive a model-only reload but must not cross a
	// grant, group binding, administrator or tool-policy boundary.
	permissions := []any{
		policy, msg.ChatType, isAdmin, adminElevated, authorizationID, trustedGroup,
		caps.SupportsScopedMCP, caps.SupportsTrustedGroup, sortedStringsCopy(grantedSkills),
	}
	scopeBytes, err := json.Marshal(append(permissions,
		g.DefaultEnv, g.RepoOriginPath, g.WorktreePath, g.Branch, g.Projects, g.RelatedDirs, discovered,
	))
	if err != nil {
		finish("error", "无法核验当前会话的权限范围。")
		return
	}
	answerScope := fmt.Sprintf("%x", sha256.Sum256(scopeBytes))
	deliver := func(text string, recoverable bool) (bool, error) {
		start := time.Now()
		inline, err := stream.FinishAnswer(slotCtx, text, recoverable)
		audit.Details.DeliveryMS = time.Since(start).Milliseconds()
		audit.DurationMS = time.Since(startedAt).Milliseconds()
		if err != nil {
			audit.ErrorMsg = truncateForLog(b.replyText(err.Error(), false), 500)
		} else if adminElevated {
			// Acknowledged elevated replies have no public feedback target.
			// Suppress fallback even if the window expires just after the ACK.
			if err := b.store.BlockPreviousFeedback(msg.ChatID, msg.UserID); err != nil {
				log.Warn("cannot block previous feedback after elevated delivery")
			}
		}
		return inline, err
	}
	// A recovery command participates in the same FIFO and authorization checks.
	resumeOnly := false
	if recoverCmd := recoveryCommand(msg, forceFresh, elevatedMode); recoverCmd != "" {
		cached, err := b.store.Recovery(msg.ChatID, msg.UserID, sessionAgent)
		if err != nil {
			finish("error", "读取历史答案失败。")
			return
		}
		if cached.Scope == answerScope && cached.Answer != "" && (cached.Pending || recoverCmd == "/last") {
			answer := replyText(cached.Answer)
			_, err = deliver("（重发最近一次完整答案，部分内容可能已送达）\n"+answer, true)
			if err == nil {
				room.mu.Lock()
				if _, ok := valid(); ok {
					var saveErr error
					if msg.ChatType == "group" && !adminElevated {
						fields := b.credentialFilter.snapshot()
						r := store.RecentReply{StreamID: stream.StreamID(), ChatID: msg.ChatID, UserID: msg.UserID,
							Agent: sessionAgent, Answer: truncateForLog(fields.text(answer, false), 4000)}
						if meta := cached.Reply; meta != nil {
							r.Question, r.Model, r.Role = fields.text(meta.Question, false), fields.text(meta.Model, false), meta.Role
						}
						saveErr = b.store.ConfirmRecoveredReply(cached, r)
					} else {
						saveErr = b.store.ConfirmRecovery(msg.ChatID, msg.UserID, sessionAgent)
					}
					if saveErr != nil {
						log.Warn("cannot record recovered answer delivery")
					}
				}
				room.mu.Unlock()
			}
			audit.Status = "command"
			if err != nil {
				audit.Status = "delivery_unknown"
			}
			b.recordAudit(audit)
			return
		}
		if recoverCmd == "/last" {
			finish("command", "近 30 分钟没有可重发的答案。")
			return
		}
		resumeOnly = true
		msg.Text = "继续上次排查。先核实已完成的步骤和未知结果，禁止重做任何写操作。"
	}

	// Scoped readers can share a clean checkout. Native CLIs may write to it,
	// so hold exclusive access from inspection through post-turn cleanup.
	// Elevated takeovers do not use these worktrees.
	refs := ""
	var branchDirs []string
	locked := false
	exclusive := nativeMode != ""
	var postTurnClean []store.Project
	releaseCheckout = func() {
		if !locked {
			return
		}
		locked = false
		if !exclusive {
			room.code.RUnlock()
			return
		}
		defer room.code.Unlock()
		if len(postTurnClean) > 0 {
			cleanCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			for _, p := range postTurnClean {
				if err := b.ws.CleanManagedWorktree(cleanCtx, msg.ChatID, p.Repo, p.Dir, p.Branch); err != nil {
					log.Warn("native worktree cleanup failed; next turn must revalidate", "project", p.Alias)
				}
			}
		}
	}
	defer releaseCheckout()
	if !adminElevated && len(projects(g)) > 0 {
		if exclusive {
			if err := room.waitForCheckout(turnCtx, true); err != nil {
				finish("cancelled", "等待本群代码分支快照（工作树）准备就绪时已停止或超时，请稍后重试。")
				return
			}
			locked = true
			if g, ok = valid(); !ok {
				finish("cancelled", "会话已变更。")
				return
			}
		}
		ttl := time.Duration(cfg.Sync.TTLMinutes) * time.Minute
		if ttl > 0 && (g.LastSyncAt == 0 || time.Since(time.Unix(g.LastSyncAt, 0)) >= ttl) {
			stream.UpdateStage("正在同步项目分支…")
			var syncErr error
			validNow := true
			if exclusive || room.code.TryLock() {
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
					_, syncErr = b.syncProjectListMode(syncCtx, msg.ChatID, syncList, true, nativeMode != "")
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
				if !exclusive {
					room.code.Unlock()
				}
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
		if !exclusive {
			if err := room.waitForCheckout(turnCtx, false); err != nil {
				finish("cancelled", "等待本群代码分支快照（工作树）准备就绪时已停止或超时，请稍后重试。")
				return
			}
			locked = true
		}
		lockedProjects := projects(g)
		refs, err = b.syncProjectListMode(turnCtx, msg.ChatID, lockedProjects, false, nativeMode != "")
		if err != nil {
			if slotCtx.Err() != nil {
				finish("cancelled", "⏹️ 本次排查已停止。")
				return
			}
			if isAdmin {
				finish("error", "无法核对本群代码分支快照（工作树），请发送 `/sync` 重新同步。")
			} else {
				finish("error", "无法核对本群代码分支快照（工作树），请联系群管理员发送 `/sync` 重新同步。")
			}
			return
		}
		// Directory names are opaque. Give the model an explicit mapping
		// without putting local paths into the public evidence footer.
		for _, p := range lockedProjects {
			branchDirs = append(branchDirs, fmt.Sprintf("%s@%s → %s", p.Alias, p.Branch, p.Dir))
		}
		if nativeMode != "" {
			postTurnClean = lockedProjects
			// A timeout may exhaust the cleanup budget on an earlier project.
			// Never let a later scoped reader reuse the pre-native cache entry.
			for _, p := range postTurnClean {
				b.ws.InvalidateWorktreeCache(p.Dir)
			}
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
		if expected == "" {
			expected = b.ws.GroupDir(msg.ChatID)
		}
		if workDir != expected {
			finish("error", "指定工作目录不可用，请联系管理员检查项目绑定。")
			return
		}
	}
	workDir, err = filepath.Abs(workDir)
	if err != nil {
		finish("error", "工作目录无效。")
		return
	}
	layout, err := b.ws.EnsureGroupLayout(msg.ChatID)
	if err != nil {
		finish("error", "群目录不可用，请联系管理员检查文件权限和目录链接。")
		return
	}
	groupDir, err := filepath.Abs(layout)
	if err != nil {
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
	// Attachment access is limited to the exact paths for this turn.
	// Never add a group temporary directory to the business roots.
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
	addProtected(cfg.ProjectRoot)
	addProtected(g.RepoOriginPath)
	for _, p := range projects(g) {
		addProtected(p.Repo)
	}
	for _, repoPath := range cfg.Repos {
		addProtected(repoPath)
	}
	sort.Strings(protectedDirs)

	// Single-pass disk read for CONTEXT.md, FAQ.md, docs/ filenames, and unified hash.
	ctxBundle := b.ws.ReadContextBundle(msg.ChatID)
	contextMD := liveContext(cfg, g, ctxBundle.PromptContext(), "")
	faqMD := ctxBundle.FAQMD

	// Discovery is only for unbound rooms. An explicit binding keeps its
	// existing, narrower path set even when the index contains other repos.
	var projectNames, projectSummaries []string
	promptRoot := cfg.ProjectRoot
	if scopedTurn {
		// A scan location is not a read grant. The private group directory is
		// the neutral working directory when no repo was explicitly bound.
		promptRoot = ""
		if unbound {
			workDir = groupDir
		}
	}
	if unbound {
		if scopedTurn {
			extraDirs = append(extraDirs, discovered...)
		} else {
			snapshot, _ := b.catalog(cfg, false)
			discovered = snapshot.readPaths(cfg)
		}
		projectNames, projectSummaries = b.projectHints(discovered, msg.Text+"\n"+contextMD, msg.ChatType == "group")
	}

	// Keep the personal thread separate from the workspace last seen on it.
	sessionKey := store.SessionKey(msg.ChatID, msg.UserID, sessionAgent)
	if elevatedMode == "exec" {
		// Release before the FIFO admits the next command, never after it starts.
		defer b.engine.EvictSession(sessionKey)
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
	sortedRelated := slices.Clone(extraDirs)
	sort.Strings(sortedRelated)
	// Reuse depends on the resolved route and access, not whether a model
	// came from the room or the adapter. Keep the old slot empty for new turns.
	fingerprint := func(legacyOverride string, scope ...any) string {
		data, _ := json.Marshal(append(scope, legacyOverride, profile.Model, profile.Effort, profile.Variant, access.role, access.raw))
		return fmt.Sprintf("%x", sha256.Sum256(data))
	}
	workspaceKey := fingerprint("", answerScope, workDir, sortedRelated)
	meta := sessionMetadata{Access: fingerprint("", permissions...)}
	if scopedDiscovery {
		meta.Discovery = fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(sortedRelated, "\x00"))))
	}
	role := access.perspective(g.Role)
	refsHash := fmt.Sprintf("%x", sha256.Sum256([]byte(g.RepoAlias+refs+"\x00"+strings.Join(projectNames, "\x00")+"\x00"+strings.Join(projectSummaries, "\x00"))))[:16]
	curBaseHash := workspaceKey + ":" + role + ":" + ctxBundle.Hash
	curHash := curBaseHash + ":" + refsHash
	workspaceChanged := false
	if sess != nil && sess.ThreadID != "" {
		storedHash, raw, _ := strings.Cut(sess.ContextHash, "\n")
		var last sessionMetadata
		if raw != "" && json.Unmarshal([]byte(raw), &last) != nil {
			last = sessionMetadata{}
		}
		// Up through 0.15.2 a pinned ID occurred twice in the fingerprint.
		// Accept only the same resolved model, workspace and permission inputs.
		if profile.Model != "" && last.Access == fingerprint(profile.Model, permissions...) {
			last.Access = meta.Access
			legacyKey := fingerprint(profile.Model, answerScope, workDir, sortedRelated)
			if suffix, ok := strings.CutPrefix(storedHash, legacyKey+":"); ok {
				storedHash = workspaceKey + ":" + suffix
			}
		}
		// Only ordinary questions can follow a rebind. Recovery, elevated
		// sessions and changes to automatic read access require an exact match.
		workspaceChanged = !strings.HasPrefix(storedHash, workspaceKey+":")
		discoveryChanged := last.Discovery != "" && meta.Discovery != "" && last.Discovery != meta.Discovery
		canFollow := msg.ChatType == "group" && !adminElevated && !resumeOnly && last.Access == meta.Access && !discoveryChanged
		idleExpired := cfg.Sync.SessionIdleMinutes > 0 &&
			!msg.HasQuote &&
			time.Since(time.Unix(sess.LastActiveAt, 0)) > time.Duration(cfg.Sync.SessionIdleMinutes)*time.Minute
		if workspaceChanged && !canFollow {
			b.engine.EvictSession(sessionKey)
			sess = nil
		} else if !idleExpired && !turnLimitReached(sess, cfg.Sync) {
			threadID = sess.ThreadID
			contextChanged = storedHash != curHash
			if storedHash == curBaseHash || strings.HasPrefix(storedHash, curBaseHash+":") {
				previous = last.turnRoute
			} else if !workspaceChanged {
				// A FAQ or role change refreshes the prompt, not the target of
				// the open investigation. Changing /env changes workspaceKey.
				previous.NativeEnvs = last.NativeEnvs
			}
		} else {
			log.Info("auto-rotating session for freshness",
				"agent", sessionAgent, "idle_expired", idleExpired, "turns", sess.TurnCount)
			b.engine.EvictSession(sessionKey)
		}
	}

	if resumeOnly && (threadID == "" || time.Since(time.Unix(sess.LastActiveAt, 0)) > 30*time.Minute) {
		finish("command", "近 30 分钟内没有可续接的未完成对话，未重新执行原任务。请直接发送你的问题。")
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
	if !scopedTurn {
		meta.NativeEnvs = nativeTargets(cfg, msg.Text, g.DefaultEnv, previous.NativeEnvs)
	}
	if nativeMode != "" {
		// The requested environment is not proof of a connection. Only the
		// native adapter knows whether its own tool catalog can be filtered.
		if g.DefaultEnv != "" {
			activeEnvNote = fmt.Sprintf("群默认环境为 %s。优先按本轮明确指定的环境查询，续问沿用该问题的目标环境。未明确时再参考群默认值。", strings.ToUpper(g.DefaultEnv))
			if workspaceChanged {
				activeEnvNote = fmt.Sprintf("群默认环境为 %s。本轮未指定环境时按此默认值查询，不沿用旧环境。", strings.ToUpper(g.DefaultEnv))
			}
		} else if workspaceChanged {
			activeEnvNote = "当前未设置群默认环境。按本轮问题和最新群资料判断，不沿用已取消的默认值。"
		}
	} else if scopedTurn {
		dropEnvVars = mergeDropEnvVars(historicalDropEnvVars, cfg.TrustedDropEnvVars)
		groupFallback := groupEnvironmentHint(cfg, contextMD, g.Branch)
		var names []string
		visible := agent.VisibleReferenceDirs(cfg, trustedGroup, grantedSkills)
		if _, ok := visible[previous.Skill]; !ok {
			previous.Skill = ""
		}
		for name := range visible {
			names = append(names, name)
		}
		sort.Strings(names)
		name := selectTurnSkill(msg.Text, names, cfg.ReadOnlySkillTriggers)
		rr := selectRouteWithEnvCaps(cfg, g.DefaultEnv, groupFallback, msg.Text, previous, name, resumeOnly, caps.SupportsScopedMCP)
		turnMCP = rr.MCP
		name = rr.Skill
		activeEnvNote = rr.EnvNote
		meta.turnRoute = turnRoute{
			Servers:     rr.ScopedServers,
			MissingEnvs: rr.MissingEnvs,
			Skill:       name,
		}
		if name != "" {
			if content, err := loadTurnSkill(visible[name]); err == nil {
				currentSkill = content
				log.Info("skill loaded", "skill", name)
			} else {
				log.Warn("skill unavailable", "skill", name)
				finish("error", "本轮匹配的技能文档不可读取，请管理员核对 "+name+"。")
				return
			}
		}
		for _, name := range names {
			dir := visible[name]
			skillFile := filepath.Join(dir, "SKILL.md")
			skillDirs = append(skillDirs, dir)
			fmt.Fprintf(&index, "- %s: %s\n", cfg.ReadOnlySkills[name], skillFile)
		}
	} else {
		// Unscoped admin DM / elevated group takeover: preserve native host MCP
		// by default; only inject read_only_mcp for adapters that explicitly opt in.
		if profile.InjectReadOnlyMCP && len(cfg.ReadOnlyMCP) > 0 {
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
	raw, _ := json.Marshal(meta)
	curHash += "\n" + string(raw)
	req := agent.TurnRequest{
		NativeMode:           nativeMode,
		NativeEnvs:           meta.NativeEnvs,
		ReadOnlyMCP:          turnMCP,
		DropEnvVars:          dropEnvVars,
		TrustedGroup:         trustedGroup,
		AdminElevated:        adminElevated,
		SkillExcludePrefixes: cfg.TrustedSkillExcludePrefixes,
		PrivilegedSkills:     cfg.PrivilegedSkills,
		DelegableSkills:      cfg.DelegableSkills,
		GrantedSkills:        grantedSkills,
		DocNames:             ctxBundle.DocNames,
		TrustedQueries:       cfg.TrustedQueries,
		TrustedLarkDocsAs:    cfg.TrustedLarkDocsAs,
		TrustedLarkTables:    cfg.TrustedLarkTables,
		StateDirs:            cfg.TrustedStateDirs,
		OnPreview: func(s string) {
			if turnCtx.Err() == nil && sameAccess() {
				stream.UpdatePreview(completedPreview(replyText(s)))
			}
		},
		NoReplay:   resumeOnly,
		Agent:      effAgent,
		SessionKey: sessionKey,
		ThreadID:   threadID,
		Model:      profile.Model, Effort: profile.Effort,
		WorkDir:       workDir,
		GroupDir:      groupDir,
		ExtraDirs:     extraDirs,
		ProtectedDirs: protectedDirs,
		SkillDirs:     skillDirs,
		ImagePaths:    imgPaths,
		FilePaths:     filePaths,
		PromptInput: agent.PromptInput{
			ProjectNames:     projectNames,
			ProjectSummaries: projectSummaries,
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
			ProjectRoot:      promptRoot,
			RepoAlias:        g.RepoAlias,
			Branch:           g.Branch,
			Revisions:        refs,
			BranchDirs:       branchDirs,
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
	if !resumeOnly && elevatedMode != "exec" {
		_ = b.store.ConfirmRecovery(msg.ChatID, msg.UserID, sessionAgent)
	}

	// Step C: Execute via unified Agent Engine (handles warm pool, fallback, and stale-session retry).
	if _, ok := valid(); !ok || turnCtx.Err() != nil {
		finish("cancelled", "会话或权限已变更，未调用模型。")
		return
	}
	execStartedAt := time.Now()
	res, runErr := b.engine.RunTurn(turnCtx, req, func(stage string) {
		if turnCtx.Err() == nil && sameAccess() {
			stream.UpdateStage(replyText(stage))
		}
	})
	// Snapshot the result before bounded Git cleanup. A deadline reached
	// during cleanup must not turn a completed model response into a timeout.
	execCtxErr := turnCtx.Err()
	execDuration := time.Since(execStartedAt)
	audit.Details.EngineMS = execDuration.Milliseconds()
	releaseCheckout()
	audit.DurationMS = time.Since(startedAt).Milliseconds()
	var next *store.Session
	if res != nil {
		audit.Details.WarmHit = res.WarmHit
		audit.Details.ToolCalls = res.ToolCalls
		audit.Details.ToolReturns = res.ToolReturns
		audit.Details.ToolFailures = res.ToolFailures
		b.redactResultMetadata(audit, res)
		next = sessionAfterTurn(sess, res, audit, curHash)
		next.Agent = sessionAgent
	}
	var notice string
	if sameAccess() && turnCtx.Err() == nil {
		notice = replyText(b.grantNotice(cfg, msg.BotName, res))
	}
	if res != nil && res.ToolCalls > 0 {
		log.Info("tool results", "agent", effAgent, "tools", audit.Details.Tools, "calls", res.ToolCalls, "returned", res.ToolReturns, "failed", res.ToolFailures, "unconfirmed", res.ToolCalls-res.ToolReturns-res.ToolFailures)
	}
	if errors.Is(context.Cause(turnCtx), errExpiredGrant) {
		b.engine.EvictSession(sessionKey)
		finish("cancelled", "🔒 本轮技能授权已到期或撤销，排查已停止。请重新提问以使用当前可用的工具。")
		return
	}
	if runErr == nil {
		runErr = execCtxErr
		if runErr == nil {
			runErr = slotCtx.Err()
		}
	}
	if runErr != nil {
		// A confirmed thread ID permits manual continuation even if the first
		// turn timed out. Never publish failed text or replay the original request.
		canContinue := false
		if failedTurnHasProgress(res, threadID) && !errors.Is(runErr, agent.ErrStaleSession) {
			room.mu.Lock()
			if _, ok := valid(); ok {
				if err := b.store.SaveSession(next); err != nil {
					log.Warn("failed to save interrupted session")
				} else {
					canContinue = !turnLimitReached(next, cfg.Sync)
				}
			}
			room.mu.Unlock()
		}
		var reply string
		switch {
		case errors.Is(runErr, agent.ErrStaleSession) && nativeMode != "":
			audit.Status = "error"
			audit.ErrorMsg = "native session expired"
			reply = "上次对话上下文已过期（原生会话已失效），本轮没有自动重试。请先核对上一轮结果，再直接重新提问。"
			room.mu.Lock()
			if _, ok := valid(); ok {
				if err := b.store.ForgetThread(msg.ChatID, msg.UserID, sessionAgent, threadID); err != nil {
					audit.ErrorMsg = "failed to clear expired native session"
					reply = "上次对话上下文已过期（原生会话已失效），自动清理未完成，本轮没有自动重试。请先核对上一轮结果，再发 `/new 你的问题`。"
				}
			}
			room.mu.Unlock()
		case errors.Is(execCtxErr, context.DeadlineExceeded):
			audit.Status = "timeout"
			audit.ErrorMsg = "turn timeout"
			reply = fmt.Sprintf("⏱️ 本次排查已超时（%s），任务已停止。可以缩小范围，补充单号或 TraceId 后再试。", formatTimeoutDuration(timeoutSeconds))
			if !longTurn && !adminElevated {
				reply += " 如需耗时更长的深入分析，可发 `/long 你的问题`（最长 60 分钟）。"
			}
		case errors.Is(slotCtx.Err(), context.Canceled) && elevatedMode == "takeover" && !b.isTakeoverActive(msg.ChatID, msg.UserID):
			audit.Status = "cancelled"
			audit.ErrorMsg = "takeover ended"
			reply = "接管已结束，已停止本轮执行。请先核对已完成的操作。"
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
			if hint := agent.FailureHintFor(runErr, groupSelection(g), profile); hint != "" {
				reply += "\n" + hint
			} else if isAdmin && (msg.ChatType != "group" || adminElevated) {
				reply += " " + audit.ErrorMsg
			}
		}
		if canContinue && elevatedMode != "exec" {
			minutes := 30
			if cfg.Sync.SessionIdleMinutes > 0 {
				minutes = min(minutes, cfg.Sync.SessionIdleMinutes)
			}
			reply += fmt.Sprintf(" 可在 %d 分钟内发 `/continue` 续接。", minutes)
		}
		if audit.Status == "partial" || audit.Status == "error" {
			reply += notice
		}
		if adminElevated {
			reply = "🛡️ [管理员接管模式] " + reply
		}
		b.recordAudit(audit)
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
		err = b.store.SaveSession(next)
	}

	if err != nil {
		log.Warn("session save failed")
		b.engine.EvictSession(sessionKey)
	}
	cleanAnswer := strings.TrimSpace(res.Answer)
	if res.ForcedExit {
		log.Warn("CLI stopped after confirmed result exceeded exit grace")
		cleanAnswer = "⚠️ 已收到完整答案（后台引擎退出超时，已停止等待）。如刚才涉及修改或外部操作，请先核对执行结果避免重复。\n\n" + cleanAnswer
	}
	evidenceLine := formatEvidenceFooter(res.Tools, refs)
	if evidenceLine != "" {
		cleanAnswer += "\n\n> " + evidenceLine
	}
	cleanAnswer = replyText(cleanAnswer)
	var recent *store.RecentReply
	if !adminElevated {
		fields := b.credentialFilter.snapshot()
		recent = &store.RecentReply{
			StreamID: stream.StreamID(), ChatID: msg.ChatID, UserID: msg.UserID,
			Agent: effAgent, Model: fields.text(res.Model, false), Role: role,
			Question: truncateForLog(fields.text(msg.Text, false), 500),
			Answer:   truncateForLog(wecom.MaskBusiness(cleanAnswer), 4000),
		}
	}
	recoverable := false
	if elevatedMode != "exec" {
		cache := store.Recovery{Answer: cleanAnswer, Pending: true, Scope: answerScope}
		if msg.ChatType == "group" && recent != nil {
			cache.Reply = &store.RecoveryReply{StreamID: recent.StreamID, Role: role,
				Model: recent.Model, Question: recent.Question}
		}
		if err = b.store.SaveRecovery(msg.ChatID, msg.UserID, sessionAgent, cache); err != nil {
			log.Warn("cannot cache answer for recovery")
		} else {
			recoverable = true
		}
	}
	room.mu.Unlock()
	deliverText := cleanAnswer
	if cfg.ShowFooterEnabled() && cleanAnswer != "" {
		sec := execDuration.Seconds()
		timing := fmt.Sprintf("%.1fs", sec)
		if waited >= 3*time.Second {
			timing = fmt.Sprintf("%.1fs（排队 %.1fs）", sec, waited.Seconds())
		}
		hint := "追问直接回复 · 换话题发 `/new 你的问题`"
		if msg.ChatType == "group" {
			hint = "追问直接 @我 · 换话题发 `/new 你的问题` · 点下方 👍/👎 可评价"
		}
		if elevatedMode == "exec" {
			hint = "单次执行已结束"
		} else if adminElevated {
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

	// Grant prompts expire independently of answers. Do not put them in
	// recovery, shared chat history, feedback or audit previews.
	inline, finishErr := deliver(deliverText+notice, recoverable)
	if finishErr != nil {
		log.Error("deliver final reply failed", "err", audit.ErrorMsg)
		audit.Status = "delivery_unknown"
		if slotCtx.Err() != nil {
			audit.Status = "cancelled"
		}
	} else {
		audit.Status = "ok"
	}
	audit.ReplyPreview = truncateForLog(wecom.MaskBusiness(cleanAnswer), 300)
	b.recordAudit(audit)

	if finishErr == nil {
		room.mu.Lock()
		defer room.mu.Unlock()
		if _, ok := valid(); !ok {
			return
		}
		if recoverable {
			_ = b.store.ConfirmRecovery(msg.ChatID, msg.UserID, sessionAgent)
		}
		if recent != nil {
			if err := b.store.SaveRecentReply(recent); err != nil {
				log.Warn("cannot record delivered answer for feedback")
			}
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
				"in_tok", audit.InputTokens,
				"out_tok", audit.OutputTokens,
			)
		} else {
			log.Info("turn completed",
				"agent", effAgent,
				"warm_hit", res.WarmHit,
				"inline", inline,
				"duration_ms", audit.DurationMS,
				"in_tok", audit.InputTokens,
				"out_tok", audit.OutputTokens,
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

func loadTurnSkill(dir string) (string, error) {
	const maxBytes = 24 * 1024
	if dir == "" {
		return "", errors.New("unavailable reference skill")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	rel := "SKILL.md"
	file, err := root.Open(rel)
	if err != nil {
		return "", err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil || len(raw) > maxBytes || len(strings.TrimSpace(string(raw))) == 0 {
		return "", errors.New("invalid skill content")
	}
	return filepath.Join(dir, rel) + "\n" + string(raw), nil
}

func turnLimitReached(s *store.Session, cfg config.SyncConfig) bool {
	return cfg.SessionMaxTurns > 0 && s.TurnCount >= int64(cfg.SessionMaxTurns)
}

// A resume parser starts with the caller's ID, even if the CLI exits without
// a single event. Do not mark new context as seen or advance the turn meter
// solely because the ID was echoed. A newly issued ID is itself evidence.
func failedTurnHasProgress(r *agent.TurnResult, requestedID string) bool {
	if r == nil || r.ThreadID == "" || requestedID != "" && r.ThreadID != requestedID {
		return false
	}
	return requestedID == "" || r.Answer != "" || r.ToolCalls > 0 || len(r.Tools) > 0 ||
		r.Usage.InputTokens > 0 || r.Usage.OutputTokens > 0
}

func formatTimeoutDuration(seconds int) string {
	if seconds >= 60 && seconds%60 == 0 {
		return fmt.Sprintf("%d 分钟", seconds/60)
	}
	if seconds > 60 {
		return fmt.Sprintf("%d 分 %d 秒", seconds/60, seconds%60)
	}
	return fmt.Sprintf("%d 秒", seconds)
}

// Persist the meter alongside the thread. A resumed CLI can report cumulative
// usage, while others report only this turn. Missing reports on interrupted
// turns must not zero the last known counter and charge the thread twice.
func sessionAfterTurn(prev *store.Session, result *agent.TurnResult, audit *store.AuditLog, hash string) *store.Session {
	next := &store.Session{ChatID: audit.ChatID, UserID: audit.UserID, Agent: audit.Agent,
		ThreadID: result.ThreadID, ContextHash: hash, TurnCount: 1}
	if prev != nil && result.ThreadID != "" && prev.ThreadID == result.ThreadID {
		next.TurnCount += prev.TurnCount
		next.ReportedInput, next.ReportedOutput = prev.ReportedInput, prev.ReportedOutput
	}
	u := result.Usage
	audit.InputTokens, audit.OutputTokens = max(0, u.InputTokens), max(0, u.OutputTokens)
	audit.Details.CachedTokens = max(0, u.CachedTokens)
	if u.Cumulative && (audit.InputTokens != 0 || audit.OutputTokens != 0) {
		// A reset of either counter starts a fresh meter.
		if u.InputTokens >= next.ReportedInput && u.OutputTokens >= next.ReportedOutput {
			audit.InputTokens -= next.ReportedInput
			audit.OutputTokens -= next.ReportedOutput
		}
		next.ReportedInput, next.ReportedOutput = max(0, u.InputTokens), max(0, u.OutputTokens)
	}
	return next
}
