package config

import (
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// TrustedQuery is an administrator-reviewed entry point into a local skill.
// Each substitution occupies exactly one argument. There is no shell template.
type TrustedQuery struct {
	Skill       string   `yaml:"skill"`
	Script      string   `yaml:"script"`
	Description string   `yaml:"description"`
	Args        []string `yaml:"args"`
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
		if m := queryField.FindStringSubmatch(arg); len(m) == 2 && !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

func (q TrustedQuery) Validate() error {
	if !ValidSkillPattern(q.Skill) || strings.Contains(q.Skill, "*") || !queryScript.MatchString(q.Script) || !filepath.IsLocal(filepath.FromSlash(q.Script)) {
		return errors.New("config: trusted_queries requires an exact skill and a relative scripts/*.py entry point")
	}
	if len(q.Args) > 32 || strings.TrimSpace(q.Description) == "" || len(q.Description) > 512 {
		return errors.New("config: missing trusted_queries description or too many arguments")
	}
	for _, arg := range q.Args {
		if arg == "" || len(arg) > 256 || strings.ContainsAny(arg, "\r\n\x00") || (strings.ContainsAny(arg, "{}") && !queryField.MatchString(arg)) {
			return errors.New("config: trusted_queries placeholders must be whole arguments like {order_id}")
		}
	}
	return nil
}

func (q TrustedQuery) Arguments(values map[string]string) ([]string, error) {
	if err := q.Validate(); err != nil {
		return nil, err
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
	for name, q := range c.TrustedQueries {
		if !queryName.MatchString(name) || strings.HasSuffix(name, "execute_sql") || strings.HasSuffix(name, "get_query_plan") {
			return errors.New("config: invalid trusted_queries name")
		}
		if err := q.Validate(); err != nil {
			return err
		}
		if SkillExcluded(q.Skill, c.TrustedSkillExcludePrefixes) || MatchSkillPattern(q.Skill, c.PrivilegedSkills) {
			return errors.New("config: trusted_queries cannot expose excluded or privileged skills")
		}
	}
	return nil
}
