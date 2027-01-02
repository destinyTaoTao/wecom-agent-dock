package bot

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

// Never persist questions, quoted text, URLs or credentials in routing metadata.
type turnRoute struct {
	Servers     []string `json:"Servers,omitempty"`
	MissingEnvs []string `json:"MissingEnvs,omitempty"` // normalized env IDs only (e.g. "SIT2")
	NativeEnvs  []string `json:"NativeEnvs,omitzero"`   // nil: no preference; []: no target left after exclusions
	Skill       string   `json:"Skill,omitempty"`
}

type routeDecision struct {
	MCP           map[string]config.ReadOnlyServer
	ScopedServers []string
	MissingEnvs   []string
	Skill         string
	EnvNote       string
}

// A NUL represents a known, configured scope during comparison parsing only.
// Missing explicit numbered environments are still reported, without fallback.
const (
	envSpan         = `(?:sit-?\d+|测试\d+|\x00)`
	exclusiveEnvCue = `(?:只在|仅在|只看|仅看|只查|仅查|只对比|仅对比|只比较|仅比较|局限在|限定在)`
	nativeEnvList   = `(?:默认环境|` + envSpan + `(?:\s*(?:和|与|跟|及|、|/|vs\.?)\s*` + envSpan + `)*)`
)

var (
	reExplicitSITRaw       = regexp.MustCompile(`(?i)sit-?\d+`)
	reExplicitCNSIT        = regexp.MustCompile(`测试(\d+)`)
	reExplicitEnvSpan      = regexp.MustCompile(`(?i)` + envSpan)
	reNormalizedSITEnv     = regexp.MustCompile(`^SIT\d+$`)
	reCrossEnvPreposition  = regexp.MustCompile(`(?i)(?:和|与|跟|同|拿)\s*` + envSpan + `\s*(?:做?对比|做?比较|比一下|对比|比较)`)
	reCrossEnvAfterCompare = regexp.MustCompile(`(?i)(?:对比|比较)(?:一下|下)?(?:和|与|跟)\s*` + envSpan)
	reExclusiveSingleEnv   = regexp.MustCompile(`(?i)` + exclusiveEnvCue + `\s*` + envSpan)
	reNativeSelection      = regexp.MustCompile(`(?i)(?:` + exclusiveEnvCue + `|切换到|切到|切回|换到|改查)\s*` + nativeEnvList)
	reExcludedEnv          = regexp.MustCompile(`(?i)(?:不要|不许|禁止|排除掉?|不|(?:^|[\s，,。；;请])别)(?:再)?(?:使用|用|去|查询|查|看|访问|在|改查|切回|切换到|切到)?\s*` + nativeEnvList)
	reInEnvCompareScope    = regexp.MustCompile(`(?i)在\s*` + envSpan + `\s*(?:环境)?(?:内|内部|中|里|里面|下)\s*(?:[^，,。！？!?;；]{0,6})(?:对比|比较)`)
	reCompareInEnv         = regexp.MustCompile(`(?i)(?:对比|比较)(?:一下|下)?\s*` + envSpan + `\s*(?:环境)?(?:内部?|中|里|里面|下)`)
	reNonEnvPairConj       = regexp.MustCompile(`(?i)(?:以及|及其|和|与|跟|同|及|、|，|,|\s+/\s+|\bvs\.?\b)`)
)

func selectRoute(cfg *config.Config, group, text string, previous turnRoute, skill string, resume bool) (map[string]config.ReadOnlyServer, string) {
	selected, nextSkill, _ := selectRouteWithEnv(cfg, "", group, text, previous, skill, resume)
	return selected, nextSkill
}

func selectRouteWithEnv(cfg *config.Config, defaultEnv, groupFallback, text string, previous turnRoute, skill string, resume bool) (map[string]config.ReadOnlyServer, string, string) {
	rr := selectRouteWithEnvCaps(cfg, defaultEnv, groupFallback, text, previous, skill, resume, true)
	return rr.MCP, rr.Skill, rr.EnvNote
}

func isASCIIAlphaNumByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// extractExplicitEnvTargets identifies unambiguous target environment tokens
// mentioned in the current question text (never quoted text).
// Bare English "dev" is intentionally left to configured server scopes so
// ordinary code questions like "dev 分支" do not trigger false missing-env warnings.
func extractExplicitEnvTargets(text string) []string {
	low := strings.ToLower(strings.TrimSpace(text))
	if low == "" {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	add := func(env string) {
		if env == "" {
			return
		}
		if _, ok := seen[env]; ok {
			return
		}
		seen[env] = struct{}{}
		out = append(out, env)
	}
	for _, loc := range reExplicitSITRaw.FindAllStringIndex(low, -1) {
		start, end := loc[0], loc[1]
		if start > 0 && isASCIIAlphaNumByte(low[start-1]) {
			continue
		}
		if end < len(low) && isASCIIAlphaNumByte(low[end]) {
			continue
		}
		add(strings.ReplaceAll(low[start:end], "-", ""))
	}
	for _, m := range reExplicitCNSIT.FindAllStringSubmatchIndex(low, -1) {
		end := m[1]
		if end < len(low) && low[end] >= '0' && low[end] <= '9' {
			continue
		}
		add("sit" + low[m[2]:m[3]])
	}
	return out
}

var (
	setDigits   = map[string]string{"一": "1", "二": "2", "三": "3", "四": "4", "五": "5", "六": "6", "七": "7", "八": "8", "九": "9"}
	numberedSet = regexp.MustCompile(`(?:第\s*)?([1-9][0-9]*|[一二三四五六七八九])\s*套`)
	setPrefix   = regexp.MustCompile(`(?:查|看|查下|看下|查一下|看一下|对比|比较|核对|排除掉?|切到|换到|切回|切换到|去|在|用|从|和|与|跟|环境|[，,：:、。？！])$`)
	setSuffix   = regexp.MustCompile(`(?i)^(?:$|redis|mysql|sql|k8s|pod|[a-z][a-z0-9]*[-_][a-z0-9]|[，,：:、。？！?!]|环境|日志|活动|订单|流水|优惠券|发券|服务|接口|数据库?|配置|请求|问题|结果|异常|错误|测试|对比|比较|做对比|做比较|核实|排查|的|看|查|上|里|中|下|和|与|跟|呢)`)
	devBranch   = regexp.MustCompile(`(?i)(?:\bdev\b\s*分支|分支\s*[:：]?\s*\bdev\b)`)
)

// Normalize only the routing copy. A numbered deployment can use local
// shorthand without adding every spelling to every server. Prefer explicit
// aliases and require query context to avoid mistaking quantities for scopes.
func environmentText(cfg *config.Config, text string) string {
	text = devBranch.ReplaceAllString(text, "分支")
	if cfg == nil || !strings.Contains(text, "套") {
		return text
	}
	numbered := cfg.NativeGroupMode() != ""
	aliases := map[string]bool{}
	for _, server := range cfg.ReadOnlyMCP {
		if len(server.Scopes) > 0 && numberedEnvironment(strings.TrimSpace(server.Scopes[0])) != "" {
			numbered = true
		}
		for _, scope := range server.Scopes {
			aliases[strings.TrimSpace(scope)] = true
		}
	}
	if !numbered {
		return text
	}
	return expandNumberedSets(text, aliases)
}

func expandNumberedSets(text string, aliases map[string]bool) string {
	var out strings.Builder
	last := 0
	for _, loc := range numberedSet.FindAllStringSubmatchIndex(text, -1) {
		first, end := loc[0], loc[1]
		// Only adjacent words can introduce a scope. Keep regexp work bounded
		// when processing long group notes or many comparisons.
		before := strings.TrimSpace(text[max(0, first-48):first])
		after := strings.TrimLeftFunc(text[end:], unicode.IsSpace)
		if aliases[text[first:end]] || before != "" && !setPrefix.MatchString(before) ||
			!setSuffix.MatchString(after) || strings.HasPrefix(after, "活动方案") {
			continue
		}
		n := text[loc[2]:loc[3]]
		if digit, ok := setDigits[n]; ok {
			n = digit
		}
		out.WriteString(text[last:first])
		out.WriteString(" sit" + n + " ")
		last = end
	}
	if last == 0 {
		return text
	}
	out.WriteString(text[last:])
	return strings.TrimSpace(out.String())
}

// For MCP servers scopes[0] is the environment name and the rest are aliases.
// An ambiguous alias cannot silently become the persisted group default.
func environmentKey(cfg *config.Config, raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	if low == "开发环境" && cfg.NativeGroupMode() != "" && cfg.NativeDevSIT > 0 {
		return fmt.Sprintf("sit%d", cfg.NativeDevSIT)
	}
	var key string
	for _, server := range cfg.ReadOnlyMCP {
		for _, scope := range server.Scopes {
			if strings.EqualFold(strings.TrimSpace(scope), low) {
				name := strings.ToLower(strings.TrimSpace(server.Scopes[0]))
				if key != "" && key != name {
					return ""
				}
				key = name
			}
		}
	}
	if key != "" {
		return key
	}
	return numberedEnvironment(environmentText(cfg, low))
}

// A native environment label is context, not an MCP route. Accept a single
// name only in explicit /env or structured /init fields, never as a legacy
// positional argument (where a branch or repository name is equally valid).
var nativeEnv = regexp.MustCompile(`^[\p{L}0-9][\p{L}0-9._-]{0,31}$`)

func nativeEnvironmentName(raw string) string {
	if nativeEnv.MatchString(strings.TrimSpace(raw)) && len(extractExplicitEnvTargets(raw)) <= 1 {
		return strings.ToLower(strings.TrimSpace(raw))
	}
	return ""
}

func numberedEnvironment(raw string) string {
	n := strings.Replace(strings.ToLower(raw), "sit-", "sit", 1)
	n = strings.Replace(n, "测试", "sit", 1)
	if reNormalizedSITEnv.MatchString(strings.ToUpper(n)) {
		return n
	}
	return ""
}

// A native CLI owns its server catalog. Pass it the requested environments,
// including unavailable targets, without selecting any gateway MCP servers.
func nativeTargets(cfg *config.Config, text, defaultEnv string, previous []string) []string {
	text = expandNumberedSets(text, nil)
	// Resolve on the routing copy so switches and exclusions see the same SIT ID.
	if strings.Contains(text, "开发环境") {
		dev := numberedEnvironment(environmentKey(cfg, "开发环境"))
		if dev == "" {
			return []string{} // An unresolved explicit environment cannot inherit the last one.
		}
		text = strings.ReplaceAll(text, "开发环境", " "+dev+" ")
	}
	env := environmentKey(cfg, defaultEnv)
	if env == "" {
		env = nativeEnvironmentName(defaultEnv)
	}
	// "不要查 SIT6" cannot select SIT6, even via an earlier turn or /env.
	var excluded []string
	text = reExcludedEnv.ReplaceAllStringFunc(text, func(clause string) string {
		if refersToDefaultEnv(clause) {
			excluded = append(excluded, env)
		} else {
			excluded = append(excluded, extractExplicitEnvTargets(clause)...)
		}
		return " "
	})
	// Keep the destination of a switch, or the entire list in "只查 SIT2 和 SIT6".
	if loc := reNativeSelection.FindStringIndex(text); loc != nil && (loc[1] == len(text) || !isASCIIAlphaNumByte(text[loc[1]])) {
		text = text[loc[0]:loc[1]]
	}
	targets := extractExplicitEnvTargets(text)
	if len(targets) != 0 {
		sort.Strings(targets)
	} else if previous != nil && !refersToDefaultEnv(text) {
		targets = previous
	} else if env != "" {
		targets = []string{env}
	}
	if len(excluded) == 0 {
		return targets
	}
	// Preserve an explicit empty selection on follow-ups until a new target is given.
	allowed := make([]string, 0, len(targets))
	for _, target := range targets {
		if !slices.Contains(excluded, target) {
			allowed = append(allowed, target)
		}
	}
	return allowed
}

// A role such as dev, a repository name or the escalation template may
// coincidentally be an environment alias. Prefer explicit environment notes,
// then the free-form background. Never infer two data sources from metadata.
func groupEnvironmentHint(cfg *config.Config, contextMD, branch string) string {
	var notes, background []string
	skipField := false
	for _, line := range strings.Split(contextMD, "\n") {
		// A document hostname or acceptance example is not a routing hint.
		// Include continuation lines in the same generated metadata field.
		if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "  ") {
			skipField = strings.HasPrefix(line, "- 飞书文档：") || strings.HasPrefix(line, "- 迭代需求：")
		}
		if skipField {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- "))
		if line == "# 排查规则" {
			break
		}
		if strings.HasPrefix(line, "环境说明：") {
			notes = append(notes, strings.TrimPrefix(line, "环境说明："))
			continue
		}
		if key, value, ok := splitInitKVLine(line); ok {
			if key == "env" {
				notes = append(notes, value)
			}
			if key != "background" {
				continue
			}
		}
		if strings.HasPrefix(line, "默认视角：") || strings.HasPrefix(line, "绑定项目：") || strings.HasPrefix(line, "当前迭代：") || strings.HasPrefix(line, "群内资料：") {
			continue
		}
		background = append(background, line)
	}
	if len(notes) > 0 {
		return detectSingleEnvironment(cfg, strings.Join(notes, "\n"))
	}
	background = append(background, extractExplicitEnvTargets(branch)...)
	return detectSingleEnvironment(cfg, strings.Join(background, "\n"))
}

func detectSingleEnvironment(cfg *config.Config, text string) string {
	text = environmentText(cfg, text)
	labels := map[string]bool{}
	for _, s := range selectScopedMCP(cfg, text) {
		labels[strings.ToLower(strings.TrimSpace(s.Scopes[0]))] = true
	}
	for _, name := range extractExplicitEnvTargets(text) {
		labels[environmentKey(cfg, name)] = true
	}
	if len(labels) == 1 {
		for key := range labels {
			return key
		}
	}
	return ""
}

func comparisonText(text string, servers map[string]config.ReadOnlyServer) string {
	if len(servers) == 0 || (!strings.Contains(text, "对比") && !strings.Contains(text, "比较")) {
		return text
	}
	low := strings.ToLower(text)
	var scopes []string
	for _, srv := range servers {
		for _, raw := range srv.Scopes {
			sc := strings.ToLower(strings.TrimSpace(raw))
			if config.MatchesScopeToken(low, sc) {
				scopes = append(scopes, sc)
			}
		}
	}
	// Longest first, so an alias and its prefix are never split into two operands.
	slices.SortFunc(scopes, func(a, b string) int { return len(b) - len(a) })
	for _, sc := range scopes {
		var b strings.Builder
		for {
			i := config.ScopeIndex(low, sc)
			if i < 0 {
				break
			}
			b.WriteString(low[:i])
			b.WriteByte(0)
			low = low[i+len(sc):]
		}
		b.WriteString(low)
		low = b.String()
	}
	return low
}

func selectScopedMCP(cfg *config.Config, text string) map[string]config.ReadOnlyServer {
	out := map[string]config.ReadOnlyServer{}
	if cfg == nil || strings.TrimSpace(text) == "" {
		return out
	}
	for name, svc := range cfg.SelectReadOnlyMCP("", text) {
		if len(svc.Scopes) > 0 {
			out[name] = svc
		}
	}
	return out
}

func refersToDefaultEnv(text string) bool {
	return strings.Contains(text, "默认环境")
}

func refersToPreviousEnv(text string) bool {
	for _, cue := range []string{"上个环境", "上一个环境", "原环境", "原来环境", "原来的环境", "之前环境", "之前的环境", "刚才的环境", "刚才那个环境", "当前环境", "刚才那套环境"} {
		if strings.Contains(text, cue) {
			return true
		}
	}
	return false
}

func refersToPluralPrevEnvs(text string) bool {
	for _, cue := range []string{"这两个环境", "这两套环境", "那两个环境", "那两套环境", "两个环境", "两套环境"} {
		if strings.Contains(text, cue) {
			return true
		}
	}
	return false
}

func refersToOtherEnv(text string) bool {
	for _, cue := range []string{"跨环境", "不同环境", "其他环境", "别的环境", "另一个环境", "另一套环境"} {
		if strings.Contains(text, cue) {
			return true
		}
	}
	return false
}

func refersToMultipleEnvs(text string) bool {
	return refersToPluralPrevEnvs(text) || refersToOtherEnv(text)
}

func startsWithEnvOrTemporalRef(s string) bool {
	s = strings.TrimSpace(s)
	for _, prefix := range []string{"上次", "上轮", "之前", "刚才", "原来", "默认", "上个", "上一个", "当前", "别的", "其他", "另一", "跨环境", "环境"} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func startsWithClauseCue(s string) bool {
	s = strings.TrimSpace(s)
	for _, prefix := range []string{
		"顺便", "对比", "比较", "再", "继续", "接着", "看看", "看下", "看一下", "查",
		"帮", "请", "麻烦", "确认", "核对", "检查", "验证", "排查", "分析", "说明",
		"告诉", "如果", "但是", "不过", "然后", "所以", "因为", "并且", "而且",
		"另外", "同时", "谢谢", "感谢", "或者", "还是", "先",
	} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func trimLeftOperandPrefixes(s string) string {
	s = strings.TrimSpace(s)
	// Keep only the current clause fragment after the last clause punctuation.
	if idx := strings.LastIndexAny(s, "。！？!?;；\n，,"); idx >= 0 {
		s = strings.TrimSpace(s[idx+utf8RuneLenAt(s, idx):])
	}
	prefixes := []string{
		"顺便再对比", "顺便再比较", "顺便对比", "顺便比较",
		"再对比", "再比较", "继续对比", "继续比较",
		"对比一下", "比较一下", "对比下", "比较下", "对比", "比较",
		"只在", "仅在", "在",
		"环境下", "环境中", "环境内", "环境里", "环境的",
		"内部", "里面", "里的", "内的", "中的", "内", "里", "中", "的", "下",
	}
	for {
		changed := false
		for _, p := range prefixes {
			if strings.HasPrefix(s, p) {
				s = strings.TrimSpace(strings.TrimPrefix(s, p))
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return s
}

func utf8RuneLenAt(s string, idx int) int {
	for i, r := range s[idx:] {
		if i == 0 {
			return len(string(r))
		}
	}
	return 1
}

func trimRightOperandClause(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "。！？!?;；\n，,"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func hasAnySuffix(s string, suffixes ...string) bool {
	for _, suf := range suffixes {
		if strings.HasSuffix(s, suf) {
			return true
		}
	}
	return false
}

// isLexicalConjunction reports whether a single-character conjunction candidate
// (such as "及", "同", "与", "跟", "和") is actually embedded inside an ordinary
// Chinese compound word (e.g. "涉及", "及时", "提及", "同步", "参与", "跟踪")
// rather than coordinating two distinct business objects.
func isLexicalConjunction(sep, rawLeft, rawRight, left, right string) bool {
	switch sep {
	case "及":
		if hasAnyPrefix(right, "的", "了", "过", "着", "到", "于", "性", "率", "度") {
			return true
		}
		if hasAnyPrefix(rawRight, "时", "早", "格", "至", "第", "龄", "冠", "笄", "待", "防", "乌") {
			return true
		}
		if hasAnySuffix(rawLeft,
			"来不", "来得", "力所能", "触手可", "措手不", "迫不", "猝不", "过犹不",
			"望尘莫", "后悔莫", "遥不可", "鞭长莫",
		) {
			return true
		}
		if hasAnySuffix(rawLeft, "涉", "波", "普", "顾", "危", "累", "殃", "惠", "遍", "谈", "论", "言", "推", "追", "赶", "莫", "企", "不") {
			return true
		}
		if strings.HasSuffix(rawLeft, "提") && !strings.HasSuffix(rawLeft, "自提") {
			return true
		}
		if strings.HasSuffix(rawLeft, "触") && !strings.HasSuffix(rawLeft, "接触") {
			return true
		}
		if left == "能" || left == "可" || left == "得" {
			return true
		}
	case "同":
		if hasAnySuffix(rawLeft, "不", "相", "合", "共", "协", "认", "雷", "等", "一", "如", "连") ||
			hasAnyPrefix(rawRight, "步", "时", "一", "样", "等", "比", "期", "类", "名", "款", "批", "城", "事", "学", "仁", "行", "意", "情", "化", "的", "了") {
			return true
		}
	case "与":
		if hasAnySuffix(rawLeft, "参", "给", "赋", "赠", "授", "交") ||
			hasAnyPrefix(rawRight, "其", "之", "会", "者", "否", "共", "的", "了") {
			return true
		}
	case "跟":
		if hasAnyPrefix(rawRight, "踪", "进", "随", "着", "单", "风", "头", "班", "的", "了") {
			return true
		}
	case "和":
		if hasAnySuffix(rawLeft, "求", "总", "温", "柔", "缓", "平", "中", "饱", "附", "调", "融", "亲", "随") ||
			hasAnyPrefix(rawRight, "谐", "平", "解", "缓", "气", "尚", "的", "了") {
			return true
		}
	}
	return false
}

// hasNonEnvObjectPair reports whether a single-environment comparison already
// names two non-environment comparison operands (e.g. "顺便比较 SIT1 内订单 A 及订单 B 的状态"
// or "顺便比较 SIT1 订单 A 和/与/、/，订单 B 的状态") within a non-environment segment.
func hasNonEnvObjectPair(text string) bool {
	if reCrossEnvPreposition.MatchString(text) || reCrossEnvAfterCompare.MatchString(text) {
		return false
	}
	segments := reExplicitEnvSpan.Split(text, -1)
	for _, seg := range segments {
		for _, loc := range reNonEnvPairConj.FindAllStringIndex(seg, -1) {
			sep := seg[loc[0]:loc[1]]
			isComma := sep == "，" || sep == ","
			rawLeft := seg[:loc[0]]
			rawRight := seg[loc[1]:]
			left := trimLeftOperandPrefixes(rawLeft)
			right := trimRightOperandClause(rawRight)
			if left == "" || right == "" {
				continue
			}
			if isLexicalConjunction(sep, rawLeft, rawRight, left, right) {
				continue
			}
			if startsWithEnvOrTemporalRef(left) || startsWithEnvOrTemporalRef(right) {
				continue
			}
			if isComma && (startsWithClauseCue(left) || startsWithClauseCue(right)) {
				continue
			}
			return true
		}
	}
	return false
}

func hasIntraEnvCompareCue(text string) bool {
	if reExclusiveSingleEnv.MatchString(text) || reInEnvCompareScope.MatchString(text) || reCompareInEnv.MatchString(text) {
		return true
	}
	// Called only after the route has resolved to a single distinct target.
	if len(reExplicitEnvSpan.FindAllStringIndex(text, 2)) == 2 {
		return true
	}
	sanitized := text
	for _, envPhrase := range []string{"这两个环境", "这两套环境", "那两个环境", "那两套环境", "两个环境", "两套环境"} {
		sanitized = strings.ReplaceAll(sanitized, envPhrase, "")
	}
	for _, cue := range []string{
		"两笔", "两条", "两个", "两次", "两张", "两份", "两单", "两批", "两组", "两种", "两套",
		"这两", "这俩",
		"多笔", "多条", "多个", "多次", "多单", "多张", "多份", "多批", "多组", "多种",
		"各笔", "各条", "各个", "各批", "几笔", "几条", "几个",
		"前后", "新旧", "之间", "互相", "相互", "彼此",
	} {
		if strings.Contains(sanitized, cue) {
			return true
		}
	}
	return hasNonEnvObjectPair(text)
}

// isImplicitPrevCompare returns true only when a single-env comparison uses
// explicit cross-env comparison phrasing against the previous turn (such as
// "顺便对比下 SIT6 的缓存" or "和 SIT6 对比一下"), never for intra-env
// comparisons such as "再比较 SIT3 两笔订单的状态" or "顺便比较 SIT1 订单 A 和订单 B 的状态".
func isImplicitPrevCompare(text string) bool {
	if !strings.Contains(text, "对比") && !strings.Contains(text, "比较") {
		return false
	}
	if hasIntraEnvCompareCue(text) {
		return false
	}
	for _, cue := range []string{"顺便对比", "顺便比较", "顺便再对比", "顺便再比较"} {
		if strings.Contains(text, cue) {
			return true
		}
	}
	return reCrossEnvPreposition.MatchString(text) || reCrossEnvAfterCompare.MatchString(text)
}

func collectEnvLabels(servers map[string]config.ReadOnlyServer, missingEnvs []string) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(lbl string) {
		lbl = strings.ToUpper(strings.TrimSpace(lbl))
		if lbl == "" {
			return
		}
		if _, ok := seen[lbl]; ok {
			return
		}
		seen[lbl] = struct{}{}
		out = append(out, lbl)
	}
	for name, svc := range servers {
		if len(svc.Scopes) == 0 {
			continue
		}
		lbl := strings.TrimSpace(svc.Scopes[0])
		if lbl == "" {
			lbl = name
		}
		add(lbl)
	}
	for _, m := range missingEnvs {
		add(m)
	}
	sort.Strings(out)
	return out
}

func countDistinctEnvTargets(servers map[string]config.ReadOnlyServer, missingEnvs []string) int {
	return len(collectEnvLabels(servers, missingEnvs))
}

func normalizeMissingEnvList(raw []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, item := range raw {
		u := strings.ToUpper(strings.TrimSpace(item))
		if u == "" || !reNormalizedSITEnv.MatchString(u) {
			continue
		}
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	sort.Strings(out)
	return out
}

// selectRouteWithEnvCaps parses explicit targets and references (named envs,
// "默认环境", "上个环境"/"原环境"), resolves the target set first, and then
// maps it to configured scoped MCP servers:
//  1. Explicit targets/references in current user text (missing explicit
//     targets keep their gap and never silently fall back to another env)
//  2. Sticky environment (or missing-env gap) from the active thread
//  3. Explicit group default environment (g.DefaultEnv) — never falls back to
//     stale CONTEXT.md/branch when set
//  4. Free-text group fallback (CONTEXT.md + branch) only when defaultEnv is unset
//
// Unscoped servers are always kept when the adapter supports controlled MCP.
func selectRouteWithEnvCaps(cfg *config.Config, defaultEnv, groupFallback, text string, previous turnRoute, skill string, resume, supportsScopedMCP bool) routeDecision {
	selected := map[string]config.ReadOnlyServer{}
	for name, svc := range cfg.ReadOnlyMCP {
		if len(svc.Scopes) == 0 {
			selected[name] = svc
		}
	}

	text = environmentText(cfg, strings.TrimSpace(text))
	follow := resume || strings.HasSuffix(strings.TrimRight(text, "？?"), "呢")
	for _, prefix := range []string{"继续", "接着", "再", "刚才", "上面", "那", "这个", "还有", "然后", "顺便", "具体", "为什么", "怎么", "对比", "比较", "换到", "切到", "切回"} {
		if strings.HasPrefix(text, prefix) {
			follow = true
			break
		}
	}
	if follow && skill == "" && cfg.ReadOnlySkills[previous.Skill] != "" {
		skill = previous.Skill
	}

	// Step 1: Resolve explicit named targets from current question text (never quoteText).
	namedServers := selectScopedMCP(cfg, text)
	var namedMissing []string
	addUnique := func(dst *[]string, env string) {
		u := strings.ToUpper(strings.TrimSpace(env))
		if u == "" || slices.Contains(*dst, u) {
			return
		}
		*dst = append(*dst, u)
	}
	for _, env := range extractExplicitEnvTargets(text) {
		matched := selectScopedMCP(cfg, env)
		if len(matched) > 0 {
			for name, svc := range matched {
				namedServers[name] = svc
			}
		} else {
			addUnique(&namedMissing, env)
		}
	}
	hasNamed := len(namedServers) > 0 || len(namedMissing) > 0
	refDefault := refersToDefaultEnv(text)
	refPrev := refersToPreviousEnv(text)
	refMulti := refersToMultipleEnvs(text)
	hasExplicit := hasNamed || refDefault || refPrev

	// Re-validate previous thread servers and missing env targets against current config.
	prevServers := map[string]config.ReadOnlyServer{}
	for _, name := range previous.Servers {
		if svc, ok := cfg.ReadOnlyMCP[name]; ok && len(svc.Scopes) > 0 {
			prevServers[name] = svc
		}
	}
	var prevMissing []string
	for _, env := range normalizeMissingEnvList(previous.MissingEnvs) {
		matched := selectScopedMCP(cfg, strings.ToLower(env))
		if len(matched) > 0 {
			for name, svc := range matched {
				prevServers[name] = svc
			}
		} else {
			prevMissing = append(prevMissing, env)
		}
	}
	hasPrevious := len(prevServers) > 0 || len(prevMissing) > 0

	var missingEnvs []string
	addMissing := func(env string) { addUnique(&missingEnvs, env) }
	addPrev := func() bool {
		added := false
		for name, svc := range prevServers {
			if _, exists := selected[name]; !exists {
				selected[name] = svc
				added = true
			}
		}
		for _, m := range prevMissing {
			if !slices.Contains(missingEnvs, m) {
				addMissing(m)
				added = true
			}
		}
		return added
	}

	defaultEnv = strings.TrimSpace(defaultEnv)
	fromDefaultEnv := false
	defaultEnvUnset := false
	addDefault := func(asSoleDefault, explicitDefaultRef bool) {
		if defaultEnv != "" {
			matched := selectScopedMCP(cfg, defaultEnv)
			if len(matched) > 0 {
				for name, svc := range matched {
					selected[name] = svc
				}
			} else {
				addMissing(defaultEnv)
				if asSoleDefault {
					fromDefaultEnv = true
				}
			}
			return
		}
		matched := selectScopedMCP(cfg, groupFallback)
		if len(matched) > 0 {
			for name, svc := range matched {
				selected[name] = svc
			}
		} else if explicitDefaultRef {
			defaultEnvUnset = true
		}
	}

	prevDistinctCount := countDistinctEnvTargets(prevServers, prevMissing)
	var ambiguousPrevEnvs []string

	// Step 2: Assemble the target set according to explicit targets/references or fallback order.
	if hasExplicit {
		for name, svc := range namedServers {
			selected[name] = svc
		}
		for _, m := range namedMissing {
			addMissing(m)
		}
		if refDefault {
			addDefault(!hasNamed && !refPrev, true)
		}
		if refPrev {
			if prevDistinctCount == 1 {
				addPrev()
			} else if prevDistinctCount > 1 {
				// Singular previous-env reference ("上个环境"/"原环境") is ambiguous
				// when the previous turn spanned multiple environments; keep only
				// explicitly named targets and ask the user to clarify.
				ambiguousPrevEnvs = collectEnvLabels(prevServers, prevMissing)
			}
		}
		if hasNamed && !refDefault && !refPrev && countDistinctEnvTargets(namedServers, namedMissing) == 1 {
			if isImplicitPrevCompare(comparisonText(text, namedServers)) {
				if prevDistinctCount == 1 {
					addPrev()
				} else if prevDistinctCount > 1 {
					ambiguousPrevEnvs = collectEnvLabels(prevServers, prevMissing)
				}
			} else if refMulti {
				if prevDistinctCount == 1 {
					if !addPrev() {
						addDefault(false, false)
					}
				} else if prevDistinctCount == 0 {
					addDefault(false, false)
				} else {
					ambiguousPrevEnvs = collectEnvLabels(prevServers, prevMissing)
				}
			}
		}
	} else if hasPrevious {
		addPrev()
		// Reuse existing multi-env history directly when the user continues comparing
		// "这两个环境"; only pull in defaultEnv when history has <2 environments.
		if refMulti && prevDistinctCount < 2 {
			addDefault(false, false)
		}
	} else {
		addDefault(true, false)
	}

	sort.Strings(missingEnvs)
	var scopedServers []string
	for name, svc := range selected {
		if len(svc.Scopes) > 0 {
			scopedServers = append(scopedServers, name)
		}
	}
	sort.Strings(scopedServers)

	envNote := formatActiveEnvNote(selected, missingEnvs, ambiguousPrevEnvs, fromDefaultEnv, defaultEnvUnset, supportsScopedMCP)
	mountedMCP := selected
	if !supportsScopedMCP {
		mountedMCP = nil
	}
	return routeDecision{
		MCP:           mountedMCP,
		ScopedServers: scopedServers,
		MissingEnvs:   normalizeMissingEnvList(missingEnvs),
		Skill:         skill,
		EnvNote:       envNote,
	}
}

func formatActiveEnvNote(selected map[string]config.ReadOnlyServer, missingEnvs, ambiguousPrevEnvs []string, fromDefaultEnv, defaultEnvUnset, supportsScopedMCP bool) string {
	var scopedNames []string
	var generalNames []string
	envSeen := map[string]struct{}{}
	var envLabels []string
	for name, svc := range selected {
		if len(svc.Scopes) == 0 {
			generalNames = append(generalNames, name)
			continue
		}
		scopedNames = append(scopedNames, name)
		lbl := strings.ToUpper(strings.TrimSpace(svc.Scopes[0]))
		if lbl != "" {
			if _, ok := envSeen[lbl]; !ok {
				envSeen[lbl] = struct{}{}
				envLabels = append(envLabels, lbl)
			}
		}
	}
	sort.Strings(scopedNames)
	sort.Strings(generalNames)
	sort.Strings(envLabels)

	missing := make([]string, 0, len(missingEnvs))
	missingSeen := map[string]struct{}{}
	for _, m := range missingEnvs {
		u := strings.ToUpper(strings.TrimSpace(m))
		if u == "" {
			continue
		}
		if _, ok := missingSeen[u]; !ok {
			missingSeen[u] = struct{}{}
			missing = append(missing, u)
		}
	}
	sort.Strings(missing)

	if !supportsScopedMCP {
		targetSeen := map[string]struct{}{}
		var targets []string
		for _, lbl := range append(append([]string{}, envLabels...), missing...) {
			if _, ok := targetSeen[lbl]; !ok {
				targetSeen[lbl] = struct{}{}
				targets = append(targets, lbl)
			}
		}
		if len(targets) == 0 && len(scopedNames) > 0 {
			targets = scopedNames
		}
		sort.Strings(targets)
		if len(targets) > 0 {
			return fmt.Sprintf(
				"本轮目标环境：%s（当前引擎未接入受控只读 MCP，无法直接调用数据库、Redis 或 GitNexus 等 MCP 工具；仅可基于本地代码与群文档做只读排查，如问题需查该环境实时数据请明确告知缺口，切勿宣称已调用或虚构结果）。",
				strings.Join(targets, "、"),
			)
		}
		if len(generalNames) > 0 {
			return "当前引擎在受控会话中未接入只读 MCP 工具（仅可基于本地代码与群文档做只读排查；如问题需调用数据库、Redis 或 GitNexus 等 MCP 服务，请明确告知缺口，切勿宣称已调用或虚构结果）。"
		}
		return ""
	}

	if len(scopedNames) > 0 {
		target := strings.Join(envLabels, "、")
		if target == "" {
			target = strings.Join(scopedNames, "、")
		}
		extra := ""
		if len(generalNames) > 0 {
			extra = "；通用只读 MCP：" + strings.Join(generalNames, "、")
		}
		missingPart := ""
		if len(missing) > 0 {
			missingPart = fmt.Sprintf("；目标环境 %s 当前未配置对应只读 MCP 服务（缺少该环境库/缓存工具，请明确说明缺口，禁止改查其他环境替代）", strings.Join(missing, "、"))
		}
		if defaultEnvUnset {
			missingPart += "；群默认环境当前未设置（未额外挂载默认环境工具，请明确说明或先由管理员执行 /env 设置）"
		}
		if len(ambiguousPrevEnvs) > 0 {
			missingPart += fmt.Sprintf("；上一轮同时涉及 %s，指代「上个环境」存在歧义，暂仅挂载已明确的环境，请先向用户确认另一对比环境后再做跨环境查询", strings.Join(ambiguousPrevEnvs, "、"))
		}
		return fmt.Sprintf(
			"本轮生效环境：%s（已挂载环境工具：%s%s）%s。历史群背景（CONTEXT.md）或旧备注中的环境说明不得覆盖本轮生效环境。",
			target,
			strings.Join(scopedNames, "、"),
			extra,
			missingPart,
		)
	}
	if len(missing) > 0 {
		label := "本轮目标环境"
		if fromDefaultEnv {
			label = "本轮群默认环境"
		}
		extra := ""
		if len(ambiguousPrevEnvs) > 0 {
			extra += fmt.Sprintf(" 另：上一轮同时涉及 %s，指代「上个环境」存在歧义，请先向用户确认目标环境。", strings.Join(ambiguousPrevEnvs, "、"))
		}
		if len(generalNames) > 0 {
			extra += " 其他已挂载只读 MCP：" + strings.Join(generalNames, "、") + "。"
		}
		return fmt.Sprintf(
			"%s：%s（当前未配置该环境的只读 MCP 服务；如问题需要查该环境库或缓存，请明确告知缺口，不要私自改查历史群背景或其他环境）。%s",
			label,
			strings.Join(missing, "、"),
			extra,
		)
	}
	if len(ambiguousPrevEnvs) > 0 {
		extra := ""
		if len(generalNames) > 0 {
			extra = " 其他已挂载只读 MCP：" + strings.Join(generalNames, "、") + "。"
		}
		return fmt.Sprintf("上一轮同时涉及 %s，指代「上个环境」存在歧义，请先向用户确认目标环境后再查询。", strings.Join(ambiguousPrevEnvs, "、")) + extra
	}
	if defaultEnvUnset {
		extra := ""
		if len(generalNames) > 0 {
			extra = " 其他已挂载只读 MCP：" + strings.Join(generalNames, "、") + "。"
		}
		return "本轮请求切回默认环境，但当前群尚未设置默认测试环境（请明确告知缺口，可由管理员执行 /env <env> 设置或在提问中直接指定环境）。" + extra
	}
	if len(generalNames) > 0 {
		return fmt.Sprintf("本轮已挂载只读 MCP：%s（可直接按需调用）。", strings.Join(generalNames, "、"))
	}
	return ""
}
