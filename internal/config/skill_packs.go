package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// A pack is a local policy file selected by the administrator. SKILL.md,
// manifests shipped by third parties, and CLI help never grant permissions.
type skillPack struct {
	Version int `yaml:"version"`
	Skills  map[string]struct {
		CodeSHA256 string                  `yaml:"code_sha256"`
		Journal    string                  `yaml:"journal"`
		Actions    map[string]TrustedQuery `yaml:"actions"`
	} `yaml:"skills"`
}

func (c *Config) loadSkillPacks(base string) error {
	if len(c.TrustedSkillPacks) > 16 {
		return errors.New("config: too many trusted_skill_packs")
	}
	for i, file := range c.TrustedSkillPacks {
		path := ExpandHome(file)
		if !filepath.IsAbs(path) {
			if !filepath.IsLocal(path) {
				return fmt.Errorf("config: trusted_skill_packs[%d] requires a local path", i)
			}
			path = filepath.Join(base, path)
		}
		if err := c.ImportSkillPack(path); err != nil {
			return fmt.Errorf("config: trusted_skill_packs[%d]: %w", i, err)
		}
	}
	return c.validateTrustedQueries()
}

func (c *Config) ImportSkillPack(path string) error {
	const limit = 1 << 20
	if strings.HasPrefix(filepath.ToSlash(path), "//") {
		return errors.New("a local skill pack is required")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return errors.New("unavailable skill pack, expected a local regular YAML file up to 1 MiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return errors.New("cannot open skill pack")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return errors.New("cannot read skill pack")
	}
	var pack skillPack
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if dec.Decode(&pack) != nil || dec.Decode(&yaml.Node{}) != io.EOF || pack.Version != 1 || len(pack.Skills) == 0 {
		return errors.New("invalid skill pack, expected one version 1 YAML document with skills")
	}
	merged := make(map[string]TrustedQuery, len(c.TrustedQueries))
	for name, q := range c.TrustedQueries {
		merged[name] = q
	}
	for skill, def := range pack.Skills {
		if !codeHash.MatchString(def.CodeSHA256) || len(def.Actions) == 0 {
			return errors.New("each skill needs code_sha256 and at least one action")
		}
		for name, q := range def.Actions {
			if _, found := merged[name]; found || q.Skill != "" || q.CodeSHA256 != "" || len(merged) >= 128 {
				return errors.New("duplicate action, redundant skill/code_sha256 or more than 128 actions")
			}
			q.Skill, q.CodeSHA256, q.Journal = skill, def.CodeSHA256, def.Journal
			merged[name] = q
		}
	}
	next := *c
	next.TrustedQueries = merged
	if err := next.validateTrustedQueries(); err != nil {
		return err
	}
	c.TrustedQueries = merged
	return nil
}

// Flag is only for optional named arguments. Required values replace an
// explicit placeholder. No parameter can supply an option or an executable.
type QueryParam struct {
	Type       string            `yaml:"type"`
	Values     []string          `yaml:"values"`
	IDs        map[string]string `yaml:"ids"`
	Flag       string            `yaml:"flag"`
	FromResult string            `yaml:"from_result"`
	Where      map[string]string `yaml:"where"`
}

var (
	codeHash      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	adapterScript = regexp.MustCompile(`^adapters/[A-Za-z0-9_-]+/scripts/([A-Za-z0-9_-]+/)*[A-Za-z0-9_-]+\.py$`)
	journalPath   = regexp.MustCompile(`^(state|references)/([A-Za-z0-9_-]+/)*[A-Za-z0-9_-]+\.md$`)
	packField     = regexp.MustCompile(`\{([a-z][a-z0-9_]{0,31})(\.id)?\}`)
	environmentID = regexp.MustCompile(`^[0-9]{1,16}$`)
	packFlag      = regexp.MustCompile(`^--?[A-Za-z][A-Za-z0-9-]{0,40}$`)
	packName      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,126}$`)
	traceID       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:^-]{0,159}$`)
	millis        = regexp.MustCompile(`^[1-9][0-9]{12,13}$`)
	errParam      = errors.New("invalid skill pack parameter")
)

func (p QueryParam) accepts(v string) bool {
	if strings.Contains(v, "..") || len(p.Values) > 0 && !slices.Contains(p.Values, v) {
		return false
	}
	switch p.Type {
	case "", "id", "environment":
		return queryValue.MatchString(v)
	case "name":
		return packName.MatchString(v)
	case "trace":
		return traceID.MatchString(v)
	case "private_ip":
		ip, e := netip.ParseAddr(v)
		return e == nil && ip.Is4() && ip.IsPrivate()
	case "milliseconds":
		return millis.MatchString(v)
	case "datetime":
		t, e := time.Parse(time.DateTime, v)
		return e == nil && t.Format(time.DateTime) == v
	}
	return false
}

func (q TrustedQuery) validatePackAction() error {
	if q.Journal != "" && (!journalPath.MatchString(q.Journal) || !filepath.IsLocal(filepath.FromSlash(q.Journal)) || len(q.Journal) > 128) {
		return errors.New("journal requires a fixed relative Markdown path under state/ or references/")
	}
	if !codeHash.MatchString(q.CodeSHA256) || len(q.Params) > 24 {
		return errors.New("invalid code_sha256 or too many parameters")
	}
	required := q.Fields()
	used := map[string]bool{}
	for _, arg := range q.Args {
		// An argument with embedded values (such as a fixed logs subcommand)
		// accepts only alphanumeric names with hyphens or underscores.
		// Backend environment IDs must occupy one complete argument.
		if arg == "" || len(arg) > 256 || strings.ContainsAny(arg, "\x00\r\n") || strings.ContainsAny(packField.ReplaceAllString(arg, ""), "{}") {
			return errParam
		}
		if !queryField.MatchString(arg) {
			for _, m := range packField.FindAllStringSubmatch(arg, -1) {
				p := q.Params[m[1]]
				if m[2] == ".id" {
					if arg != m[0] || p.Type != "environment" || len(p.IDs) == 0 {
						return errParam
					}
				} else if p.Type != "name" {
					return errParam
				}
			}
		}
		if q.OutputJSON && (arg == "--out" || strings.HasPrefix(arg, "--out=")) {
			return errParam
		}
		used[arg] = true
	}
	for k, p := range q.Params {
		if !queryName.MatchString(k) || !slices.Contains([]string{"", "id", "environment", "name", "trace", "milliseconds", "datetime", "private_ip"}, p.Type) || len(p.Values) > 100 {
			return errParam
		}
		if p.FromResult != "" {
			source, field, ok := strings.Cut(p.FromResult, ".")
			if !ok || !queryName.MatchString(source) || !queryName.MatchString(field) || p.Flag != "" || len(p.Where) > 8 {
				return errParam
			}
			for field, want := range p.Where {
				if !queryName.MatchString(field) || !queryValue.MatchString(want) {
					return errParam
				}
			}
		} else if p.Type == "private_ip" || len(p.Where) > 0 {
			return errors.New("private_ip and where require a verified from_result field")
		}
		if p.Type == "environment" && (len(p.Values) == 0 || p.Flag != "") {
			return errors.New("environment requires explicit values and a required argument")
		}
		if p.IDs != nil {
			// A backend ID is derived locally, never accepted as a second,
			// independently selectable environment from the model.
			if p.Type != "environment" || !used["{"+k+".id}"] || len(p.IDs) != len(p.Values) {
				return errParam
			}
			for _, site := range p.Values {
				if !environmentID.MatchString(p.IDs[site]) {
					return errParam
				}
			}
		}
		if p.Flag != "" {
			if !packFlag.MatchString(p.Flag) || p.Flag == "--out" || used[p.Flag] || slices.Contains(required, k) {
				return errParam
			}
			used[p.Flag] = true
		} else if !slices.Contains(required, k) {
			return errParam
		}
		for _, v := range p.Values {
			if !p.accepts(v) {
				return errParam
			}
		}
	}
	return nil
}

func (q TrustedQuery) packArguments(values map[string]string) ([]string, error) {
	required := q.Fields()
	for k, v := range values {
		p := q.Params[k]
		if (p.Flag == "" && !slices.Contains(required, k)) || !p.accepts(v) {
			return nil, errParam
		}
	}
	for _, k := range required {
		if values[k] == "" {
			return nil, errParam
		}
	}
	args := slices.Clone(q.Args)
	for i, arg := range args {
		args[i] = packField.ReplaceAllStringFunc(arg, func(m string) string {
			key, byID := strings.CutSuffix(m[1:len(m)-1], ".id")
			if byID {
				return q.Params[key].IDs[values[key]]
			}
			return values[key]
		})
	}
	for _, key := range q.OptionalFields() {
		if v, ok := values[key]; ok {
			args = append(args, q.Params[key].Flag, v)
		}
	}
	return args, nil
}

// Match all of the producer's required parameters. A result cannot be moved
// between skills, versions, users, or environments. Keep the lookup one hop.
func (c *Config) validateSources(q TrustedQuery) error {
	required := q.Fields()
	for _, p := range q.Params {
		if p.FromResult == "" {
			continue
		}
		name, _, _ := strings.Cut(p.FromResult, ".")
		src, ok := c.TrustedQueries[name]
		if !ok || src.Skill != q.Skill || src.CodeSHA256 != q.CodeSHA256 || src.AdminOnly && !q.AdminOnly || len(src.OptionalFields()) != 0 || len(src.Fields()) == 0 {
			return errors.New("from_result requires a matching lookup in the same pinned skill")
		}
		for _, field := range src.Fields() {
			if !slices.Contains(required, field) || src.Params[field].FromResult != "" || q.Params[field].FromResult != "" {
				return errors.New("from_result requires all original input fields without chaining")
			}
		}
	}
	return nil
}
