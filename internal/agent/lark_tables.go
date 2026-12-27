package agent

import (
	"crypto/rand"
	"encoding/json"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// A locator is valid for one turn. A link to a specific tab, range or view
// never grants metadata access to its siblings.
type tableRef struct {
	kind, token, id, view string
	wiki                  bool
	bounds                *cellRange
}
type tableScope struct {
	embedded bool
	mu       sync.RWMutex
	refs     map[string]tableRef
}

var (
	tablePath  = regexp.MustCompile(`^/(sheets|base|wiki)/([A-Za-z0-9_-]{6,96})$`)
	tableToken = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{5,95}$`)
	tableID    = regexp.MustCompile(`^tbl[A-Za-z0-9]{1,64}$`)
	viewID     = regexp.MustCompile(`^vew[A-Za-z0-9]{1,64}$`)
	cellSpec   = regexp.MustCompile(`^([A-Z]{1,3})([1-9][0-9]{0,6}):([A-Z]{1,3})([1-9][0-9]{0,6})$`)
)

type cellRange struct{ left, top, right, bottom int }

func cells(raw string) *cellRange {
	m := cellSpec.FindStringSubmatch(raw)
	if m == nil {
		return nil
	}
	column := func(s string) int {
		n := 0
		for _, c := range s {
			n = 26*n + int(c-'A') + 1
		}
		return n
	}
	top, _ := strconv.Atoi(m[2])
	bottom, _ := strconv.Atoi(m[4])
	r := &cellRange{column(m[1]), top, column(m[3]), bottom}
	if r.left > r.right || r.top > r.bottom || r.right > 16384 || r.bottom > 1048576 {
		return nil
	}
	return r
}
func (r *cellRange) contains(c *cellRange) bool {
	return r == nil || c.left >= r.left && c.top >= r.top && c.right <= r.right && c.bottom <= r.bottom
}

func parseTableURL(raw string) (string, tableRef, bool) {
	u, q := parseLarkURL(raw)
	if u == nil || u.Fragment != "" {
		return "", tableRef{}, false
	}
	m := tablePath.FindStringSubmatch(u.Path)
	if m == nil || !tableToken.MatchString(m[2]) {
		return "", tableRef{}, false
	}
	t := tableRef{kind: m[1], token: m[2], wiki: m[1] == "wiki"}
	if t.wiki {
		switch {
		case q.Has("sheet"):
			t.kind = "sheets"
		case q.Has("table"):
			t.kind = "base"
		default:
			return "", tableRef{}, false
		}
	}
	u.RawQuery = q.Encode()
	if t.kind == "sheets" {
		t.id = q.Get("sheet")
		if t.id != "" && !docAnchor.MatchString(t.id) {
			return "", tableRef{}, false
		}
		if q.Has("range") {
			t.bounds = cells(q.Get("range"))
			if t.id == "" || t.bounds == nil {
				return "", tableRef{}, false
			}
		}
		q.Del("sheet")
		q.Del("range")
	} else {
		t.id, t.view = q.Get("table"), q.Get("view")
		if t.id != "" && !tableID.MatchString(t.id) || t.view != "" && (t.id == "" || !viewID.MatchString(t.view)) {
			return "", tableRef{}, false
		}
		q.Del("table")
		q.Del("view")
	}
	return u.String(), t, len(q) == 0
}

func newTableScope(in PromptInput, mode, identity string) *tableScope {
	if mode != "links" && mode != "embedded" || identity != "user" && identity != "bot" {
		return nil
	}
	s := &tableScope{embedded: mode == "embedded" && identity == "bot", refs: map[string]tableRef{}}
	turnLinks(in, func(link string) {
		if key, t, ok := parseTableURL(link); ok {
			s.refs[key] = t
		}
	})
	return s
}

func (s *tableScope) get(kind, source string) (tableRef, error) {
	if s == nil {
		return tableRef{}, fs.ErrPermission
	}
	key := source
	if !strings.HasPrefix(key, "ref_") {
		var ok bool
		key, _, ok = parseTableURL(source)
		if !ok {
			return tableRef{}, fs.ErrPermission
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ref, ok := s.refs[key]
	if !ok || ref.kind != kind {
		return tableRef{}, fs.ErrPermission
	}
	return ref, nil
}

func (s *tableScope) register(refs []tableRef) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, ref := range refs {
		if len(s.refs) >= 128 || len(out) >= 24 {
			break
		}
		key := "ref_" + ref.kind + "_" + rand.Text()
		s.refs[key] = ref
		out = append(out, key)
	}
	return out
}

func (t tableRef) resolve(raw []byte) (tableRef, error) {
	var payload struct {
		Data struct {
			Node struct {
				Token  string `json:"node_token"`
				Object string `json:"obj_token"`
				Type   string `json:"obj_type"`
			} `json:"node"`
		} `json:"data"`
	}
	if !t.wiki || !larkOK(raw) || json.Unmarshal(raw, &payload) != nil {
		return tableRef{}, fs.ErrPermission
	}
	node := payload.Data.Node
	if node.Token != t.token || !tableToken.MatchString(node.Object) || t.kind == "base" && node.Type != "bitable" || t.kind == "sheets" && node.Type != "sheet" {
		return tableRef{}, fs.ErrPermission
	}
	t.token, t.wiki = node.Object, false
	return t, nil
}

func (t tableRef) arguments(identity string, v map[string]string) ([]string, error) {
	if t.wiki || !tableToken.MatchString(t.token) || !slices.Contains([]string{"user", "bot"}, identity) {
		return nil, fs.ErrPermission
	}
	auth := []string{"--as", identity, "--format", "json"}
	id := t.id
	if t.kind == "sheets" {
		if v["sheet_id"] != "" {
			if id != "" && id != v["sheet_id"] {
				return nil, fs.ErrPermission
			}
			id = v["sheet_id"]
		}
		if id == "" && v["range"] == "" {
			return append([]string{"sheets", "+workbook-info", "--spreadsheet-token", t.token}, auth...), nil
		}
		area := cells(v["range"])
		if !docAnchor.MatchString(id) || area == nil || !t.bounds.contains(area) || int64(area.right-area.left+1)*int64(area.bottom-area.top+1) > 2000 {
			return nil, fs.ErrInvalid
		}
		return append([]string{"sheets", "+csv-get", "--spreadsheet-token", t.token, "--sheet-id", id, "--range", v["range"], "--max-chars", "12000"}, auth...), nil
	}
	if t.kind != "base" {
		return nil, fs.ErrPermission
	}
	if v["table_id"] != "" {
		if id != "" && id != v["table_id"] {
			return nil, fs.ErrPermission
		}
		id = v["table_id"]
	}
	args := []string{"base", "+table-list", "--base-token", t.token}
	if id != "" {
		if !tableID.MatchString(id) {
			return nil, fs.ErrInvalid
		}
		args[1] = "+record-list"
		args = append(args, "--table-id", id)
		if t.view != "" {
			args = append(args, "--view-id", t.view)
		}
	}
	offset := v["offset"]
	if offset == "" {
		offset = "0"
	}
	n, err := strconv.Atoi(offset)
	if err != nil || n < 0 || n > 100000 || strconv.Itoa(n) != offset {
		return nil, fs.ErrInvalid
	}
	args = append(args, "--limit", "20", "--offset", offset)
	return append(args, auth...), nil
}
