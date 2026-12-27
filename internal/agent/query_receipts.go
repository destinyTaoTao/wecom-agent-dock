package agent

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

var (
	errMissingReceipt = errors.New("missing matching discovery result")
	errReportedStatus = errors.New("skill reported incomplete status")
)

// A discovery receipt comes from the tool process, never from conversation
// text. Only bounded results for this turn are retained, in memory only.
type queryReceipts struct {
	mu      sync.Mutex
	records map[[32]byte]*queryReceipt
}
type queryReceipt struct {
	at  time.Time
	raw string
}

func receiptKey(name string, q config.TrustedQuery, values map[string]string) [32]byte {
	parts := []string{name, q.CodeSHA256}
	for _, k := range q.Fields() {
		parts = append(parts, k, values[k])
	}
	return sha256.Sum256([]byte(strings.Join(parts, "\x00")))
}

// Replace the prior result before retrying. A failed or slower older lookup
// must not leave stale permissions behind.
func (r *queryReceipts) begin(key [32]byte) func(string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.records == nil || len(r.records) >= 64 {
		r.records = make(map[[32]byte]*queryReceipt)
	}
	entry := &queryReceipt{}
	r.records[key] = entry
	return func(raw string) {
		if len(raw) > maxListingBytes || !json.Valid([]byte(raw)) {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		entry.raw = raw
		entry.at = time.Now()
	}
}

func (r *queryReceipts) require(queries map[string]config.TrustedQuery, q config.TrustedQuery, values map[string]string) error {
	refs := map[string][]string{}
	for k, p := range q.Params {
		if name, _, ok := strings.Cut(p.FromResult, "."); ok {
			refs[name] = append(refs[name], k)
		}
	}
	for name, keys := range refs {
		key := receiptKey(name, queries[name], values)
		var raw string
		r.mu.Lock()
		if entry := r.records[key]; entry != nil && time.Since(entry.at) < 3*time.Minute {
			raw = entry.raw
		}
		r.mu.Unlock()
		var rows []map[string]any
		if raw == "" || json.Unmarshal([]byte(raw), &rows) != nil || !slices.ContainsFunc(rows, func(row map[string]any) bool {
			for _, k := range keys {
				p := q.Params[k]
				_, field, _ := strings.Cut(p.FromResult, ".")
				got, ok := row[field].(string)
				if !ok || got == "" || got != values[k] {
					return false
				}
				for key, want := range p.Where {
					switch v := row[key].(type) {
					case bool, string:
						if fmt.Sprint(v) != want {
							return false
						}
					default:
						return false
					}
				}
			}
			return true
		}) {
			return fmt.Errorf("%w: query_%s", errMissingReceipt, name)
		}
	}
	return nil
}

// Never forward stderr or an arbitrary field from an unsuccessful process.
func incompleteQueryStatus(raw []byte) error {
	var result struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(raw, &result) == nil {
		switch result.Status {
		case "trace_received":
			return fmt.Errorf("%w: trace_received，链路不完整，请核实采样与日志，不能当作完整调用链", errReportedStatus)
		case "trace_not_found":
			return fmt.Errorf("%w: trace_not_found，未命中链路，请核对环境、时间、采样和保留期，不能断定请求未发生", errReportedStatus)
		case "partial", "not_found", "needs_input", "needs_host_check", "needs_selection", "needs_discovery", "needs_setup", "authentication_blocked", "discovery_failed", "blocked", "error":
			return fmt.Errorf("%w: %s", errReportedStatus, result.Status)
		}
	}
	return errQueryUnavailable
}
