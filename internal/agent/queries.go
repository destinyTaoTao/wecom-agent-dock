package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/subprocess"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func (r TurnRequest) addTrustedQueries(tools localTools, source string, active *turnResources) {
	if !r.trustedOperator() || len(r.TrustedQueries) == 0 && r.TrustedLarkDocsAs == "" {
		return
	}
	user, err := os.UserHomeDir()
	if err != nil {
		return
	}
	all, entries := scanLiveSkillsCached(user, source)
	visible := r.skillPolicy().visibleSkills(all, entries)
	drop := r.droppedEnvVars()
	id := sha256.Sum256([]byte(r.SessionKey))
	if dir := visible["lark-doc"]; dir != "" && r.TrustedLarkDocsAs != "" {
		identity := r.TrustedLarkDocsAs
		docTool := larkDocTool()
		docTool.run = func(ctx context.Context, values map[string]string) (string, error) {
			turn := active.active.Load()
			args, err := active.docArgs(identity, values)
			if err != nil {
				return "", err
			}
			text, err := runLookup(ctx, id, "fetch_lark_doc", "lark-cli", dir, args, drop)
			if turn != active.active.Load() {
				return "", fs.ErrPermission
			}
			return text, err
		}
		tools["fetch_lark_doc"] = docTool
	}
	producers := map[string]bool{}
	for _, query := range r.TrustedQueries {
		for _, p := range query.Params {
			if name, _, ok := strings.Cut(p.FromResult, "."); ok {
				producers[name] = true
			}
		}
	}
	scopes := queryScopes(r.ReadOnlyMCP)
	for name, q := range r.TrustedQueries {
		dir := visible[q.Skill]
		if dir == "" || q.Validate() != nil || q.AdminOnly && !r.PromptInput.IsAdmin {
			continue
		}
		params, ok := queryParams(q, scopes)
		if !ok {
			continue
		}
		tool := "query_" + name
		tools[tool] = localTool{
			description: "Read-only entry for " + q.Skill + " (" + q.Script + "). " + q.Description,
			required:    q.Fields(), optional: q.OptionalFields(), params: params,
			run: func(ctx context.Context, values map[string]string) (string, error) {
				turn := active.active.Load()
				if !turn.allowsQuery(q, values) {
					return "", fs.ErrPermission
				}
				if err := turn.receipts.require(r.TrustedQueries, q, values); err != nil {
					return "", err
				}
				var record func(string)
				if producers[name] {
					record = turn.receipts.begin(receiptKey(name, q, values))
				}
				text, err := runSkillQuery(ctx, id, tool, dir, q, values, drop)
				if turn != active.active.Load() {
					return "", fs.ErrPermission
				}
				if err == nil && record != nil {
					record(text)
				}
				return text, err
			},
		}
	}
}

func skillCommand(dir string, q config.TrustedQuery, values map[string]string) (string, []string, error) {
	tail, err := q.Arguments(values)
	if err != nil {
		return "", nil, fs.ErrInvalid
	}
	real, err := skillEntry(dir, q)
	if err != nil {
		return "", nil, err
	}
	return queryPython(), append([]string{"-B", "-X", "utf8", real}, tail...), nil
}

// Limit retained output even if a local CLI ignores its own page size.
type lookupOutput struct {
	buf  bytes.Buffer
	over bool
}

func (w *lookupOutput) Write(p []byte) (int, error) {
	const limit = 1 << 20
	n := len(p)
	if n > limit-w.buf.Len() {
		p = p[:limit-w.buf.Len()]
		w.over = true
	}
	_, _ = w.buf.Write(p)
	return n, nil
}

// This runs only locally reviewed code. Never interpret a shell string or
// let a caller specify a binary, script path, flags or working directory.
func runLookup(ctx context.Context, id [32]byte, tool, binary, dir string, args, drop []string) (text string, err error) {
	defer auditLookup(id, tool, &err)()
	return runBoundedLookup(ctx, binary, dir, args, drop, nil)
}

func auditLookup(id [32]byte, tool string, err *error) func() {
	start := time.Now()
	return func() {
		slog.Info("read-only skill query", "session", fmt.Sprintf("%x", id[:8]), "tool", tool, "ok", *err == nil, "duration_ms", time.Since(start).Milliseconds())
	}
}

func runBoundedLookup(ctx context.Context, binary, dir string, args, drop []string, env map[string]string) (string, error) {
	return lookupProcess(ctx, binary, dir, args, drop, env, "", false)
}

func lookupProcess(ctx context.Context, binary, dir string, args, drop []string, env map[string]string, output string, reportStatus bool) (string, error) {
	exe, prefix, err := ResolveCommand(binary)
	if err != nil || runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(exe), ".exe") {
		return "", errQueryUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cmd := exec.Command(exe, append(prefix, args...)...)
	cmd.Dir = dir
	cmd.Env = processEnv(true, drop, env)
	cmd.WaitDelay = 2 * time.Second
	var out lookupOutput
	cmd.Stdout = &out
	err = subprocess.Run(ctx, cmd)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		if reportStatus && !out.over {
			return "", incompleteQueryStatus(out.buf.Bytes())
		}
		return "", errQueryUnavailable
	}
	if out.over {
		return "", errQueryTooLarge
	}
	raw := out.buf.Bytes()
	if output != "" {
		raw, err = readEvidence(output)
		if err != nil {
			return "", err
		}
	}
	if !utf8.Valid(raw) || len(bytes.TrimSpace(raw)) == 0 {
		return "", errQueryUnavailable
	}
	text := wecom.RedactSecrets(string(raw))
	if len(text) > maxListingBytes {
		text = clipLine([]byte(text), maxListingBytes) + "\n[结果不完整，请缩小范围或指定关键词]"
	}
	return text, nil
}

func queryPython() string {
	if runtime.GOOS == "windows" {
		return "python"
	}
	return "python3"
}

// QueryWarnings checks optional local prerequisites without running a script,
// initiating a login or sending requests to a business service.
func QueryWarnings(cfg *config.Config) []string { return queryWarnings(cfg, true) }

// PreviewQueryWarnings does not assume an MCP configuration is present.
func PreviewQueryWarnings(cfg *config.Config) []string { return queryWarnings(cfg, false) }

func queryWarnings(cfg *config.Config, checkScopes bool) []string {
	if len(cfg.TrustedQueries) == 0 && cfg.TrustedLarkDocsAs == "" {
		return nil
	}
	if !cfg.IsTrustedGroupMode() {
		return []string{"group_mode 未启用 trusted，原生技能查询入口不会开放。"}
	}
	user, err := os.UserHomeDir()
	if err != nil {
		return []string{"无法定位本机技能目录。"}
	}
	all, entries := scanLiveSkillsCached(user, cfg.Agents.Codex.CodexHome)
	var grants []string
	for _, q := range cfg.TrustedQueries {
		grants = append(grants, q.Skill)
	}
	grants = append(grants, "lark-doc")
	visible := scopedSkillPolicy(cfg, grants).visibleSkills(all, entries)
	var warns []string
	check := func(name string) {
		path, _, e := ResolveCommand(name)
		if e != nil || runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(path), ".exe") {
			warns = append(warns, "找不到可直接执行的 "+name+"。")
		}
	}
	if cfg.TrustedLarkDocsAs != "" {
		check("lark-cli")
		if visible["lark-doc"] == "" {
			warns = append(warns, "lark-doc 未安装或已被策略排除，飞书文档读取不可用。")
		}
	}
	if len(cfg.TrustedQueries) > 0 {
		check(queryPython())
	}
	hashes := map[string]string{}
	scopes := queryScopes(cfg.ReadOnlyMCP)
	for name, q := range cfg.TrustedQueries {
		dir := visible[q.Skill]
		if dir == "" || q.Validate() != nil {
			warns = append(warns, "查询 "+name+" 的技能不可用，请核对授权。")
			continue
		}
		if _, err := skillEntry(dir, q); err != nil {
			warns = append(warns, "查询 "+name+" 的脚本不可用，请核对路径。")
			continue
		}
		if q.CodeSHA256 != "" {
			if _, ok := hashes[dir]; !ok {
				hashes[dir], _ = skillCodeHash(dir)
			}
			if hashes[dir] != q.CodeSHA256 {
				warns = append(warns, "技能 "+q.Skill+" 的代码版本未通过校验，请复核后更新技能包。")
			}
		}
		if _, ok := queryParams(q, scopes); checkScopes && !ok {
			warns = append(warns, "查询 "+name+" 没有匹配的 MCP 环境，请核对 scopes 的首项。")
		}
	}
	slices.Sort(warns)
	return slices.Compact(warns)
}
