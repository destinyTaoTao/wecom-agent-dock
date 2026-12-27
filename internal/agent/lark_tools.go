package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"slices"
	"strings"
)

var (
	errLarkLogin  = errors.New("lark identity unavailable")
	errLarkAccess = errors.New("lark resource not accessible")
	errLarkBusy   = errors.New("lark rate limited")
)

// Classify known failure codes only. CLI messages can contain authorization
// links, access tokens, account identifiers and local configuration paths.
func larkFailure(outputs ...[]byte) error {
	for _, raw := range outputs {
		if json.Valid(raw) {
			if kind := larkFailureKind(raw); kind != nil {
				return kind
			}
			continue
		}
		// Wrappers may also emit unrelated warnings on stderr. Accept only a
		// complete JSON line, never infer a code from free-form error text.
		for line := range bytes.Lines(raw) {
			line = bytes.TrimSpace(line)
			if len(line) > 0 && line[0] == '{' {
				if kind := larkFailureKind(line); kind != nil {
					return kind
				}
			}
		}
	}
	return errQueryUnavailable
}

func larkFailureKind(raw []byte) error {
	var response struct {
		OK    bool `json:"ok"`
		Error struct{ Type, Subtype string }
	}
	if json.Unmarshal(raw, &response) != nil || response.OK {
		return nil
	}
	for _, v := range []string{response.Error.Subtype, response.Error.Type} {
		switch v {
		case "config", "not_configured", "authentication", "auth", "token_expired", "not_logged_in":
			return errLarkLogin
		case "permission", "forbidden", "not_found", "permission_denied", "insufficient_scope":
			return errLarkAccess
		case "rate_limit", "rate_limited":
			return errLarkBusy
		}
	}
	return nil
}

// Shortcuts use ok=true. Some raw OpenAPI calls use code=0 instead.
func larkOK(raw []byte) bool {
	var reply struct {
		OK   *bool           `json:"ok"`
		Code *int            `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &reply) != nil || len(reply.Data) == 0 || string(reply.Data) == "null" {
		return false
	}
	return (reply.OK != nil || reply.Code != nil) && (reply.OK == nil || *reply.OK) && (reply.Code == nil || *reply.Code == 0)
}

func runLark(ctx context.Context, dir string, args, drop []string, filter func([]byte) ([]byte, error)) (string, error) {
	notices := map[string]string{"LARKSUITE_CLI_NO_UPDATE_NOTIFIER": "1", "LARKSUITE_CLI_NO_SKILLS_NOTIFIER": "1"}
	return lookupProcess(ctx, "lark-cli", dir, args, drop, notices, lookupOptions{lark: true, transform: func(raw []byte) ([]byte, error) {
		if !larkOK(raw) {
			return nil, larkFailure(raw)
		}
		if filter != nil {
			return filter(raw)
		}
		return raw, nil
	}})
}

func (r TurnRequest) addLarkTools(tools localTools, visible map[string]string, active *turnResources, id [32]byte, drop []string) {
	identity := r.TrustedLarkDocsAs
	if identity != "bot" && identity != "user" {
		return
	}
	if dir := visible["lark-doc"]; dir != "" {
		doc := larkDocTool()
		doc.run = func(ctx context.Context, values map[string]string) (text string, err error) {
			defer auditLookup(id, "fetch_lark_doc", &err)()
			turn := active.active.Load()
			if turn == nil || turn.larkIdentity != identity {
				return "", fs.ErrPermission
			}
			args, err := active.docArgs(identity, values)
			if err != nil {
				return "", err
			}
			if turn.tables != nil && turn.tables.embedded {
				if i := slices.Index(args, "--doc-format"); i >= 0 {
					args[i+1] = "xml"
				}
			}
			var handles []string
			text, err = runLark(ctx, dir, args, drop, func(raw []byte) ([]byte, error) {
				handles = turn.tables.capture(raw)
				return raw, nil
			})
			if active.active.Load() != turn {
				return "", fs.ErrPermission
			}
			for _, handle := range handles {
				if strings.HasPrefix(handle, "ref_sheets_") && visible["lark-sheets"] != "" {
					text += "\nread_lark_sheet source=" + handle
				}
				if strings.HasPrefix(handle, "ref_base_") && visible["lark-base"] != "" {
					text += "\nread_lark_base source=" + handle
				}
			}
			return text, err
		}
		tools["fetch_lark_doc"] = doc
	}
	if r.TrustedLarkTables == "" {
		return
	}
	for _, kind := range []string{"sheets", "base"} {
		dir := visible["lark-"+kind]
		if dir == "" {
			continue
		}
		name := "read_lark_sheet"
		tool := localTool{required: []string{"source"}, optional: []string{"sheet_id", "range"}, description: "Read a Feishu/Lark sheet URL explicitly shared this turn or a ref_sheets_ handle from fetch_lark_doc. For workbook links omit optional fields to list tabs. For a selected sheet give an A1 range like A1:F30, at most 2000 cells. Never widen a shared range. Check has_more before drawing conclusions."}
		if kind == "base" {
			name = "read_lark_base"
			tool.optional = []string{"table_id", "offset"}
			tool.description = "Read a Feishu/Lark Base URL explicitly shared this turn or a ref_base_ handle from fetch_lark_doc. For Base links first omit table_id to list tables. A table link reads 20 rows in the shared view. Page with offset. A page is not a total."
		}
		tool.run = func(ctx context.Context, v map[string]string) (text string, err error) {
			defer auditLookup(id, name, &err)()
			turn := active.active.Load()
			if turn == nil || turn.larkIdentity != identity {
				return "", fs.ErrPermission
			}
			ref, err := turn.tables.get(kind, v["source"])
			if err != nil {
				return "", err
			}
			if ref.wiki {
				wiki := visible["lark-wiki"]
				if wiki == "" {
					return "", fs.ErrPermission
				}
				params, _ := json.Marshal(map[string]string{"token": ref.token})
				args := []string{"wiki", "spaces", "get_node", "--as", identity, "--params", string(params), "--format", "json"}
				_, err = runLark(ctx, wiki, args, drop, func(raw []byte) ([]byte, error) {
					resolved, e := ref.resolve(raw)
					ref = resolved
					return nil, e
				})
				if err != nil {
					return "", err
				}
			}
			args, err := ref.arguments(identity, v)
			if err != nil {
				return "", err
			}
			if turn != active.active.Load() {
				return "", fs.ErrPermission
			}
			text, err = runLark(ctx, dir, args, drop, nil)
			if turn != active.active.Load() {
				return "", fs.ErrPermission
			}
			return text, err
		}
		tools[name] = tool
	}
}
