package main

import (
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

// This command is offline. In particular it does not require bot credentials,
// a writable database, or permission to start a skill to discover CLI flags.
func cmdSkills(args []string, w io.Writer) int {
	flags := flag.NewFlagSet("skills", flag.ContinueOnError)
	flags.SetOutput(w)
	path := flags.String("config", "", "configuration file (optional with -inspect or -pack)")
	inspect := flags.String("inspect", "", "show the installed skill code digest")
	pack := flags.String("pack", "", "preview a local skill pack without editing configuration")
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return 2
	}
	cfg := config.DefaultConfig()
	if *path == "" && *inspect == "" && *pack == "" {
		*path = defaultConfigPath()
	}
	if *path != "" {
		loaded, err := config.LoadPolicy(*path)
		if err != nil {
			fmt.Fprintln(w, "配置读取失败", err)
			return 1
		}
		cfg = loaded
	} else {
		cfg.GroupMode = "trusted"
	}
	if *inspect != "" {
		hash, err := agent.InspectSkillCode(cfg, *inspect)
		if err != nil {
			fmt.Fprintln(w, "找不到可审核的技能代码，请核对安装目录、技能名、权限、链接和文件大小。")
			return 1
		}
		fmt.Fprintln(w, "code_sha256:", hash)
		if *pack == "" {
			return 0
		}
	}
	if *pack != "" {
		if err := cfg.ImportSkillPack(*pack); err != nil {
			fmt.Fprintln(w, "技能包检查失败", err)
			return 1
		}
	}
	fmt.Fprintf(w, "离线检查  group_mode=%s  查询=%d  MCP=%d  飞书文档=%t  表格=%q\n", cfg.GroupMode, len(cfg.TrustedQueries), len(cfg.ReadOnlyMCP), cfg.TrustedLarkDocsAs != "", cfg.TrustedLarkTables)
	issues := 0
	for _, name := range slices.Sorted(maps.Keys(cfg.ReadOnlyMCP)) {
		server := cfg.ReadOnlyMCP[name]
		if err := server.Validate(name); err != nil {
			issues++
			fmt.Fprintln(w, "[!] MCP", err)
			continue
		}
		fmt.Fprintf(w, "[ok] MCP %s  %d 个工具\n", name, len(server.Tools))
	}
	bySkill := map[string][]string{}
	for name, q := range cfg.TrustedQueries {
		if q.AdminOnly {
			name += "(管理员)"
		}
		bySkill[q.Skill] = append(bySkill[q.Skill], name)
	}
	for _, name := range slices.Sorted(maps.Keys(bySkill)) {
		slices.Sort(bySkill[name])
		fmt.Fprintf(w, "  %s  %s\n", name, strings.Join(bySkill[name], "、"))
	}
	warnings := agent.QueryWarnings
	if *path == "" {
		fmt.Fprintln(w, "未传入主配置，按 trusted 预检，跳过本机权限和 MCP 环境匹配。")
		warnings = agent.PreviewQueryWarnings
	}
	for _, warn := range warnings(cfg) {
		issues++
		fmt.Fprintln(w, "[!]", warn)
	}
	fmt.Fprintln(w, "未启动 Agent、执行脚本或访问业务服务。登录状态、数据权限与实际返回需另行验证。")
	if issues > 0 {
		return 1
	}
	return 0
}
