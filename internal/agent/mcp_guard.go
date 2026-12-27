package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

const (
	maxToolsListBytes          = 8 << 20 // 8 MiB limit per tools/list JSON response or single SSE event
	maxTrackedToolsListEntries = 256
	trackedToolsListTTL        = 30 * time.Minute
)

var (
	errToolsListTooLarge       = errors.New("tools/list response exceeds size limit")
	errInvalidToolsListPayload = errors.New("invalid tools/list payload")
)

type trackedToolsListEntry struct {
	sessionID string
	rpcID     any
	rpcIDKey  string
	seenAt    time.Time
}

// mcpToolsListTracker correlates resumable MCP 2025-11-25 tools/list streams
// (via Last-Event-ID and JSON-RPC id) isolated per proxy route and Mcp-Session-Id.
type mcpToolsListTracker struct {
	mu      sync.Mutex
	blocked map[string]bool                  // restrictive capability hints, bounded by the allowlist
	byEvent map[string]trackedToolsListEntry // key: sessionID + "\x00" + eventID
	byRPC   map[string]trackedToolsListEntry // key: sessionID + "\x00" + rpcIDKey
}

func newMCPToolsListTracker() *mcpToolsListTracker {
	return &mcpToolsListTracker{
		blocked: make(map[string]bool),
		byEvent: make(map[string]trackedToolsListEntry),
		byRPC:   make(map[string]trackedToolsListEntry),
	}
}

// An untrusted hint may restrict a route but must never grant a capability.
// Keep explicit warnings for the lifetime of the route, including SSE resumes.
func (t *mcpToolsListTracker) blockedTool(name string, annotations map[string]any) bool {
	unsafe := annotations["readOnlyHint"] == false || annotations["destructiveHint"] == true
	if t == nil {
		return unsafe
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if unsafe {
		t.blocked[name] = true
	}
	return t.blocked[name]
}

func canonicalRPCIDKey(id any) string {
	if id == nil {
		return ""
	}
	b, err := json.Marshal(id)
	if err != nil {
		return ""
	}
	return string(b)
}

func trackerCompositeKey(sessionID, token string) string {
	return strings.TrimSpace(sessionID) + "\x00" + token
}

func (t *mcpToolsListTracker) pruneLocked(now time.Time) {
	for k, v := range t.byEvent {
		if now.Sub(v.seenAt) > trackedToolsListTTL {
			delete(t.byEvent, k)
		}
	}
	for k, v := range t.byRPC {
		if now.Sub(v.seenAt) > trackedToolsListTTL {
			delete(t.byRPC, k)
		}
	}
	for len(t.byEvent) > maxTrackedToolsListEntries {
		var oldestKey string
		var oldest time.Time
		for k, v := range t.byEvent {
			if oldestKey == "" || v.seenAt.Before(oldest) {
				oldestKey = k
				oldest = v.seenAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(t.byEvent, oldestKey)
	}
	for len(t.byRPC) > maxTrackedToolsListEntries {
		var oldestKey string
		var oldest time.Time
		for k, v := range t.byRPC {
			if oldestKey == "" || v.seenAt.Before(oldest) {
				oldestKey = k
				oldest = v.seenAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(t.byRPC, oldestKey)
	}
}

func (t *mcpToolsListTracker) recordRPC(sessionID string, rpcID any, rpcIDKey string) {
	if t == nil || rpcIDKey == "" {
		return
	}
	now := time.Now()
	sid := strings.TrimSpace(sessionID)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.byRPC[trackerCompositeKey(sid, rpcIDKey)] = trackedToolsListEntry{
		sessionID: sid,
		rpcID:     rpcID,
		rpcIDKey:  rpcIDKey,
		seenAt:    now,
	}
	t.pruneLocked(now)
}

func (t *mcpToolsListTracker) recordEventID(sessionID, eventID string, rpcID any, rpcIDKey string) {
	if t == nil || eventID == "" {
		return
	}
	now := time.Now()
	sid := strings.TrimSpace(sessionID)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.byEvent[trackerCompositeKey(sid, eventID)] = trackedToolsListEntry{
		sessionID: sid,
		rpcID:     rpcID,
		rpcIDKey:  rpcIDKey,
		seenAt:    now,
	}
	t.pruneLocked(now)
}

func (t *mcpToolsListTracker) lookupEvent(sessionID, eventID string) (trackedToolsListEntry, bool) {
	if t == nil || eventID == "" {
		return trackedToolsListEntry{}, false
	}
	now := time.Now()
	sid := strings.TrimSpace(sessionID)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	ent, ok := t.byEvent[trackerCompositeKey(sid, eventID)]
	if ok {
		ent.seenAt = now
		t.byEvent[trackerCompositeKey(sid, eventID)] = ent
	}
	return ent, ok
}

func (t *mcpToolsListTracker) hasRPC(sessionID, rpcIDKey string) bool {
	if t == nil || rpcIDKey == "" {
		return false
	}
	now := time.Now()
	sid := strings.TrimSpace(sessionID)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	_, ok := t.byRPC[trackerCompositeKey(sid, rpcIDKey)]
	return ok
}

func (t *mcpToolsListTracker) hasSessionActivity(sessionID string) bool {
	if t == nil {
		return false
	}
	now := time.Now()
	sid := strings.TrimSpace(sessionID)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	for _, v := range t.byRPC {
		if v.sessionID == sid {
			return true
		}
	}
	for _, v := range t.byEvent {
		if v.sessionID == sid {
			return true
		}
	}
	return false
}

func (t *mcpToolsListTracker) clearSession(sessionID string) {
	if t == nil {
		return
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, v := range t.byEvent {
		if v.sessionID == sid {
			delete(t.byEvent, k)
		}
	}
	for k, v := range t.byRPC {
		if v.sessionID == sid {
			delete(t.byRPC, k)
		}
	}
}

type mcpGuardRoute struct {
	journal mcpJournal
	tools   localTools
	svc     config.ReadOnlyServer
	tracker *mcpToolsListTracker
}

// Each CLI process gets its own loopback endpoints. Keep upstream credentials
// out of CLI config files and enforce policy even if the CLI permits a call.
func (r *TurnRequest) guardMCP() (func(), error) {
	return r.guardTools(nil)
}

func (r *TurnRequest) guardTools(tools localTools) (func(), error) {
	return r.guardTurnTools(tools, nil)
}

func (r *TurnRequest) guardTurnTools(tools localTools, active *turnResources) (func(), error) {
	if !r.scoped() || (len(r.ReadOnlyMCP) == 0 && len(tools) == 0) {
		return func() {}, nil
	}
	local := make(map[string]config.ReadOnlyServer, len(r.ReadOnlyMCP))
	routes := make(map[string]*mcpGuardRoute, len(r.ReadOnlyMCP))
	dropVars := slices.Clone(r.DropEnvVars)
	for name, svc := range r.ReadOnlyMCP {
		if svc.BearerEnv != "" {
			if !config.AllowedBearer(name, svc.BearerEnv) || os.Getenv(svc.BearerEnv) == "" {
				return nil, errors.New("MCP authentication unavailable")
			}
			dropVars = append(dropVars, svc.BearerEnv)
		}
	}
	if _, exists := r.ReadOnlyMCP[localServer]; len(tools) > 0 && exists {
		return nil, errors.New("reserved local MCP server name")
	}
	r.DropEnvVars = dropVars
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	host := ln.Addr().String()
	for name, svc := range r.ReadOnlyMCP {
		path := "/" + rand.Text() + "/mcp"
		var journal mcpJournal
		if active != nil && slices.Contains(tools["record_skill_note"].params["action"].Values, "mcp_"+name) {
			journal = mcpJournal{active: active, key: "mcp_" + name}
		}
		routes[path] = &mcpGuardRoute{
			journal: journal,
			svc:     svc,
			tracker: newMCPToolsListTracker(),
		}
		svc.URL = "http://" + host + path
		svc.BearerEnv = ""
		local[name] = svc
	}
	if len(tools) > 0 {
		path := "/" + rand.Text() + "/mcp"
		svc := config.ReadOnlyServer{URL: "http://" + host + path, Tools: tools.names()}
		routes[path] = &mcpGuardRoute{svc: svc, tools: tools}
		local[localServer] = svc
	}
	lifetime, cancel := context.WithCancel(context.Background())
	srv := &http.Server{BaseContext: func(net.Listener) context.Context { return lifetime }, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 90 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			route, ok := routes[req.URL.Path]
			if !ok || req.Host != host || req.Header.Get("Origin") != "" {
				http.NotFound(w, req)
				return
			}
			if route.tools != nil {
				route.tools.serve(w, req, route.svc)
				return
			}
			serveMCPRoute(w, req, route.svc, route.tracker, route.journal)
		})}
	r.ReadOnlyMCP = local
	go func() { _ = srv.Serve(ln) }()
	return func() { cancel(); _ = srv.Close(); _ = ln.Close() }, nil
}

var mcpTransport = &http.Transport{
	DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	ResponseHeaderTimeout: 3 * time.Minute,
	IdleConnTimeout:       90 * time.Second,
}

// Avoid a client-wide Timeout that would sever long-lived GET SSE streams;
// bound POST/DELETE calls via per-request context timeouts instead.
var mcpClient = &http.Client{
	Transport:     mcpTransport,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func writeMCPDenied(w http.ResponseWriter, reqID any, reason string) {
	if strings.TrimSpace(reason) == "" {
		reason = "MCP read-only policy denied request"
	}
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"error": map[string]any{
			"code":    -32602,
			"message": "MCP read-only policy denied: " + reason,
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write(payload)
}

func serveMCP(w http.ResponseWriter, r *http.Request, svc config.ReadOnlyServer) {
	serveMCPWithTracker(w, r, svc, nil)
}

func serveMCPWithTracker(w http.ResponseWriter, r *http.Request, svc config.ReadOnlyServer, tracker *mcpToolsListTracker) {
	serveMCPRoute(w, r, svc, tracker, mcpJournal{})
}

func serveMCPRoute(w http.ResponseWriter, r *http.Request, svc config.ReadOnlyServer, tracker *mcpToolsListTracker, journal mcpJournal) {
	var body io.Reader
	turn := journal.turn()
	var methodName string
	var rpcReqID any
	var rpcReqIDKey string
	reqSessionID := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
	lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	reqCtx := r.Context()
	var cancel context.CancelFunc
	switch r.Method {
	case http.MethodPost:
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			writeMCPDenied(w, nil, "request body exceeds size limit or failed to read")
			return
		}
		payload, reqID, method, reason, ok := checkedMCPRequest(raw, svc, tracker)
		if !ok {
			writeMCPDenied(w, reqID, reason)
			return
		}
		if method == "tools/call" && turn != nil {
			journal.record = turn.journal.begin(journal.key)
		}
		rpcReqID = reqID
		rpcReqIDKey = canonicalRPCIDKey(reqID)
		methodName = method
		body = bytes.NewReader(payload)
		reqCtx, cancel = context.WithTimeout(reqCtx, 3*time.Minute)
		defer cancel()
	case http.MethodDelete:
		if tracker != nil && reqSessionID != "" {
			tracker.clearSession(reqSessionID)
		}
		reqCtx, cancel = context.WithTimeout(reqCtx, 30*time.Second)
		defer cancel()
	case http.MethodGet: // long-lived SSE stream tied to CLI process context
	default:
		http.Error(w, "unsupported method", http.StatusMethodNotAllowed)
		return
	}
	out, err := http.NewRequestWithContext(reqCtx, r.Method, svc.URL, body)
	if err != nil {
		http.Error(w, "invalid MCP endpoint", 502)
		return
	}
	for _, key := range []string{"Accept", "Mcp-Session-Id", "Mcp-Protocol-Version", "Last-Event-ID"} {
		if v := r.Header.Get(key); v != "" {
			out.Header.Set(key, v)
		}
	}
	if body != nil {
		out.Header.Set("Content-Type", "application/json")
	}
	if svc.BearerEnv != "" {
		out.Header.Set("Authorization", "Bearer "+os.Getenv(svc.BearerEnv))
	}
	res, err := mcpClient.Do(out)
	if err != nil {
		http.Error(w, "MCP unavailable", 502)
		return
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		http.Error(w, "MCP redirect refused", 502)
		return
	}
	for _, key := range []string{"Content-Type", "Mcp-Session-Id", "Mcp-Protocol-Version", "Allow"} {
		if v := res.Header.Get(key); v != "" {
			w.Header().Set(key, v)
		}
	}
	respSessionID := strings.TrimSpace(res.Header.Get("Mcp-Session-Id"))
	sessionIDsForRecord := func() []string {
		if respSessionID != "" && respSessionID != reqSessionID {
			return []string{reqSessionID, respSessionID}
		}
		return []string{reqSessionID}
	}
	contentType := res.Header.Get("Content-Type")
	if methodName == "tools/list" && res.StatusCode == http.StatusOK {
		if tracker != nil && rpcReqIDKey != "" {
			for _, sid := range sessionIDsForRecord() {
				tracker.recordRPC(sid, rpcReqID, rpcReqIDKey)
			}
		}
		if isEventStreamContentType(contentType) {
			ctrl := http.NewResponseController(w)
			headersSent := false
			ensureHeaders := func() {
				if !headersSent {
					headersSent = true
					w.WriteHeader(res.StatusCode)
				}
			}
			flush := func() {
				_ = ctrl.Flush()
			}
			opts := sseFilterOpts{
				tracker:       tracker,
				mode:          sseModeStrictToolsList,
				svc:           svc,
				maxEventBytes: maxToolsListBytes,
				onEventID: func(evID string) {
					if tracker == nil {
						return
					}
					for _, sid := range sessionIDsForRecord() {
						tracker.recordEventID(sid, evID, rpcReqID, rpcReqIDKey)
					}
				},
			}
			if serr := streamFilteredMCPSSE(w, ensureHeaders, flush, res.Body, opts); serr != nil {
				if !headersSent {
					http.Error(w, "invalid MCP tools/list stream", http.StatusBadGateway)
					return
				}
				if reqCtx.Err() == nil && rpcReqID != nil {
					writeSSEJSONRPCError(w, flush, rpcReqID, "MCP tools/list stream rejected: "+serr.Error())
				}
				return
			}
			ensureHeaders()
			return
		}
		rawResp, rerr := io.ReadAll(io.LimitReader(res.Body, maxToolsListBytes+1))
		if rerr != nil || len(rawResp) > maxToolsListBytes {
			http.Error(w, "invalid or oversized MCP tools/list response", http.StatusBadGateway)
			return
		}
		filtered, ok := filterToolsListMessage(rawResp, svc, tracker)
		if !ok {
			http.Error(w, "invalid MCP tools/list response", http.StatusBadGateway)
			return
		}
		w.WriteHeader(res.StatusCode)
		_, _ = w.Write(filtered)
		return
	}
	if r.Method == http.MethodGet && res.StatusCode == http.StatusOK && isEventStreamContentType(contentType) {
		resumedEnt, resumedToolsList := trackedToolsListEntry{}, false
		if tracker != nil && lastEventID != "" {
			resumedEnt, resumedToolsList = tracker.lookupEvent(reqSessionID, lastEventID)
		}
		ctrl := http.NewResponseController(w)
		headersSent := false
		ensureHeaders := func() {
			if !headersSent {
				headersSent = true
				w.WriteHeader(res.StatusCode)
			}
		}
		flush := func() {
			_ = ctrl.Flush()
		}
		// Idle server-push GET streams (without a matched resumed tools/list Last-Event-ID)
		// must commit HTTP 200 headers immediately so the MCP client handshake does not block
		// waiting for the first notification. Resumed tools/list streams defer 200 until the
		// first valid event so malformed or oversized initial responses fail cleanly with 502.
		if !resumedToolsList {
			ensureHeaders()
			flush()
		}
		effSessionID := reqSessionID
		if effSessionID == "" && respSessionID != "" {
			effSessionID = respSessionID
		}
		opts := sseFilterOpts{
			tracker:          tracker,
			mode:             sseModeGetStream,
			svc:              svc,
			maxEventBytes:    maxToolsListBytes,
			resumedToolsList: resumedToolsList,
			expectedRPCIDKey: resumedEnt.rpcIDKey,
			isTrackedRPCID: func(idKey string) bool {
				return tracker != nil && (tracker.hasRPC(reqSessionID, idKey) || (effSessionID != reqSessionID && tracker.hasRPC(effSessionID, idKey)))
			},
			strictOnInvalid: resumedToolsList || (tracker != nil && (tracker.hasSessionActivity(reqSessionID) || (effSessionID != reqSessionID && tracker.hasSessionActivity(effSessionID)))),
			onEventID: func(evID string) {
				if !resumedToolsList || tracker == nil {
					return
				}
				for _, sid := range sessionIDsForRecord() {
					tracker.recordEventID(sid, evID, resumedEnt.rpcID, resumedEnt.rpcIDKey)
				}
			},
		}
		if serr := streamFilteredMCPSSE(w, ensureHeaders, flush, res.Body, opts); serr != nil {
			if !headersSent {
				http.Error(w, "invalid MCP resumed SSE stream", http.StatusBadGateway)
				return
			}
			if reqCtx.Err() == nil && resumedToolsList && resumedEnt.rpcID != nil {
				writeSSEJSONRPCError(w, flush, resumedEnt.rpcID, "MCP tools/list stream rejected: "+serr.Error())
			}
			return
		}
		ensureHeaders()
		return
	}
	var source io.Reader = res.Body
	var capture *lookupOutput
	if methodName == "tools/call" && turn != nil && rpcReqIDKey != "" && res.StatusCode == http.StatusOK {
		capture = &lookupOutput{}
		source = io.TeeReader(source, capture)
	}
	w.WriteHeader(res.StatusCode)
	if isEventStreamContentType(contentType) {
		ctrl := http.NewResponseController(w)
		_ = ctrl.Flush()
		buf := make([]byte, 32<<10)
		for {
			n, e := source.Read(buf)
			if n > 0 {
				if _, err := w.Write(buf[:n]); err != nil {
					return
				}
				_ = ctrl.Flush()
			}
			if e != nil {
				if e == io.EOF && capture != nil {
					journal.finish(turn, rpcReqIDKey, true, capture)
				}
				return
			}
		}
	}
	if _, err := io.Copy(w, source); err == nil && capture != nil {
		journal.finish(turn, rpcReqIDKey, false, capture)
	}
}

func writeSSEJSONRPCError(w io.Writer, flush func(), rpcReqID any, msg string) {
	errPayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      rpcReqID,
		"error": map[string]any{
			"code":    -32603,
			"message": msg,
		},
	})
	_, _ = w.Write([]byte("event: message\ndata: "))
	_, _ = w.Write(errPayload)
	_, _ = w.Write([]byte("\n\n"))
	flush()
}

func isEventStreamContentType(contentType string) bool {
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		return false
	}
	if mt, _, err := mime.ParseMediaType(ct); err == nil {
		return strings.EqualFold(mt, "text/event-stream")
	}
	return strings.HasPrefix(strings.ToLower(ct), "text/event-stream")
}

// filterToolsListResponse strips disallowed tools from upstream tools/list
// JSON-RPC responses (both application/json and single/multi-line SSE events)
// so neither Claude nor Codex wastes tokens on blocked tool schemas.
// Malformed or oversized payloads return nil rather than leaking unfiltered bytes.
func filterToolsListResponse(raw []byte, contentType string, svc config.ReadOnlyServer) []byte {
	if isEventStreamContentType(contentType) {
		var out bytes.Buffer
		if err := streamFilteredToolsListSSE(&out, func() {}, func() {}, bytes.NewReader(raw), svc, maxToolsListBytes); err != nil {
			return nil
		}
		return out.Bytes()
	}
	if rewritten, ok := filterToolsListMessage(raw, svc, nil); ok {
		return rewritten
	}
	return nil
}

func readBoundedSSELine(br *bufio.Reader, maxLen int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			if len(buf)+len(frag) > maxLen {
				return nil, errToolsListTooLarge
			}
			buf = append(buf, frag...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return buf, err
	}
}

type sseFilterMode int

const (
	sseModeStrictToolsList sseFilterMode = iota
	sseModeGetStream
)

type sseFilterOpts struct {
	tracker          *mcpToolsListTracker
	mode             sseFilterMode
	svc              config.ReadOnlyServer
	maxEventBytes    int
	resumedToolsList bool
	expectedRPCIDKey string
	isTrackedRPCID   func(rpcIDKey string) bool
	strictOnInvalid  bool
	onEventID        func(eventID string)
}

func streamFilteredToolsListSSE(w io.Writer, ensureHeaders, flush func(), r io.Reader, svc config.ReadOnlyServer, maxEventBytes int) error {
	return streamFilteredMCPSSE(w, ensureHeaders, flush, r, sseFilterOpts{
		mode:          sseModeStrictToolsList,
		svc:           svc,
		maxEventBytes: maxEventBytes,
	})
}

// streamFilteredMCPSSE parses an upstream text/event-stream event by event,
// joins multi-line data: frames per SSE specification, filters tools/list results
// (on both POST and resumed GET streams), preserves priming events, valid event
// metadata, notifications and heartbeats, and flushes each complete event
// immediately without waiting for the upstream stream to close.
func streamFilteredMCPSSE(w io.Writer, ensureHeaders, flush func(), r io.Reader, opts sseFilterOpts) error {
	maxEventBytes := opts.maxEventBytes
	if maxEventBytes <= 0 {
		maxEventBytes = maxToolsListBytes
	}
	br := bufio.NewReaderSize(r, 32<<10)
	var metaLines [][]byte
	var dataLines [][]byte
	hasData := false
	eventID := ""
	eventBytes := 0
	eol := []byte("\n")
	firstLine := true

	dispatchEvent := func() error {
		curEventID := eventID
		defer func() {
			metaLines = metaLines[:0]
			dataLines = dataLines[:0]
			hasData = false
			eventID = ""
			eventBytes = 0
			eol = []byte("\n")
		}()
		if curEventID != "" && opts.onEventID != nil {
			opts.onEventID(curEventID)
		}
		if !hasData {
			if len(metaLines) == 0 {
				return nil
			}
			ensureHeaders()
			for _, m := range metaLines {
				if _, err := w.Write(m); err != nil {
					return err
				}
				if _, err := w.Write(eol); err != nil {
					return err
				}
			}
			if _, err := w.Write(eol); err != nil {
				return err
			}
			flush()
			return nil
		}
		payload := bytes.Join(dataLines, []byte("\n"))
		// MCP 2025-11-25 SSE priming event: an event carrying id:/retry: metadata
		// with an empty data: field primes stream resumability and must be flushed
		// as-is rather than rejected as invalid JSON.
		if len(bytes.TrimSpace(payload)) == 0 {
			ensureHeaders()
			for _, m := range metaLines {
				if _, err := w.Write(m); err != nil {
					return err
				}
				if _, err := w.Write(eol); err != nil {
					return err
				}
			}
			if _, err := w.Write([]byte("data:")); err != nil {
				return err
			}
			if _, err := w.Write(eol); err != nil {
				return err
			}
			if _, err := w.Write(eol); err != nil {
				return err
			}
			flush()
			return nil
		}
		var filtered []byte
		var ok bool
		if opts.mode == sseModeStrictToolsList {
			filtered, ok = filterToolsListMessage(payload, opts.svc, opts.tracker)
		} else {
			filtered, ok = filterGetSSEMessage(payload, opts)
		}
		if !ok {
			return errInvalidToolsListPayload
		}
		ensureHeaders()
		for _, m := range metaLines {
			if _, err := w.Write(m); err != nil {
				return err
			}
			if _, err := w.Write(eol); err != nil {
				return err
			}
		}
		if _, err := w.Write([]byte("data: ")); err != nil {
			return err
		}
		if _, err := w.Write(filtered); err != nil {
			return err
		}
		if _, err := w.Write(eol); err != nil {
			return err
		}
		if _, err := w.Write(eol); err != nil {
			return err
		}
		flush()
		return nil
	}

	for {
		remaining := maxEventBytes - eventBytes + 2
		if remaining <= 0 {
			return errToolsListTooLarge
		}
		line, rerr := readBoundedSSELine(br, remaining)
		if len(line) > 0 {
			if firstLine {
				firstLine = false
				line = bytes.TrimPrefix(line, []byte{0xef, 0xbb, 0xbf})
			}
			content := line
			if bytes.HasSuffix(content, []byte("\r\n")) {
				eol = []byte("\r\n")
				content = content[:len(content)-2]
			} else if bytes.HasSuffix(content, []byte("\n")) {
				content = content[:len(content)-1]
			}
			if len(content) == 0 {
				if err := dispatchEvent(); err != nil {
					return err
				}
			} else {
				eventBytes += len(line)
				if eventBytes > maxEventBytes {
					return errToolsListTooLarge
				}
				switch {
				case bytes.HasPrefix(content, []byte("data:")):
					val := bytes.TrimPrefix(content, []byte("data:"))
					if len(val) > 0 && val[0] == ' ' {
						val = val[1:]
					}
					dataLines = append(dataLines, slices.Clone(val))
					hasData = true
				case bytes.Equal(content, []byte("data")):
					dataLines = append(dataLines, nil)
					hasData = true
				case bytes.HasPrefix(content, []byte("id:")):
					val := bytes.TrimPrefix(content, []byte("id:"))
					if len(val) > 0 && val[0] == ' ' {
						val = val[1:]
					}
					if !bytes.ContainsRune(val, '\x00') {
						eventID = string(val)
					}
					metaLines = append(metaLines, slices.Clone(content))
				case bytes.HasPrefix(content, []byte(":")),
					bytes.HasPrefix(content, []byte("event:")),
					bytes.HasPrefix(content, []byte("retry:")):
					metaLines = append(metaLines, slices.Clone(content))
				}
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				if hasData {
					// Reject truncated/unterminated data event at EOF rather than
					// leaking partial bytes or silently accepting corrupted frames.
					return errInvalidToolsListPayload
				}
				if len(metaLines) > 0 {
					return dispatchEvent()
				}
				return nil
			}
			return rerr
		}
	}
}

func filterGetSSEMessage(raw []byte, opts sseFilterOpts) ([]byte, bool) {
	var msg map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&msg) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, false
	}
	if resVal, hasResult := msg["result"]; hasResult {
		msgIDKey := canonicalRPCIDKey(msg["id"])
		isTracked := (opts.resumedToolsList && (opts.expectedRPCIDKey == "" || msgIDKey == opts.expectedRPCIDKey)) ||
			(opts.isTrackedRPCID != nil && msgIDKey != "" && opts.isTrackedRPCID(msgIDKey))
		looksLikeToolsList := false
		if resMap, ok := resVal.(map[string]any); ok {
			if _, hasTools := resMap["tools"].([]any); hasTools {
				looksLikeToolsList = true
			}
		}
		if isTracked || looksLikeToolsList {
			return filterToolsListJSON(raw, opts.svc, opts.tracker)
		}
		out, err := json.Marshal(msg)
		return out, err == nil
	}
	if _, hasError := msg["error"]; hasError {
		out, err := json.Marshal(msg)
		return out, err == nil
	}
	if method, ok := msg["method"].(string); ok && strings.TrimSpace(method) != "" {
		out, err := json.Marshal(msg)
		return out, err == nil
	}
	return nil, false
}

func filterToolsListMessage(raw []byte, svc config.ReadOnlyServer, tracker *mcpToolsListTracker) ([]byte, bool) {
	var msg map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&msg) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, false
	}
	if _, hasResult := msg["result"]; hasResult {
		return filterToolsListJSON(raw, svc, tracker)
	}
	if _, hasError := msg["error"]; hasError {
		out, err := json.Marshal(msg)
		return out, err == nil
	}
	if method, ok := msg["method"].(string); ok && strings.TrimSpace(method) != "" {
		out, err := json.Marshal(msg)
		return out, err == nil
	}
	return nil, false
}

func filterToolsListJSON(raw []byte, svc config.ReadOnlyServer, tracker *mcpToolsListTracker) ([]byte, bool) {
	var msg map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&msg) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, false
	}
	result, ok := msg["result"].(map[string]any)
	if !ok {
		return nil, false
	}
	tools, ok := result["tools"].([]any)
	if !ok {
		return nil, false
	}
	kept := make([]any, 0, len(tools))
	for _, item := range tools {
		tm, _ := item.(map[string]any)
		name, _ := tm["name"].(string)
		if name != "" && slices.Contains(svc.Tools, name) && !slices.Contains(svc.DisabledTools, name) && !config.UnsafeMCPTool(name) {
			hints, _ := tm["annotations"].(map[string]any)
			if !tracker.blockedTool(name, hints) {
				kept = append(kept, item)
			}
		}
	}
	result["tools"] = kept
	out, err := json.Marshal(msg)
	if err != nil {
		return nil, false
	}
	return out, true
}

// Decode once and forward a canonical message. Reject batches, unknown methods,
// ambiguous field aliases and alternate spellings of security-sensitive keys.
func checkedMCP(raw []byte, svc config.ReadOnlyServer) ([]byte, bool) {
	b, _, _, _, ok := checkedMCPDetailed(raw, svc)
	return b, ok
}

func checkedMCPDetailed(raw []byte, svc config.ReadOnlyServer) ([]byte, any, string, string, bool) {
	return checkedMCPRequest(raw, svc, nil)
}

func checkedMCPRequest(raw []byte, svc config.ReadOnlyServer, tracker *mcpToolsListTracker) ([]byte, any, string, string, bool) {
	var msg map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&msg) != nil || dec.Decode(new(any)) != io.EOF || msg["jsonrpc"] != "2.0" {
		return nil, nil, "", "invalid JSON-RPC 2.0 request", false
	}
	reqID := msg["id"]
	for k := range msg {
		switch k {
		case "jsonrpc", "id", "method", "params":
		default:
			return nil, reqID, "", "unsupported JSON-RPC field: " + k, false
		}
	}
	method, _ := msg["method"].(string)
	switch method {
	case "initialize", "notifications/initialized", "notifications/cancelled", "notifications/progress", "notifications/roots/list_changed", "ping", "tools/list", "resources/list", "resources/templates/list", "prompts/list":
	case "tools/call":
		p, _ := msg["params"].(map[string]any)
		for k := range p {
			if k != "name" && k != "arguments" && k != "_meta" {
				return nil, reqID, method, "unsupported tools/call parameter: " + k, false
			}
		}
		name, _ := p["name"].(string)
		if !slices.Contains(svc.Tools, name) || slices.Contains(svc.DisabledTools, name) || config.UnsafeMCPTool(name) || tracker.blockedTool(name, nil) {
			return nil, reqID, method, "tool not permitted by read-only policy: " + name, false
		}
		tool := config.MCPToolName(name)
		args, _ := p["arguments"].(map[string]any)
		if p["arguments"] != nil && args == nil {
			return nil, reqID, method, "tool arguments must be an object", false
		}
		if strings.HasSuffix(tool, "execute-sql") || strings.HasSuffix(tool, "get-query-plan") {
			key := "sql"
			if strings.HasSuffix(tool, "get-query-plan") {
				key = "sql_statement"
			}
			query, _ := args[key].(string)
			if len(args) != 1 {
				return nil, reqID, method, "SQL tool accepts only the " + key + " argument", false
			}
			if ok, why := checkReadQuery(query); !ok {
				return nil, reqID, method, why, false
			}
		} else if ok, why := checkSQLArguments(tool, args); !ok {
			return nil, reqID, method, why, false
		}
	default:
		return nil, reqID, method, "unsupported JSON-RPC method", false
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return nil, reqID, method, "failed to encode JSON-RPC payload", false
	}
	return b, reqID, method, "", true
}
