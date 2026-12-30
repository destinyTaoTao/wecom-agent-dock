package bot

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
)

const initExpressionHelp = "无法确定项目或选项。请用 /init orders@main, payments@dev env SIT3 role qa agent codex，或查看 /init template。"

var projectSeparator = regexp.MustCompile(`[,，、;；]`)

// Reuse one project-list grammar for both templates and short commands.
// Only the old template also treats "alias branch" as a single binding.
func (s *structuredInitSpec) addProjectList(list string, template bool) {
	for _, item := range projectSeparator.Split(list, -1) {
		alias, branch, at := strings.Cut(strings.TrimSpace(item), "@")
		alias, branch = strings.TrimSpace(alias), strings.TrimSpace(branch)
		if !at {
			words := strings.Fields(alias)
			if template && len(words) == 2 {
				alias, branch = words[0], words[1]
			} else if len(words) != 1 {
				s.invalid = initExpressionHelp
				return
			}
		}
		if alias == "" || at && branch == "" || strings.ContainsAny(alias, "\r\n`") {
			s.invalid = initExpressionHelp
			return
		}
		s.projects = append(s.projects, initProjectEntry{alias: alias, branch: branch})
	}
}

// Reject obvious syntax errors before any checkout starts. Git remains the
// authority on ref validity and existence when explicitly applying the plan.
func validInitBranch(branch string) bool {
	if branch == "" || strings.HasPrefix(branch, "-") || strings.HasSuffix(branch, ".") ||
		strings.ContainsAny(branch, "~^:?*[\\@`,，、;；") || strings.Contains(branch, "..") ||
		strings.IndexFunc(branch, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return false
	}
	for _, part := range strings.Split(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// An explicit list or @ binding can be applied directly. Natural language
// is only a proposal and never falls through to legacy environment notes.
func parseInitExpression(arg string) (*structuredInitSpec, bool) {
	first, rest := splitFirstToken(arg)
	second, tail := splitFirstToken(rest)
	if first == "" || second == "--" {
		return nil, false
	}
	if naturalBinding.MatchString(arg) || strings.Contains(arg, "的") && strings.Contains(arg, "分支") {
		return parseNaturalInit(arg), true
	}
	loc := initOption.FindStringIndex(arg)
	if !strings.ContainsAny(first+second, "@,，、;；") && (loc == nil || tail == "") {
		return nil, false
	}
	spec := &structuredInitSpec{}
	projects, options := arg, ""
	if loc != nil {
		projects, options = arg[:loc[0]], arg[loc[0]:]
	}
	spec.addProjectList(projects, false)
	fields := strings.Fields(options)
	for i := 0; i < len(fields); i += 2 {
		if i+1 >= len(fields) || !spec.setOption(strings.ToLower(fields[i]), fields[i+1]) {
			spec.invalid = initExpressionHelp
			break
		}
	}
	return spec, true
}

func (s *structuredInitSpec) setOption(key, value string) bool {
	var target *string
	switch key {
	case "env":
		target = &s.envRaw
	case "role":
		target = &s.roleRaw
	case "agent":
		target = &s.agentRaw
	default:
		return false
	}
	if *target != "" || len(strings.Fields(value)) != 1 || strings.ContainsAny(value, "`，、,;；") {
		return false
	}
	*target = value
	return true
}

var (
	initOption       = regexp.MustCompile(`(?i)\s+(env|role|agent)(\s|$)`)
	naturalBinding   = regexp.MustCompile(`^(?:请)?(?:帮我)?绑定(?:(?:项目|仓库)[：:\s]+)?[：:]?\s*`)
	naturalSeparator = regexp.MustCompile(`[,，;；\n]`)
	naturalOption    = regexp.MustCompile(`^(环境|视角|角色|引擎|使用|用)\s*[为是:：]?\s*(.+)$`)
	naturalBranches  = regexp.MustCompile(`^(.+?)\s*的\s*(.+?)\s*分支$`)
	branchSeparator  = regexp.MustCompile(`和|与|以及|、`)
)

func parseNaturalInit(arg string) *structuredInitSpec {
	spec := &structuredInitSpec{preview: true}
	text := naturalBinding.ReplaceAllString(strings.TrimSuffix(arg, "。"), "")
	for _, chunk := range naturalSeparator.Split(text, -1) {
		chunk = strings.TrimSpace(chunk)
		chunk = strings.TrimSpace(strings.TrimPrefix(chunk, "还有"))
		if m := naturalBranches.FindStringSubmatch(chunk); m != nil {
			alias := strings.TrimSpace(m[1])
			if alias == "" || strings.ContainsAny(alias, "@`、") {
				spec.invalid = initExpressionHelp
				return spec
			}
			for _, raw := range branchSeparator.Split(m[2], -1) {
				branch := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), "分支"))
				if !validInitBranch(branch) {
					spec.invalid = initExpressionHelp
					return spec
				}
				spec.projects = append(spec.projects, initProjectEntry{alias: alias, branch: branch})
			}
		} else if match := naturalOption.FindStringSubmatch(chunk); match != nil && !strings.Contains(chunk, "@") {
			key := canonicalInitFieldKey(match[1])
			if match[1] == "使用" || match[1] == "用" {
				key = "agent"
			}
			if !spec.setOption(key, match[2]) {
				spec.invalid = initExpressionHelp
				return spec
			}
		} else {
			spec.addProjectList(chunk, false)
		}
	}
	if len(spec.projects) == 0 {
		spec.invalid = initExpressionHelp
	}
	return spec
}

func (s *structuredInitSpec) formatPreview(role string, selection agent.Selection) string {
	var items []string
	for _, p := range s.projects {
		item := p.alias
		if p.branch != "" {
			item += "@" + p.branch
		}
		items = append(items, item)
	}
	var out strings.Builder
	out.WriteString("📋 初始化预览，未修改群配置，也未同步或核验分支。\n确认后将开启本群，替换原有项目、默认环境和背景。核对后复制以下整段发送：\n```\n/init\nprojects: ")
	out.WriteString(strings.Join(items, ", "))
	if s.envRaw != "" {
		fmt.Fprintf(&out, "\nenv: %s", s.envRaw)
	}
	if role != "" {
		fmt.Fprintf(&out, "\nrole: %s", role)
	}
	if s.agentRaw != "" {
		name := selection.Agent
		if name == "" {
			name = "default"
		}
		fmt.Fprintf(&out, "\nagent: %s", name)
	}
	out.WriteString("\n```")
	return out.String()
}
