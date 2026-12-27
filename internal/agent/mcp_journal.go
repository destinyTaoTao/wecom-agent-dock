package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

// Observe only configured sources. Never change bytes, block SSE forwarding
// on a full response, or retain a payload in the session.
type mcpJournal struct {
	active *turnResources
	key    string
}

func (j mcpJournal) turn() *turnFiles {
	if j.active == nil {
		return nil
	}
	current := j.active.active.Load()
	if current == nil || !current.trusted {
		return nil
	}
	return current
}

func (j mcpJournal) finish(turn *turnFiles, id string, sse bool, out *lookupOutput) {
	if out == nil || out.over || j.turn() != turn {
		return
	}
	valid := func(raw []byte) bool {
		var msg struct {
			Version string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Error   json.RawMessage `json:"error"`
			Result  struct {
				Failed     bool                       `json:"isError"`
				Content    []json.RawMessage          `json:"content"`
				Structured map[string]json.RawMessage `json:"structuredContent"`
			} `json:"result"`
		}
		if json.Unmarshal(raw, &msg) != nil || msg.Version != "2.0" || string(msg.ID) != id || msg.Error != nil || msg.Result.Failed {
			return false
		}
		return len(msg.Result.Content) > 0 || len(msg.Result.Structured) > 0
	}
	body := out.buf.Bytes()
	if sse {
		var data []byte
		var match []byte
		for line := range bytes.Lines(body) {
			line = bytes.TrimRight(line, "\r\n")
			if v, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				data = append(data, v...)
				data = append(data, '\n')
			} else if len(line) == 0 && len(data) > 0 {
				if valid(data) {
					if match != nil {
						return
					}
					match = data
				}
				data = nil
			}
		}
		if match == nil {
			return
		}
		body = match
	} else if !valid(body) {
		return
	}
	digest := sha256.Sum256(body)
	turn.journal.set(j.key, fmt.Sprintf("%x", digest[:8]))
}
