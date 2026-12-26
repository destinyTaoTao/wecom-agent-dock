package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

// In group_mode=trusted (company-internal trusted groups), all authorized group
// members may run local read-only troubleshooting skills (SIT logs, Disconf,
// DB SELECT, Redis, Sonar, GitNexus). Ordinary DMs and group_mode=restricted
// remain strictly isolated. Admin group takeover (AdminElevated) is strictly
// restricted to authenticated admins.
func (r TurnRequest) adminElevated() bool {
	return r.AdminElevated && r.PromptInput.IsAdmin
}
func (r TurnRequest) scoped() bool {
	return (r.PromptInput.IsGroup && !r.adminElevated()) || !r.PromptInput.IsAdmin
}
func (r TurnRequest) trustedOperator() bool {
	return r.scoped() && r.TrustedGroup && r.PromptInput.IsGroup
}
func (r TurnRequest) restricted() bool { return r.scoped() && !r.trustedOperator() }

// droppedEnvVars returns the deduplicated, sorted list of env var names to strip
// from subprocesses. For scoped (group / non-admin DM) turns this includes every
// configured ReadOnlyMCP bearer variable name so upstream tokens stay inside the
// loopback mcp_guard proxy even when trusted group mode inherits host env.
func (r TurnRequest) droppedEnvVars(base ...string) []string {
	seen := make(map[string]struct{}, len(base)+len(r.DropEnvVars)+len(r.ReadOnlyMCP))
	out := make([]string, 0, len(base)+len(r.DropEnvVars)+len(r.ReadOnlyMCP))
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" {
			return
		}
		norm := envKeyNorm(k)
		if _, ok := seen[norm]; ok {
			return
		}
		seen[norm] = struct{}{}
		out = append(out, k)
	}
	for _, k := range base {
		add(k)
	}
	if r.scoped() {
		for _, k := range r.DropEnvVars {
			add(k)
		}
		for _, svc := range r.ReadOnlyMCP {
			add(svc.BearerEnv)
		}
	}
	slices.Sort(out)
	return out
}

func processEnv(restricted bool, drop []string, extra map[string]string) []string {
	base := os.Environ()
	if restricted {
		base = nil
		for _, v := range os.Environ() {
			k, _, _ := strings.Cut(v, "=")
			switch strings.ToUpper(k) {
			case "HOME", "USERPROFILE", "SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "TEMP", "TMP", "LOCALAPPDATA", "APPDATA", "PROGRAMDATA", "PROGRAMFILES", "PROGRAMFILES(X86)", "PATH", "PATHEXT", "COMSPEC", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "LANG", "TERM":
				base = append(base, v)
			}
		}
	}
	drop = append(slices.Clone(drop), "WECOM_BOT_ID", "WECOM_BOT_SECRET", "CLAUDECODE")
	return config.FilterBotEnv(MergeEnv(base, drop, extra))
}

// Keep credentials out of the group workspace. Link the login only, never the desktop configuration.
func (r TurnRequest) privateHome(kind, auth, source string) (string, error) {
	if !filepath.IsAbs(r.GroupDir) || r.SessionKey == "" {
		return "", errors.New("缺少隔离会话目录")
	}
	id := sha256.Sum256([]byte(r.SessionKey))
	dir := filepath.Join(filepath.Dir(filepath.Dir(r.GroupDir)), "private", kind, fmt.Sprintf("%x", id[:16]))
	dst := filepath.Join(dir, auth)
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return "", err
	}
	if !filepath.IsAbs(source) {
		return "", errors.New("登录引用需要绝对路径")
	}
	if _, err := os.Lstat(dst); os.IsNotExist(err) {
		if _, err := os.Stat(source); err == nil {
			if err := os.Symlink(source, dst); err != nil {
				return "", errors.New("无法建立独立登录引用，请检查系统符号链接权限")
			}
		} else if !os.IsNotExist(err) {
			return "", err
		}
	} else if err != nil {
		return "", err
	} else if link, e := os.Readlink(dst); e != nil || !strings.EqualFold(filepath.Clean(link), filepath.Clean(source)) {
		return "", errors.New("登录引用已变更，请核对独立登录目录")
	}
	now := time.Now()
	_ = os.Chtimes(dir, now, now)
	return dir, nil
}

func (r TurnRequest) addMCPEnv(env map[string]string) {
	for name, svc := range r.ReadOnlyMCP {
		if k := svc.BearerEnv; config.AllowedBearer(name, k) {
			env[k] = os.Getenv(k)
		}
	}
}

// Only provider credentials and model selection may cross this boundary.
func readSafeClaudeModelEnv(user string, includeSubagent bool) (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(user, ".claude", "settings.json"))
	if err != nil {
		return nil, errors.New("无法读取 Claude 模型设置")
	}
	var settings struct{ Env map[string]any }
	if json.Unmarshal(raw, &settings) != nil {
		return nil, errors.New("Claude 模型设置格式无效")
	}
	keys := []string{
		"ANTHROPIC_BASE_URL",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"ANTHROPIC_MODEL",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL",
		"ANTHROPIC_DEFAULT_SONNET_MODEL",
		"ANTHROPIC_DEFAULT_OPUS_MODEL",
		"ANTHROPIC_DEFAULT_FABLE_MODEL",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
		"ENABLE_TOOL_SEARCH",
	}
	if includeSubagent {
		keys = append(keys,
			"ANTHROPIC_DEFAULT_HAIKU_MODEL_NAME",
			"ANTHROPIC_DEFAULT_SONNET_MODEL_NAME",
			"ANTHROPIC_DEFAULT_OPUS_MODEL_NAME",
			"ANTHROPIC_DEFAULT_FABLE_MODEL_NAME",
			"CLAUDE_CODE_SUBAGENT_MODEL",
			"API_TIMEOUT_MS",
			"CLAUDE_CODE_DISABLE_ARTIFACT",
		)
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		if v, ok := settings.Env[k].(string); ok && strings.TrimSpace(v) != "" {
			out[k] = v
		}
	}
	if out["ANTHROPIC_API_KEY"] == "" && out["ANTHROPIC_AUTH_TOKEN"] == "" {
		return nil, errors.New("Claude 模型设置缺少认证")
	}
	return out, nil
}

func addModelEnv(user string, env map[string]string) error {
	safe, err := readSafeClaudeModelEnv(user, false)
	if err != nil {
		return err
	}
	for k, v := range safe {
		env[k] = v
	}
	return nil
}

func addTrustedModelEnv(user string, env map[string]string) error {
	safe, err := readSafeClaudeModelEnv(user, true)
	if err != nil {
		if _, credErr := os.Stat(filepath.Join(user, ".claude", ".credentials.json")); credErr == nil {
			return nil
		}
		return err
	}
	for k, v := range safe {
		env[k] = v
	}
	return nil
}

type liveSkillRawEntry struct {
	name    string
	rawPath string
}

type liveSkillCacheEntry struct {
	expiresAt  time.Time
	version    uint64
	skills     map[string]string
	allEntries []liveSkillRawEntry
}

type mirrorSyncEntry struct {
	version    uint64
	filterHash string
	mirrored   map[string]string
}

type codexModelCacheEntry struct {
	modTime time.Time
	size    int64
	model   string
}

var (
	liveSkillCacheMu sync.Mutex
	liveSkillSeq     uint64
	liveSkillCache   = map[string]liveSkillCacheEntry{}
	mirrorSyncCache  = map[string]mirrorSyncEntry{}
	mirrorWriteMu    sync.Mutex

	codexModelCacheMu sync.Mutex
	codexModelCache   = map[string]codexModelCacheEntry{}
)

type skillFilterPolicy struct {
	excludePrefixes  []string
	privilegedSkills []string
	delegableSkills  []string
	grantedSkills    []string
}

func (r TurnRequest) skillPolicy() skillFilterPolicy {
	return skillFilterPolicy{
		excludePrefixes:  r.SkillExcludePrefixes,
		privilegedSkills: r.PrivilegedSkills,
		delegableSkills:  r.DelegableSkills,
		grantedSkills:    r.GrantedSkills,
	}
}

func (p skillFilterPolicy) hasFilteringRules() bool {
	return len(p.excludePrefixes) > 0 || len(p.privilegedSkills) > 0 || len(p.delegableSkills) > 0
}

func (p skillFilterPolicy) isGranted(name string) bool {
	if name == "" || len(p.grantedSkills) == 0 {
		return false
	}
	for _, g := range p.grantedSkills {
		g = strings.TrimSpace(g)
		if g != "" && strings.EqualFold(name, g) {
			return true
		}
	}
	return false
}

// allowed reports whether skill name may be mirrored into a scoped trusted turn.
// Precedence:
//  1. excludePrefixes (highest priority: never mirrored, never delegable)
//  2. privilegedSkills (admin-only: hidden in scoped mode, never delegable)
//  3. delegableSkills (hidden by default; mirrored only when explicitly granted)
//  4. remaining local skills (mirrored natively)
func (p skillFilterPolicy) allowed(name string) bool {
	if skillExcluded(name, p.excludePrefixes) {
		return false
	}
	if config.MatchSkillPattern(name, p.privilegedSkills) {
		return false
	}
	if config.MatchSkillPattern(name, p.delegableSkills) {
		return p.isGranted(name)
	}
	return true
}

func (p skillFilterPolicy) effectiveGrantedSkills() []string {
	if len(p.grantedSkills) == 0 || len(p.delegableSkills) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(p.grantedSkills))
	out := make([]string, 0, len(p.grantedSkills))
	for _, raw := range p.grantedSkills {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if skillExcluded(name, p.excludePrefixes) {
			continue
		}
		if config.MatchSkillPattern(name, p.privilegedSkills) {
			continue
		}
		if !config.MatchSkillPattern(name, p.delegableSkills) {
			continue
		}
		low := strings.ToLower(name)
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func (p skillFilterPolicy) filterHash() string {
	h := sha256.New()
	writeSlice := func(items []string) {
		norm := make([]string, 0, len(items))
		for _, item := range items {
			if t := strings.ToLower(strings.TrimSpace(item)); t != "" {
				norm = append(norm, t)
			}
		}
		slices.Sort(norm)
		fmt.Fprintf(h, "%d\x00", len(norm))
		for _, item := range norm {
			h.Write([]byte(item))
			h.Write([]byte{0})
		}
	}
	writeSlice(p.excludePrefixes)
	writeSlice(p.privilegedSkills)
	writeSlice(p.delegableSkills)
	writeSlice(p.grantedSkills)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func scanLiveSkillsCached(user, codexSource string) (map[string]string, []liveSkillRawEntry, uint64) {
	cacheKey := strings.ToLower(filepath.Clean(user)) + "\x00" + strings.ToLower(filepath.Clean(codexSource))
	now := time.Now()
	liveSkillCacheMu.Lock()
	if ent, ok := liveSkillCache[cacheKey]; ok && now.Before(ent.expiresAt) {
		outSkills := cloneStringMap(ent.skills)
		outEntries := slices.Clone(ent.allEntries)
		ver := ent.version
		liveSkillCacheMu.Unlock()
		return outSkills, outEntries, ver
	}
	liveSkillCacheMu.Unlock()

	sources := []string{filepath.Join(user, ".agents", "skills")}
	if codexSource != "" {
		sources = append(sources, filepath.Join(codexSource, "skills"))
	} else {
		sources = append(sources, filepath.Join(user, ".codex", "skills"))
	}
	sources = append(sources, filepath.Join(user, ".claude", "skills"))

	wanted := make(map[string]string)
	var allEntries []liveSkillRawEntry
	for _, srcRoot := range sources {
		entries, err := os.ReadDir(srcRoot)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if name == "" || strings.HasPrefix(name, ".") {
				continue
			}
			cand := filepath.Join(srcRoot, name)
			allEntries = append(allEntries, liveSkillRawEntry{name: name, rawPath: cand})
			if _, exists := wanted[name]; exists {
				continue
			}
			resolved, err := filepath.EvalSymlinks(cand)
			if err != nil {
				continue
			}
			info, err := os.Stat(filepath.Join(resolved, "SKILL.md"))
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			wanted[name] = resolved
		}
	}

	liveSkillCacheMu.Lock()
	if len(liveSkillCache) > 16 {
		clear(liveSkillCache)
		clear(mirrorSyncCache)
	}
	liveSkillSeq++
	ver := liveSkillSeq
	liveSkillCache[cacheKey] = liveSkillCacheEntry{
		expiresAt:  now.Add(30 * time.Second),
		version:    ver,
		skills:     cloneStringMap(wanted),
		allEntries: slices.Clone(allEntries),
	}
	liveSkillCacheMu.Unlock()
	return wanted, allEntries, ver
}

func skillExcluded(name string, excludePrefixes []string) bool {
	if len(excludePrefixes) == 0 {
		return false
	}
	low := strings.ToLower(name)
	for _, p := range excludePrefixes {
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" && strings.HasPrefix(low, p) {
			return true
		}
	}
	return false
}

// InvalidateLiveSkillCache clears the 30s local skill discovery cache, mirror
// sync cache, and codex config model cache (e.g. on /reload) so newly installed
// or updated local skills and config become visible immediately.
func InvalidateLiveSkillCache() {
	liveSkillCacheMu.Lock()
	liveSkillSeq++
	clear(liveSkillCache)
	clear(mirrorSyncCache)
	liveSkillCacheMu.Unlock()

	codexModelCacheMu.Lock()
	clear(codexModelCache)
	codexModelCacheMu.Unlock()
}

func writeFileIfChanged(path string, data []byte, perm os.FileMode) error {
	if st, err := os.Lstat(path); err == nil && st.Mode().IsRegular() && st.Size() == int64(len(data)) {
		if existing, rerr := os.ReadFile(path); rerr == nil && bytes.Equal(existing, data) {
			return nil
		}
	}
	return os.WriteFile(path, data, perm)
}

const maxConvergedSkillAddDirs = 120

// trustedSkillAddDirs returns existing local skill & runtime state roots that
// Claude Code in trusted group mode should pass via --add-dir so native Read,
// Glob, and Grep can inspect mirrored skill references and state files without
// permission prompts. When any skill is hidden (or skill filtering rules are
// configured) and the mirrored skill count is <= 120, only individual mirrored
// skill directories (plus state dirs) are passed so hidden/privileged skills
// stay physically invisible to Read/Glob/Grep.
func (r TurnRequest) trustedSkillAddDirs() []string {
	user, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(user) == "" {
		return nil
	}
	policy := r.skillPolicy()
	allSkills, allEntries, _ := scanLiveSkillsCached(user, "")

	names := make([]string, 0, len(allSkills))
	for name := range allSkills {
		names = append(names, name)
	}
	slices.Sort(names)

	hiddenCount := 0
	var hiddenPaths []string
	for _, entry := range allEntries {
		if !policy.allowed(entry.name) {
			hiddenCount++
			hiddenPaths = append(hiddenPaths, entry.rawPath)
		}
	}
	hiddenVariants := expandProtectedVariants(hiddenPaths...)

	allowedDirs := make([]string, 0, len(names))
	for _, name := range names {
		if !policy.allowed(name) {
			continue
		}
		target := allSkills[name]
		overlapsHidden := false
		for _, hv := range hiddenVariants {
			if pathsOverlap(target, hv) {
				overlapsHidden = true
				break
			}
		}
		if overlapsHidden {
			continue
		}
		allowedDirs = append(allowedDirs, target)
	}

	var candidates []string
	if (hiddenCount > 0 || policy.hasFilteringRules()) && len(allowedDirs) <= maxConvergedSkillAddDirs {
		candidates = append(candidates, allowedDirs...)
	} else {
		candidates = append(candidates,
			filepath.Join(user, ".agents", "skills"),
			filepath.Join(user, ".codex", "skills"),
			filepath.Join(user, ".claude", "skills"),
		)
	}
	for _, name := range r.StateDirs {
		dir := filepath.Join(user, name)
		if info, err := os.Lstat(dir); err == nil && info.IsDir() && info.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 {
			candidates = append(candidates, dir)
		}
	}
	seen := make(map[string]struct{}, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, p := range candidates {
		cleaned := filepath.Clean(p)
		norm := normalizePathForCompare(cleaned)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		if info, statErr := os.Stat(cleaned); statErr == nil && info.IsDir() {
			seen[norm] = struct{}{}
			out = append(out, cleaned)
		}
	}
	return out
}

// mirrorLiveSkills populates dstSkillsDir with per-skill symlinks pointing directly
// to live local skill roots (~/.agents/skills first, then ~/.codex/skills, then
// ~/.claude/skills) and returns the active map of skillName -> resolved target dir.
// Single-pass directory reconciliation and (dstDir, liveSkillVersion, filterHash)
// caching skip redundant disk syncs when neither local skills nor filters changed.
func mirrorLiveSkills(user, codexSource, dstSkillsDir string, policy skillFilterPolicy) map[string]string {
	if dstSkillsDir == "" {
		return nil
	}
	all, _, version := scanLiveSkillsCached(user, codexSource)
	dstKey := normalizePathForCompare(dstSkillsDir)
	fHash := policy.filterHash()

	checkCache := func() (map[string]string, bool) {
		st, err := os.Lstat(dstSkillsDir)
		if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
			return nil, false
		}
		liveSkillCacheMu.Lock()
		ent, ok := mirrorSyncCache[dstKey]
		if ok && ent.version == version && ent.filterHash == fHash {
			out := cloneStringMap(ent.mirrored)
			liveSkillCacheMu.Unlock()
			return out, true
		}
		liveSkillCacheMu.Unlock()
		return nil, false
	}
	if cached, ok := checkCache(); ok {
		return cached
	}

	mirrorWriteMu.Lock()
	defer mirrorWriteMu.Unlock()
	if cached, ok := checkCache(); ok {
		return cached
	}

	// Upgrade legacy whole-directory symlink (from earlier versions) into a real dir.
	if st, err := os.Lstat(dstSkillsDir); err == nil && st.Mode()&os.ModeSymlink != 0 {
		_ = os.Remove(dstSkillsDir)
	}
	if err := os.MkdirAll(dstSkillsDir, 0700); err != nil {
		return nil
	}

	wanted := make(map[string]string, len(all))
	for name, target := range all {
		if !policy.allowed(name) {
			continue
		}
		wanted[name] = target
	}

	// Single-pass scan: prune stale/hidden/dangling symlinks and record already-valid ones.
	existingOK := make(map[string]bool, len(wanted))
	nonSymlinkConflict := make(map[string]bool)
	if existing, err := os.ReadDir(dstSkillsDir); err == nil {
		for _, entry := range existing {
			name := entry.Name()
			dst := filepath.Join(dstSkillsDir, name)
			st, lerr := os.Lstat(dst)
			if lerr != nil {
				continue
			}
			if st.Mode()&os.ModeSymlink == 0 {
				nonSymlinkConflict[name] = true
				continue
			}
			target, ok := wanted[name]
			if !ok {
				_ = os.Remove(dst)
				continue
			}
			if cur, rerr := os.Readlink(dst); rerr == nil && normalizePathForCompare(cur) == normalizePathForCompare(target) {
				existingOK[name] = true
				continue
			}
			_ = os.Remove(dst)
		}
	}

	names := make([]string, 0, len(wanted))
	for name := range wanted {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if existingOK[name] {
			continue
		}
		if nonSymlinkConflict[name] {
			// Never grant the source directory write access for a failed mirror.
			delete(wanted, name)
			continue
		}
		dst := filepath.Join(dstSkillsDir, name)
		if err := os.Symlink(wanted[name], dst); err != nil {
			delete(wanted, name)
		}
	}
	if len(wanted) != len(names) {
		slog.Warn("native skills not linked; check symlink permission and local conflicts", "skipped", len(names)-len(wanted))
	}

	liveSkillCacheMu.Lock()
	if len(mirrorSyncCache) > 128 {
		clear(mirrorSyncCache)
	}
	mirrorSyncCache[dstKey] = mirrorSyncEntry{
		version:    version,
		filterHash: fHash,
		mirrored:   cloneStringMap(wanted),
	}
	liveSkillCacheMu.Unlock()
	return wanted
}

// claudeTrustedHome creates a clean per-session CLAUDE_CONFIG_DIR for trusted
// group chats: strips desktop UI hooks (orca/brim/statusLine) and interactive
// plugins (superpowers), writes a minimal secret-free settings.json, and mirrors
// allowed live local skills (~/.agents/skills + ~/.codex/skills + ~/.claude/skills).
// Model auth settings (when use_model_settings=true) are injected via subprocess
// env overrides in ClaudeAdapter.buildEnv instead of writing plaintext keys to disk.
func (r TurnRequest) claudeTrustedHome() (string, error) {
	user, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir, err := r.privateHome("claude-trusted", ".credentials.json", filepath.Join(user, ".claude", ".credentials.json"))
	if err != nil {
		return "", err
	}
	if err := writeFileIfChanged(filepath.Join(dir, "settings.json"), []byte("{}\n"), 0600); err != nil {
		return "", err
	}
	mirrorLiveSkills(user, "", filepath.Join(dir, "skills"), r.skillPolicy())
	return dir, nil
}

// codexModelFromConfig reads the top-level `model = "..."` setting from a user's
// ~/.codex/config.toml (cached by mtime + size) so isolated group configs inherit
// the configured model when config.yaml leaves agents.codex.model unset.
func codexModelFromConfig(source string) string {
	cfgPath := filepath.Join(source, "config.toml")
	st, err := os.Stat(cfgPath)
	if err != nil || st.IsDir() {
		return ""
	}
	key := normalizePathForCompare(cfgPath)
	codexModelCacheMu.Lock()
	if ent, ok := codexModelCache[key]; ok && ent.modTime.Equal(st.ModTime()) && ent.size == st.Size() {
		codexModelCacheMu.Unlock()
		return ent.model
	}
	codexModelCacheMu.Unlock()

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return ""
	}
	model := ""
	for _, line := range strings.Split(string(raw), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.HasPrefix(t, "[") {
			break // stop at first TOML section header
		}
		k, v, ok := strings.Cut(t, "=")
		if !ok || strings.TrimSpace(k) != "model" {
			continue
		}
		v = strings.TrimSpace(v)
		if idx := strings.Index(v, "#"); idx >= 0 {
			v = strings.TrimSpace(v[:idx])
		}
		v = strings.Trim(v, `"'`)
		if v != "" {
			model = v
			break
		}
	}

	codexModelCacheMu.Lock()
	if len(codexModelCache) > 32 {
		clear(codexModelCache)
	}
	codexModelCache[key] = codexModelCacheEntry{
		modTime: st.ModTime(),
		size:    st.Size(),
		model:   model,
	}
	codexModelCacheMu.Unlock()
	return model
}

func (r TurnRequest) sortedMCPNames() []string {
	names := make([]string, 0, len(r.ReadOnlyMCP))
	for name := range r.ReadOnlyMCP {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (r TurnRequest) claudeMCPJSON() ([]byte, bool) {
	if len(r.ReadOnlyMCP) == 0 {
		return nil, false
	}
	servers := map[string]any{}
	for _, name := range r.sortedMCPNames() {
		svc := r.ReadOnlyMCP[name]
		server := map[string]any{"type": "http", "url": svc.URL}
		if svc.BearerEnv != "" {
			server["headers"] = map[string]string{"Authorization": "Bearer ${" + svc.BearerEnv + "}"}
		}
		servers[name] = server
	}
	raw, _ := json.Marshal(map[string]any{"mcpServers": servers})
	return raw, true
}

func (r TurnRequest) writeClaudeMCPFile(configDir string) (string, error) {
	raw, ok := r.claudeMCPJSON()
	if !ok {
		return "", nil
	}
	dir := strings.TrimSpace(configDir)
	if dir == "" {
		if !filepath.IsAbs(r.GroupDir) || r.SessionKey == "" {
			return "", nil
		}
		id := sha256.Sum256([]byte(r.SessionKey))
		dir = filepath.Join(filepath.Dir(filepath.Dir(r.GroupDir)), "private", "claude", fmt.Sprintf("%x", id[:16]))
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "mcp.json")
	if err := writeFileIfChanged(path, raw, 0600); err != nil {
		return "", err
	}
	now := time.Now()
	_ = os.Chtimes(dir, now, now)
	return path, nil
}

func (r TurnRequest) claudeMCP() []string {
	return r.claudeMCPArgs("")
}

func (r TurnRequest) claudeMCPArgs(mcpConfigFile string) []string {
	raw, ok := r.claudeMCPJSON()
	if !ok {
		return []string{"--safe-mode"}
	}
	tools := []string{"Read", "Glob", "Grep", "ToolSearch"}
	if r.trustedOperator() {
		tools = append(tools, "Bash", "Skill", "Agent", "Task")
	}
	var denied []string
	for _, name := range r.sortedMCPNames() {
		svc := r.ReadOnlyMCP[name]
		for _, tool := range svc.DisabledTools {
			denied = append(denied, "mcp__"+name+"__"+tool)
		}
		for _, tool := range svc.Tools {
			tools = append(tools, "mcp__"+name+"__"+tool)
		}
	}
	mcpRef := mcpConfigFile
	if strings.TrimSpace(mcpRef) == "" {
		mcpRef = string(raw)
	}
	args := []string{"--mcp-config", mcpRef, "--allowedTools", strings.Join(tools, ",")}
	if len(denied) > 0 {
		args = append(args, "--disallowedTools", strings.Join(denied, ","))
	}
	return args
}

func normalizePathForCompare(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	s := filepath.ToSlash(filepath.Clean(p))
	if runtime.GOOS == "windows" {
		s = strings.ToLower(s)
	}
	if s == "/" {
		return "/"
	}
	return strings.TrimRight(s, "/")
}

func isPathSameOrAncestor(parent, child string) bool {
	p := normalizePathForCompare(parent)
	c := normalizePathForCompare(child)
	if p == "" || c == "" {
		return false
	}
	if p == "/" {
		return strings.HasPrefix(c, "/")
	}
	return c == p || strings.HasPrefix(c, p+"/")
}

func pathsOverlap(a, b string) bool {
	return isPathSameOrAncestor(a, b) || isPathSameOrAncestor(b, a)
}

func canonicalPath(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", false
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	absResolved, err := filepath.Abs(resolved)
	if err != nil {
		return "", false
	}
	return filepath.Clean(absResolved), true
}

func expandProtectedVariants(paths ...string) []string {
	seen := make(map[string]struct{}, len(paths)*2)
	out := make([]string, 0, len(paths)*2)
	add := func(p string) {
		norm := normalizePathForCompare(p)
		if norm == "" {
			return
		}
		if _, ok := seen[norm]; ok {
			return
		}
		seen[norm] = struct{}{}
		out = append(out, p)
	}
	for _, raw := range paths {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if abs, err := filepath.Abs(raw); err == nil {
			add(filepath.Clean(abs))
		} else {
			add(filepath.Clean(raw))
		}
		if realPath, ok := canonicalPath(raw); ok {
			add(realPath)
		}
	}
	return out
}

func collectExcludedSkillPaths(user, codexSource string, policy skillFilterPolicy) []string {
	if !policy.hasFilteringRules() {
		return nil
	}
	_, allEntries, _ := scanLiveSkillsCached(user, codexSource)
	var out []string
	for _, entry := range allEntries {
		if !policy.allowed(entry.name) {
			out = append(out, entry.rawPath)
		}
	}
	return out
}

func (r TurnRequest) codexHome(source string) (string, error) {
	user, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if source == "" {
		source = filepath.Join(user, ".codex")
	} else {
		source, err = filepath.Abs(source)
		if err != nil {
			return "", err
		}
	}
	// Isolate trusted and restricted CODEX_HOME directories completely so switching
	// back to restricted (or upgrading from legacy private/codex/<hash>) can never
	// inherit previously mirrored trusted skills.
	homeKind := "codex-restricted"
	if r.trustedOperator() {
		homeKind = "codex-trusted"
	}
	dir, err := r.privateHome(homeKind, "auth.json", filepath.Join(source, "auth.json"))
	if err != nil {
		return "", err
	}
	var mirroredSkills map[string]string
	if r.trustedOperator() {
		// Mirror allowed live local skills (~/.agents/skills + ~/.codex/skills + ~/.claude/skills)
		// into the isolated CODEX_HOME so trusted group members get the exact same
		// up-to-date troubleshooting skills on Codex as Claude.
		mirroredSkills = mirrorLiveSkills(user, source, filepath.Join(dir, "skills"), r.skillPolicy())
		if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0700); err != nil {
			return "", err
		}
	}
	var b strings.Builder
	if strings.TrimSpace(r.Model) == "" {
		if inheritedModel := codexModelFromConfig(source); inheritedModel != "" {
			fmt.Fprintf(&b, "model = %q\n", inheritedModel)
		}
	}
	b.WriteString("default_permissions = \"group_read\"\napproval_policy = \"never\"\n[shell_environment_policy]\n")
	if r.trustedOperator() {
		excl, _ := json.Marshal(r.droppedEnvVars("WECOM_BOT_ID", "WECOM_BOT_SECRET", "CLAUDECODE"))
		fmt.Fprintf(&b, "inherit = \"all\"\nexclude = %s\n", excl)
	} else {
		b.WriteString("inherit = \"core\"\nexclude = [\"*TOKEN*\", \"*SECRET*\", \"*PASSWORD*\", \"*KEY*\", \"*COOKIE*\"]\n")
	}
	if runtime.GOOS == "windows" {
		// Windows non-interactive service processes cannot invoke the UAC
		// elevated sandbox helper, and unelevated restricted-token mode
		// refuses deny-read rules. Keep read-only root + scoped network +
		// explicit MCP allowlist; in trusted group mode allow targeted writes
		// to mirrored self-learning skill dirs, configured runtime state,
		// isolated CODEX_HOME, and safe temp dir while keeping repos, worktrees,
		// group dirs, and hidden skills strictly read-only.
		b.WriteString("[windows]\nsandbox = \"unelevated\"\n")
	}
	fmt.Fprintf(&b, "[permissions.group_read.network]\nenabled = %t\n[permissions.group_read.filesystem]\n\":root\" = \"read\"\n", r.trustedOperator())
	// Reject sensitive personal/bot roots as working directories on all OSes.
	botDataDir := filepath.Dir(filepath.Dir(r.GroupDir))
	denied := map[string]bool{}
	for _, path := range []string{user, botDataDir, os.TempDir(), source} {
		denied[strings.ToLower(filepath.ToSlash(filepath.Clean(path)))] = true
	}
	paths := map[string]string{}
	if runtime.GOOS != "windows" {
		for _, path := range []string{user, botDataDir, os.TempDir(), source} {
			paths[filepath.ToSlash(path)] = "deny"
		}
	}
	if r.trustedOperator() {
		r.grantCodexWrites(paths, user, botDataDir, source, dir, mirroredSkills)
	} else if runtime.GOOS != "windows" {
		hiddenRaw := collectExcludedSkillPaths(user, source, r.skillPolicy())
		for _, hp := range expandProtectedVariants(hiddenRaw...) {
			paths[filepath.ToSlash(hp)] = "deny"
		}
	}
	for _, path := range append(append([]string{r.GroupDir, r.WorkDir}, r.ExtraDirs...), r.SkillDirs...) {
		if path == "" {
			continue
		}
		cleanKey := strings.ToLower(filepath.ToSlash(filepath.Clean(path)))
		if denied[cleanKey] {
			return "", errors.New("工作目录不能是个人或机器人配置目录")
		}
		if runtime.GOOS != "windows" {
			slash := filepath.ToSlash(path)
			if paths[slash] != "write" && paths[slash] != "deny" {
				paths[slash] = "read"
			}
		}
	}
	if runtime.GOOS != "windows" {
		if exe, err := os.Executable(); err == nil {
			paths[filepath.ToSlash(filepath.Dir(exe))] = "deny"
			if wd, e := os.Getwd(); e == nil {
				paths[filepath.ToSlash(filepath.Join(wd, "config.yaml"))] = "deny"
			}
		}
	}
	pathKeys := make([]string, 0, len(paths))
	for key := range paths {
		pathKeys = append(pathKeys, key)
	}
	slices.Sort(pathKeys)
	for _, key := range pathKeys {
		fmt.Fprintf(&b, "%q = %q\n", key, paths[key])
	}
	for _, name := range r.sortedMCPNames() {
		svc := r.ReadOnlyMCP[name]
		tools, _ := json.Marshal(svc.Tools)
		fmt.Fprintf(&b, "[mcp_servers.%s]\nurl = %q\nenabled_tools = %s\n", name, svc.URL, tools)
		b.WriteString("default_tools_approval_mode = \"approve\"\n")
		if svc.BearerEnv != "" {
			fmt.Fprintf(&b, "bearer_token_env_var = %q\n", svc.BearerEnv)
		}
	}
	if err := writeFileIfChanged(filepath.Join(dir, "config.toml"), []byte(b.String()), 0600); err != nil {
		return "", err
	}
	return dir, nil
}
