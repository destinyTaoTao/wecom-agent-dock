package agent

import (
	"io/fs"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

var (
	// Parse a whole URL, including any unsupported suffix. A regex matching
	// only the doc ID would silently convert invalid selections to full reads.
	larkLink  = regexp.MustCompile("(?i)https?://[^\\s<>\"'\x60\\[\\]（）()，。！？、；]+")
	docPath   = regexp.MustCompile(`^/(docx|wiki)/[a-zA-Z0-9_-]{6,96}$`)
	docAnchor = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)
)

func parseLarkURL(raw string) (*url.URL, url.Values) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Scheme != "https" || u.User != nil || u.Host == "" || u.Host != u.Hostname() || u.RawPath != "" || u.RawFragment != "" || strings.Contains(raw, "#") && u.Fragment == "" {
		return nil, nil
	}
	host := strings.ToLower(u.Hostname())
	if !strings.HasSuffix(host, ".feishu.cn") && !strings.HasSuffix(host, ".larksuite.com") {
		return nil, nil
	}
	if strings.HasPrefix(host, ".") || strings.Contains(host, "..") || strings.Trim(host, "abcdefghijklmnopqrstuvwxyz0123456789.-") != "" {
		return nil, nil
	}
	if u.Fragment != "" && (!docAnchor.MatchString(u.Fragment) || u.Fragment == "share-") {
		return nil, nil
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, nil
	}
	for key, v := range query {
		if len(v) != 1 || v[0] == "" {
			return nil, nil
		}
		switch key {
		case "from", "from_source", "isappinstalled", "open_in_browser", "utm_source", "utm_medium", "utm_campaign":
			if !docAnchor.MatchString(v[0]) {
				return nil, nil
			}
			query.Del(key)
		}
	}
	u.Host = host
	u.RawQuery = ""
	u.ForceQuery = false
	return u, query
}

func canonicalDoc(raw string) string {
	u, params := parseLarkURL(raw)
	if u == nil || !docPath.MatchString(u.Path) || len(params) > 0 {
		return ""
	}
	return u.String()
}

// CanonicalLarkLink uses the same link grammar as the read-only tools. It
// never turns a selected section or range into a broader link.
func CanonicalLarkLink(raw string) string {
	if doc := canonicalDoc(raw); doc != "" {
		return doc
	}
	if table, _, ok := parseTableURL(raw); ok {
		return table
	}
	return ""
}

// LarkLinks returns only references that can identify an actual tool target.
func LarkLinks(text string) []string {
	var links []string
	// This checks a bounded draft before its fields are rearranged for
	// storage. Scan all links here, regardless of the per-turn tool limit.
	for _, raw := range larkLink.FindAllString(text, -1) {
		if key := CanonicalLarkLink(strings.TrimRight(raw, ".,!")); key != "" {
			links = append(links, key)
		}
	}
	return links
}

func turnLinks(in PromptInput, visit func(string)) {
	for _, text := range []string{in.Question, in.QuoteText, in.ContextMD, in.FAQMD} {
		for _, raw := range larkLink.FindAllString(text, 100) {
			visit(strings.TrimRight(raw, ".,!"))
		}
	}
}

func turnDocuments(in PromptInput) map[string]bool {
	seen := map[string]bool{}
	turnLinks(in, func(raw string) {
		if doc := canonicalDoc(raw); doc != "" {
			seen[doc] = true
		}
	})
	return seen
}

var docScopes = []string{"full", "outline", "keyword", "section", "range"}

func larkDocTool() localTool {
	return localTool{
		description: "Read an explicit Feishu/Lark docx or wiki HTTPS link from this request, quote or group notes. Keep the link anchor and omit all other fields for selections. For long documents start with scope=outline or keyword, then section using a heading start_block_id, or range with start_block_id and end_block_id (-1 means through end). Explicit scopes return XML with block IDs. Use full only if needed.",
		required:    []string{"doc"}, optional: []string{"keyword", "scope", "start_block_id", "end_block_id", "context_before", "context_after", "max_depth"},
		params: map[string]config.QueryParam{"scope": {Values: docScopes}},
	}
}
func (a *turnResources) docArgs(identity string, v map[string]string) ([]string, error) {
	active := a.active.Load()
	doc := canonicalDoc(v["doc"])
	if (identity != "user" && identity != "bot") || doc == "" || active == nil || !active.docs[doc] {
		return nil, fs.ErrPermission
	}
	scope, keyword := v["scope"], strings.TrimSpace(v["keyword"])
	start, end := v["start_block_id"], v["end_block_id"]
	depth, before, after := v["max_depth"], v["context_before"], v["context_after"]
	args := []string{"docs", "+fetch", "--as", identity, "--doc", doc}
	if v["scope"] != "" {
		args = append(args, "--doc-format", "xml", "--detail", "with-ids")
	} else {
		args = append(args, "--doc-format", "markdown")
	}
	args = append(args, "--format", "json")
	if base, anchor, ok := strings.Cut(doc, "#"); ok {
		if len(v) != 1 {
			return nil, fs.ErrInvalid
		}
		if strings.HasPrefix(anchor, "share-") {
			return args, nil
		}
		// The CLI treats a plain block fragment as a full-document URL.
		args[5] = base
		return append(args, "--scope", "range", "--start-block-id", anchor, "--end-block-id", anchor), nil
	}
	if scope == "" && keyword != "" {
		scope = "keyword"
	}
	if (keyword != "") != (scope == "keyword") || strings.HasPrefix(keyword, "-") || strings.ContainsAny(keyword, "\x00\r\n") || len(keyword) > 180 {
		return nil, fs.ErrInvalid
	}
	if scope != "range" && end != "" || scope != "section" && scope != "range" && start != "" {
		return nil, fs.ErrInvalid
	}
	if (before != "" || after != "") && scope != "section" && scope != "range" && scope != "keyword" {
		return nil, fs.ErrInvalid
	}
	switch scope {
	case "", "full":
		if depth != "" || v["keyword"] != "" {
			return nil, fs.ErrInvalid
		}
	case "outline":
		if depth == "" {
			depth = "3"
		}
		args = append(args, "--scope", "outline")
	case "keyword":
		args = append(args, "--scope", "keyword", "--keyword", keyword)
	case "section", "range":
		if !docAnchor.MatchString(start) {
			return nil, fs.ErrInvalid
		}
		args = append(args, "--scope", scope, "--start-block-id", start)
		if scope == "range" {
			if !docAnchor.MatchString(end) && end != "-1" {
				return nil, fs.ErrInvalid
			}
			args = append(args, "--end-block-id", end)
		}
	default:
		return nil, fs.ErrInvalid
	}
	for _, opt := range []struct {
		flag, value string
		min, max    int
	}{
		{"--max-depth", depth, 1, 6}, {"--context-before", before, 0, 10}, {"--context-after", after, 0, 10},
	} {
		if opt.value != "" {
			n, err := strconv.Atoi(opt.value)
			if err != nil || n < opt.min || n > opt.max || strconv.Itoa(n) != opt.value {
				return nil, fs.ErrInvalid
			}
			args = append(args, opt.flag, opt.value)
		}
	}
	return args, nil
}
