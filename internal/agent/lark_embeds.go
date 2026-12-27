package agent

import (
	"encoding/json"
	"encoding/xml"
	"io"
	"strings"
)

// Use only the structured DocxXML returned by the CLI for this request.
// Never scan text for tokens or follow arbitrary hyperlinks. The optional
// reference map belongs to the same response, not to the conversation.
func (s *tableScope) capture(raw []byte) []string {
	if s == nil || !s.embedded {
		return nil
	}
	var payload struct {
		Data struct {
			Document struct {
				Content string                                  `json:"content"`
				Refs    map[string]map[string]map[string]string `json:"reference_map"`
			} `json:"document"`
		} `json:"data"`
	}
	if !larkOK(raw) || json.Unmarshal(raw, &payload) != nil {
		return nil
	}
	doc := payload.Data.Document
	dec := xml.NewDecoder(strings.NewReader(doc.Content))
	var found []tableRef
	for {
		token, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		switch start.Name.Local {
		case "code", "pre", "codeblock", "code_block", "code-block":
			if dec.Skip() != nil {
				return nil
			}
		case "sheet", "bitable", "cite":
			if ref, ok := embeddedTable(start, doc.Refs[start.Name.Local]); ok {
				found = append(found, ref)
			}
		}
	}
	return s.register(found)
}

func embeddedTable(start xml.StartElement, refs map[string]map[string]string) (tableRef, bool) {
	attrs := map[string]string{}
	if start.Name.Space != "" {
		return tableRef{}, false
	}
	for _, attr := range start.Attr {
		if _, exists := attrs[attr.Name.Local]; exists || attr.Name.Space != "" {
			return tableRef{}, false
		}
		attrs[attr.Name.Local] = attr.Value
	}
	if handle := attrs["ref"]; handle != "" {
		if refs[handle] == nil {
			return tableRef{}, false
		}
		for k, v := range refs[handle] {
			if old, ok := attrs[k]; ok && old != v {
				return tableRef{}, false
			}
			attrs[k] = v
		}
	}
	// Fail closed on unknown selectors (for example a range, record or
	// filter). Do not silently promote a constrained reference to a whole tab.
	for k := range attrs {
		switch k {
		case "id", "ref", "token", "type", "file-type", "title", "name", "width", "height", "sheet-id", "table-id", "view-id":
		default:
			return tableRef{}, false
		}
	}
	t := tableRef{token: attrs["token"]}
	if !tableToken.MatchString(t.token) {
		return tableRef{}, false
	}
	tag := start.Name.Local
	if tag == "cite" {
		if attrs["type"] != "doc" {
			return tableRef{}, false
		}
		tag = attrs["file-type"]
	}
	switch tag {
	case "sheet", "sheets":
		t.kind, t.id = "sheets", attrs["sheet-id"]
		return t, docAnchor.MatchString(t.id) && attrs["table-id"] == "" && attrs["view-id"] == ""
	case "bitable":
		t.kind, t.id, t.view = "base", attrs["table-id"], attrs["view-id"]
		return t, tableID.MatchString(t.id) && attrs["sheet-id"] == "" && (t.view == "" || viewID.MatchString(t.view))
	}
	return tableRef{}, false
}
