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
	env := flags.String("env", "", "preview trusted group member skill tools for one configured environment")
	var packs []string
	flags.Func("pack", "preview one local YAML pack, repeat in dependency order", func(v string) error {
		if strings.TrimSpace(v) == "" || len(packs) >= 16 {
			return fmt.Errorf("expected 1 to 16 local skill packs")
		}
		packs = append(packs, v)
		return nil
	})
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return 2
	}
	cfg := config.DefaultConfig()
	if *path == "" && (*env != "" || *inspect == "" && len(packs) == 0) {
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
	if mode := cfg.NativeGroupMode(); mode != "" {
		fmt.Fprintln(w, mode.Notice())
		fmt.Fprintln(w, "本机 CLI 在每轮启动时发现技能和 MCP，无需登记脚本、维护技能包或配置网关的 MCP 列表。")
		fmt.Fprintln(w, "本次仅检查群模式，未启动 CLI 或连接服务。具体工具取决于运行账号、工作目录及 CLI 的授权。")
		if *env != "" {
			fmt.Fprintln(w, "群环境只作为对话背景，不筛选 CLI 工具。")
		}
		if len(packs) > 0 || *inspect != "" {
			fmt.Fprintln(w, "-pack 和 -inspect 用于受控技能。要单独检查技能包，请去掉 -config 和 -env。")
			return 2
		}
		if len(cfg.ReadOnlyMCP) > 0 {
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
			if issues > 0 {
				return 1
			}
		}
		return 0
	}
	if *inspect != "" {
		hash, err := agent.InspectSkillCode(cfg, *inspect)
		if err != nil {
			fmt.Fprintln(w, "找不到可审核的技能代码，请核对安装目录、技能名、权限、链接和文件大小。")
			return 1
		}
		fmt.Fprintln(w, "code_sha256:", hash)
		if len(packs) == 0 && *env == "" {
			return 0
		}
	}
	for i, pack := range packs {
		if err := cfg.ImportSkillPack(pack); err != nil {
			fmt.Fprintf(w, "第 %d 个技能包检查失败，%v\n", i+1, err)
			return 1
		}
	}
	sources := 0
	for _, q := range cfg.TrustedQueries {
		if q.MCPSource != "" {
			sources++
		}
	}
	fmt.Fprintf(w, "离线检查  group_mode=%s  脚本查询=%d  MCP 笔记来源=%d  MCP=%d  飞书文档=%t  表格=%q\n", cfg.GroupMode, len(cfg.TrustedQueries)-sources, sources, len(cfg.ReadOnlyMCP), cfg.TrustedLarkDocsAs != "", cfg.TrustedLarkTables)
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
		if q.MCPSource != "" {
			name = "笔记(" + q.MCPSource + ")"
		}
		if q.AdminOnly {
			name += "(管理员)"
		}
		bySkill[q.Skill] = append(bySkill[q.Skill], name)
	}
	for _, name := range slices.Sorted(maps.Keys(bySkill)) {
		slices.Sort(bySkill[name])
		fmt.Fprintf(w, "  %s  %s\n", name, strings.Join(bySkill[name], "、"))
	}
	if *env != "" {
		tools, err := agent.PreviewMemberTools(cfg, *env)
		if err != nil {
			issues++
			fmt.Fprintln(w, "[!] 无法预览", err)
		} else {
			fmt.Fprintf(w, "普通群员的技能工具（不含临时授权，%d 个）  %s\n", len(tools), strings.Join(tools, "、"))
		}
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
