package config

import (
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// TrustedQuery is an administrator-reviewed entry point into a local skill.
// The gateway never evaluates a shell command.
type TrustedQuery struct {
	MCPSource    string                `yaml:"mcp_source"`
	Skill        string                `yaml:"skill"`
	Script       string                `yaml:"script"`
	Description  string                `yaml:"description"`
	Args         []string              `yaml:"args"`
	CodeSHA256   string                `yaml:"code_sha256"`
	Params       map[string]QueryParam `yaml:"params"`
	AdminOnly    bool                  `yaml:"admin_only"`
	Journal      string                `yaml:"-"`
	ReportStatus bool                  `yaml:"report_status"`
	OutputJSON   bool                  `yaml:"output_json"`
}

var (
	queryName   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	queryScript = regexp.MustCompile(`^scripts/([A-Za-z0-9_-]+/)*[A-Za-z0-9_-]+\.py$`)
	queryField  = regexp.MustCompile(`^\{([a-z][a-z0-9_]{0,31})\}$`)
	queryValue  = regexp.MustCompile(`^[\p{L}0-9][\p{L}0-9_@.-]{0,127}$`)
)

func (q TrustedQuery) Fields() []string {
	var out []string
	for _, arg := range q.Args {
		for _, m := range packField.FindAllStringSubmatch(arg, -1) {
			if !slices.Contains(out, m[1]) {
				out = append(out, m[1])
			}
		}
	}
	return out
}

func (q TrustedQuery) OptionalFields() []string {
	var out []string
	for key, p := range q.Params {
		if p.Flag != "" {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

func (q TrustedQuery) Validate() error {
	if !ValidSkillPattern(q.Skill) || strings.Contains(q.Skill, "*") {
		return errors.New("config: trusted_queries requires an exact skill")
	}
	if q.MCPSource != "" {
		if !validMCPServerName(q.MCPSource) || strings.EqualFold(q.MCPSource, "dock_read") || q.Script != "" || len(q.Args) > 0 || len(q.Params) > 0 || q.OutputJSON || q.ReportStatus || q.Journal == "" {
			return errors.New("config: mcp_source requires a journal and cannot define an executable")
		}
		return q.validatePackAction()
	}
	if !(queryScript.MatchString(q.Script) || q.CodeSHA256 != "" && adapterScript.MatchString(q.Script)) || !filepath.IsLocal(filepath.FromSlash(q.Script)) {
		return errors.New("config: trusted_queries requires an exact skill and a relative scripts/*.py entry point")
	}
	if len(q.Args) > 32 || strings.TrimSpace(q.Description) == "" || len(q.Description) > 512 {
		return errors.New("config: missing trusted_queries description or too many arguments")
	}
	if q.CodeSHA256 != "" {
		return q.validatePackAction()
	}
	if len(q.Params) != 0 || q.OutputJSON || q.ReportStatus || q.Journal != "" {
		return errors.New("config: typed parameters and output_json require code_sha256")
	}
	for _, arg := range q.Args {
		if arg == "" || len(arg) > 256 || strings.ContainsAny(arg, "\r\n\x00") || (strings.ContainsAny(arg, "{}") && !queryField.MatchString(arg)) {
			return errors.New("config: trusted_queries placeholders must be whole arguments like {order_id}")
		}
	}
	return nil
}

func (q TrustedQuery) Arguments(values map[string]string) ([]string, error) {
	if q.MCPSource != "" {
		return nil, errors.New("MCP source is not a script")
	}
	if err := q.Validate(); err != nil {
		return nil, err
	}
	if q.CodeSHA256 != "" {
		return q.packArguments(values)
	}
	if len(q.Fields()) != len(values) {
		return nil, errors.New("unrecognized query fields")
	}
	argv := slices.Clone(q.Args)
	for i, arg := range argv {
		m := queryField.FindStringSubmatch(arg)
		if m == nil {
			continue
		}
		value := values[m[1]]
		if !queryValue.MatchString(value) || strings.Contains(value, "..") {
			return nil, errors.New("query fields must be simple identifiers")
		}
		argv[i] = value
	}
	return argv, nil
}

func (c *Config) validateTrustedQueries() error {
	switch c.TrustedLarkDocsAs {
	case "", "user", "bot":
	default:
		return errors.New("config: trusted_lark_docs_as must be empty, user or bot")
	}
	switch c.TrustedLarkTables {
	case "":
	case "links", "embedded":
		if c.TrustedLarkDocsAs == "" || c.TrustedLarkTables == "embedded" && c.TrustedLarkDocsAs != "bot" {
			return errors.New("config: trusted_lark_tables requires trusted_lark_docs_as, embedded requires bot identity")
		}
	default:
		return errors.New("config: trusted_lark_tables must be empty, links or embedded")
	}
	sources := map[string]bool{}
	for name, q := range c.TrustedQueries {
		if q.MCPSource != "" {
			if sources[q.MCPSource] {
				return errors.New("config: duplicate journal mcp_source")
			}
			sources[q.MCPSource] = true
		}
		if !queryName.MatchString(name) || UnsafeMCPTool("query_"+name) || strings.HasSuffix(name, "execute_sql") || strings.HasSuffix(name, "get_query_plan") {
			return errors.New("config: invalid trusted_queries name")
		}
		if err := q.Validate(); err != nil {
			return err
		}
		if err := c.validateSources(q); err != nil {
			return err
		}
		if SkillExcluded(q.Skill, c.TrustedSkillExcludePrefixes) || MatchSkillPattern(q.Skill, c.PrivilegedSkills) {
			return errors.New("config: trusted_queries cannot expose excluded or privileged skills")
		}
	}
	return nil
}
