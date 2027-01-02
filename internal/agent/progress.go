package agent

import (
	"encoding/json"
	"path"
	"regexp"
	"strings"
)

var (
	stageName   = regexp.MustCompile(`^[\pL\pN][\pL\pN._:-]{0,79}$`)
	larkCommand = regexp.MustCompile(`\blark-cli(?:\.(?:exe|cmd|ps1))?[\\'"\s,]+(docx?|docs|wiki|sheets?|base|bitable)\b`)
)

// FriendlyToolStage converts raw agent tool events into concise Chinese progress updates.
func FriendlyToolStage(toolName, input string) string {
	lower := strings.ToLower(strings.TrimSpace(toolName))
	switch {
	case strings.HasPrefix(lower, localServer+"_"):
		return friendlyMCPStage(localServer + "__" + strings.TrimPrefix(lower, localServer+"_"))
	case strings.HasPrefix(lower, "mcp__") || strings.Contains(lower, "toolbox") || strings.Contains(lower, "mcp") || strings.Contains(lower, "gitnexus"):
		if stage := friendlyMCPStage(lower); stage != "" {
			return stage
		}
		return "🔧 正在查询外部工具"
	case lower == "skill":
		var args struct{ Skill, ID, Name string }
		if json.Unmarshal([]byte(input), &args) == nil {
			for _, name := range []string{args.Skill, args.ID, args.Name} {
				if stageName.MatchString(name) {
					return "🧩 正在加载技能 " + name
				}
			}
		}
		return "🧩 正在加载排查技能"
	case lower == "execute":
		return "🔧 正在调用本机工具"
	case lower == "toolsearch":
		return "🔎 正在按需检索可用工具"
	case lower == "read" || lower == "view_file" || lower == "read_file":
		return readStage(input)
	case lower == "grep" || lower == "glob" || lower == "search" || lower == "grep_search" || lower == "file_search" || lower == "find_by_name":
		return "🔍 正在检索相关代码与配置"
	case lower == "websearch" || lower == "web_search" || lower == "webfetch":
		return "🌐 正在检索外部参考资料"
	case lower == "bash" || lower == "shell" || lower == "command_execution" || lower == "exec_command" || lower == "powershell" || lower == "pwsh":
		inLow := strings.ToLower(input)
		if match := larkCommand.FindStringSubmatch(inLow); match != nil {
			switch match[1] {
			case "base", "bitable", "sheet", "sheets":
				return "📊 正在核对飞书表格"
			default:
				return "📄 正在读取飞书文档"
			}
		}
		switch {
		case strings.Contains(inLow, "logs-query") || strings.Contains(inLow, "get_pod_ip") || strings.Contains(inLow, "query_logs") || strings.Contains(inLow, "tail_logs"):
			return "📋 正在查询服务日志"
		case strings.Contains(inLow, "disconf-query") || strings.Contains(inLow, "disconf_api"):
			return "⚙️ 正在查询 Disconf 配置"
		case strings.Contains(inLow, "sonar-query") || strings.Contains(inLow, "sonar"):
			return "🔎 正在查询 Sonar 代码扫描"
		case strings.Contains(inLow, "api-docs") || strings.Contains(inLow, "interface-doc"):
			return "📡 正在查询接口文档与覆盖率"
		case strings.Contains(inLow, "zentao-auto") || strings.Contains(inLow, "zentao"):
			return "📌 正在查询禅道任务与缺陷"
		case strings.Contains(inLow, "api-test"):
			return "🧪 正在执行接口测试排查"
		case strings.Contains(inLow, "sql-direct") || strings.Contains(inLow, "redis-direct"):
			return "🗄️ 正在直连查询测试环境数据"
		case strings.Contains(inLow, "rg ") || strings.Contains(inLow, "grep ") || strings.Contains(inLow, "select-string"):
			return "🔍 正在检索代码"
		case strings.Contains(inLow, "git "):
			return "🌿 正在检查 Git 提交与变更"
		case strings.Contains(inLow, "kubectl") || strings.Contains(inLow, "log") || strings.Contains(inLow, "curl"):
			return "📋 正在查询日志与接口信息"
		default:
			return "⚙️ 正在执行排查命令与技能"
		}
	case lower == "agent" || lower == "task" || lower == "subagent":
		return "🤖 正在并行执行子任务排查"
	case stageName.MatchString(toolName):
		return "🔧 正在使用 " + toolName
	case toolName != "":
		return "🔧 正在使用工具"
	default:
		return "⚙️ 正在排查中"
	}
}

func friendlyMCPStage(lower string) string {
	lark := strings.Contains(lower, "lark") || strings.Contains(lower, "feishu")
	switch {
	case lark && (strings.Contains(lower, "sheet") || strings.Contains(lower, "bitable") || strings.Contains(lower, "_base")):
		return "📊 正在核对飞书表格"
	case lark && (strings.Contains(lower, "doc") || strings.Contains(lower, "wiki")):
		return "📄 正在读取飞书文档"
	case strings.HasSuffix(lower, "__git_history"):
		return "🕘 正在核对提交记录"
	case strings.HasSuffix(lower, "__search_text"):
		return "🔍 正在检索代码与配置"
	case strings.HasSuffix(lower, "__list_files"):
		return "📁 正在查看项目目录"
	case strings.HasSuffix(lower, "__read_text"):
		return "📖 正在阅读代码与文档"
	case strings.HasSuffix(lower, "__read_image"):
		return "🖼️ 正在查看图片"
	case strings.Contains(lower, "__query_log"), strings.Contains(lower, "__query_service_log"):
		return "📋 正在查询服务日志"
	case strings.Contains(lower, "__query_") && strings.Contains(lower, "dock_read"):
		return "🧩 正在执行技能查询"
	}
	if strings.Contains(lower, "gitnexus") {
		return "🗺️ 正在检索 GitNexus 代码与业务图谱"
	}
	if _, suffix, ok := strings.Cut(lower, "toolbox-"); ok {
		tag, _, _ := strings.Cut(suffix, "__")
		if len(tag) > 32 || strings.Trim(tag, "abcdefghijklmnopqrstuvwxyz0123456789-_") != "" || tag == "" {
			return ""
		}
		envTag := strings.ToUpper(tag)
		if strings.Contains(lower, "redis") {
			return "🗄️ 正在查询 " + envTag + " Redis 缓存"
		}
		if strings.Contains(lower, "sql") || strings.Contains(lower, "table") || strings.Contains(lower, "query-plan") {
			return "🗄️ 正在查询 " + envTag + " 数据库"
		}
		return "🗄️ 正在查询 " + envTag + " 数据源"
	}
	return ""
}

// The input may contain a URL, a command or untrusted text. Only display
// a simple basename from a structured file argument.
func readStage(input string) string {
	const fallback = "📂 正在读取代码与文档"
	var args struct {
		FilePath string `json:"file_path"`
		Path     string
	}
	if json.Unmarshal([]byte(input), &args) != nil {
		return fallback
	}
	file := strings.ReplaceAll(override(args.FilePath, args.Path), `\`, "/")
	if strings.Contains(file, "://") || strings.ContainsAny(file, "?#") {
		return fallback
	}
	base := path.Base(file)
	if strings.EqualFold(base, "SKILL.md") {
		if name := path.Base(path.Dir(file)); stageName.MatchString(name) {
			return "🧩 正在加载技能 " + name
		}
	}
	if !stageName.MatchString(base) || strings.Contains(base, ":") {
		return fallback
	}
	return "📂 正在查看文件 " + base
}
