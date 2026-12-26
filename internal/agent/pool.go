package agent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type PoolOptions struct {
	MaxSessions int
	IdleTTL     time.Duration
}

type poolEntry struct {
	key         string
	session     PersistentSession
	fingerprint string
	generation  uint64
	stale       bool
	inUse       bool
	lastUsed    time.Time
	order       uint64
}

// SessionPool maintains a bounded LRU pool of warm PersistentSession processes
// across active users, automatically reaping idle processes and evicting stale ones.
type SessionPool struct {
	maxSessions int
	idleTTL     time.Duration

	mu         sync.Mutex
	closed     bool
	generation uint64
	sequence   uint64
	entries    map[string]*poolEntry

	hits      atomic.Int64
	misses    atomic.Int64
	evictions atomic.Int64

	stopCh   chan struct{}
	stopOnce sync.Once
}

func NewSessionPool(opts PoolOptions) *SessionPool {
	if opts.MaxSessions < 0 {
		opts.MaxSessions = 0
	}
	if opts.IdleTTL <= 0 {
		opts.IdleTTL = 10 * time.Minute
	}
	p := &SessionPool{
		maxSessions: opts.MaxSessions,
		idleTTL:     opts.IdleTTL,
		entries:     make(map[string]*poolEntry),
		stopCh:      make(chan struct{}),
	}
	if p.maxSessions > 0 {
		go p.reapLoop()
	}
	return p
}

func (p *SessionPool) Enabled() bool {
	return p != nil && p.maxSessions > 0
}

func (p *SessionPool) Stats() PoolStats {
	if p == nil {
		return PoolStats{}
	}
	p.mu.Lock()
	cur := len(p.entries)
	inUse := 0
	for _, e := range p.entries {
		if e.inUse {
			inUse++
		}
	}
	p.mu.Unlock()
	return PoolStats{
		Enabled:     p.maxSessions > 0,
		MaxSessions: p.maxSessions,
		Current:     cur,
		InUse:       inUse,
		Idle:        cur - inUse,
		Hits:        p.hits.Load(),
		Misses:      p.misses.Load(),
		Evictions:   p.evictions.Load(),
	}
}

// RunTurn acquires an existing warm session (or opens a new one) for req.SessionKey,
// runs the turn, and returns the warm session to the pool on clean completion.
func (p *SessionPool) RunTurn(
	ctx context.Context,
	adapter PersistentAdapter,
	req TurnRequest,
	emit EventFunc,
) (*TurnResult, error) {
	key := req.SessionKey

	// Capture generation before computing fingerprint so a concurrent UpdateConfig + EvictAll
	// invalidates any session opened with pre-reload adapter config.
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, context.Canceled
	}
	startGen := p.generation
	p.mu.Unlock()

	wantFP := adapter.SessionFingerprint(req)

	var entry *poolEntry
	var warmHit bool
	var toClose []PersistentSession

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, context.Canceled
	}
	if existing, ok := p.entries[key]; ok {
		// Reuse only if idle, not stale, current generation, alive, fingerprint matches, and thread matches.
		threadOK := req.ThreadID != "" && existing.session.ThreadID() == req.ThreadID
		if !existing.inUse && !existing.stale && existing.generation == p.generation && existing.session.Alive() && existing.fingerprint == wantFP && threadOK {
			existing.inUse = true
			existing.lastUsed = time.Now()
			entry = existing
			warmHit = true
		} else if !existing.inUse {
			delete(p.entries, key)
			toClose = append(toClose, existing.session)
			p.evictions.Add(1)
		}
	}
	if entry == nil {
		// Evict least-recently-used idle entry if pool is at capacity.
		for len(p.entries) >= p.maxSessions {
			victim := p.oldestIdleLocked()
			if victim == nil {
				break
			}
			delete(p.entries, victim.key)
			toClose = append(toClose, victim.session)
			p.evictions.Add(1)
		}
	}
	p.mu.Unlock()

	for _, s := range toClose {
		_ = s.Close()
	}

	if warmHit {
		p.hits.Add(1)
	} else {
		p.misses.Add(1)
		sess, err := adapter.OpenSession(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrNotSent, err)
		}
		entry = &poolEntry{
			key:         key,
			session:     sess,
			fingerprint: wantFP,
			generation:  startGen,
			inUse:       true,
			lastUsed:    time.Now(),
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = sess.Close()
			return nil, context.Canceled
		}
		if p.generation != startGen {
			// EvictAll bumped generation while OpenSession was running; never pool this session.
			entry.stale = true
		} else if _, exists := p.entries[key]; !exists && len(p.entries) < p.maxSessions {
			p.entries[key] = entry
		}
		p.mu.Unlock()
	}

	res, err := entry.session.SendTurn(ctx, req.UserPrompt, emit)
	if err != nil || !entry.session.Alive() {
		p.removeAndClose(key, entry)
		return res, err
	}

	// Mark idle and keep warm only if still current, non-stale, and pool is open.
	p.mu.Lock()
	if cur, ok := p.entries[key]; ok && cur == entry && !p.closed && !entry.stale && entry.generation == p.generation {
		p.sequence++
		entry.order = p.sequence
		entry.inUse = false
		entry.lastUsed = time.Now()
		p.mu.Unlock()
	} else {
		removedStale := false
		if cur, ok := p.entries[key]; ok && cur == entry {
			delete(p.entries, key)
			removedStale = entry.stale || entry.generation != p.generation
		}
		p.mu.Unlock()
		if removedStale {
			p.evictions.Add(1)
		}
		_ = entry.session.Close()
	}

	if res != nil {
		res.WarmHit = warmHit
	}
	return res, nil
}

func (p *SessionPool) removeAndClose(key string, target *poolEntry) {
	p.mu.Lock()
	if cur, ok := p.entries[key]; ok && cur == target {
		delete(p.entries, key)
	}
	p.mu.Unlock()
	_ = target.session.Close()
}

func (p *SessionPool) oldestIdleLocked() *poolEntry {
	var oldest *poolEntry
	for _, e := range p.entries {
		if e.inUse {
			continue
		}
		if oldest == nil || e.order < oldest.order {
			oldest = e
		}
	}
	return oldest
}

// Evict closes and removes a specific warm session (e.g. on /reset or /stop).
func (p *SessionPool) Evict(sessionKey string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	e, ok := p.entries[sessionKey]
	if ok {
		e.stale = true
		delete(p.entries, sessionKey)
		p.evictions.Add(1)
	}
	p.mu.Unlock()
	if ok {
		_ = e.session.Close()
	}
}

// EvictPrefix closes and removes all warm sessions whose key starts with prefix
// (e.g. "<chat_id>:" on /off, /init, /dir, or "<chat_id>:<user_id>:" on /reset).
func (p *SessionPool) EvictPrefix(prefix string) int {
	if p == nil || prefix == "" {
		return 0
	}
	var closing []PersistentSession
	p.mu.Lock()
	for k, e := range p.entries {
		if strings.HasPrefix(k, prefix) {
			e.stale = true
			delete(p.entries, k)
			closing = append(closing, e.session)
			p.evictions.Add(1)
		}
	}
	p.mu.Unlock()
	for _, s := range closing {
		_ = s.Close()
	}
	return len(closing)
}

// sessionKeyMatchesUser checks whether sessionKey of shape "<chatID>:<userID>:<agent>"
// has an exact middle userID segment equal to userID, parsing the trailing ":<agent>"
// first so userIDs matching agent names or substrings are never falsely matched.
func sessionKeyMatchesUser(sessionKey, userID string) bool {
	if sessionKey == "" || userID == "" {
		return false
	}
	lastColon := strings.LastIndexByte(sessionKey, ':')
	if lastColon <= 0 || lastColon == len(sessionKey)-1 {
		return false
	}
	head := sessionKey[:lastColon] // "<chatID>:<userID>"
	if strings.ContainsRune(userID, ':') {
		return len(head) > len(userID)+1 && strings.HasSuffix(head, ":"+userID)
	}
	sep := strings.LastIndexByte(head, ':')
	if sep <= 0 {
		return false
	}
	return head[sep+1:] == userID
}

// EvictUserAllChats closes and removes all warm sessions belonging to userID
// across DMs and all group chats by matching the middle userID segment of
// SessionKey "<chatID>:<userID>:<agent>".
func (p *SessionPool) EvictUserAllChats(userID string) int {
	if p == nil || userID == "" {
		return 0
	}
	var closing []PersistentSession
	p.mu.Lock()
	for k, e := range p.entries {
		if sessionKeyMatchesUser(k, userID) {
			e.stale = true
			delete(p.entries, k)
			closing = append(closing, e.session)
			p.evictions.Add(1)
		}
	}
	p.mu.Unlock()
	for _, s := range closing {
		_ = s.Close()
	}
	return len(closing)
}

// EvictAll closes and removes all idle warm sessions and marks currently in-use
// sessions stale so they are closed and removed once their turn completes (e.g. on /reload).
func (p *SessionPool) EvictAll() int {
	if p == nil {
		return 0
	}
	var closing []PersistentSession
	markedStale := 0
	p.mu.Lock()
	p.generation++
	for k, e := range p.entries {
		if e.inUse {
			if !e.stale {
				e.stale = true
				markedStale++
			}
			continue
		}
		delete(p.entries, k)
		closing = append(closing, e.session)
		p.evictions.Add(1)
	}
	p.mu.Unlock()
	for _, s := range closing {
		_ = s.Close()
	}
	return len(closing) + markedStale
}

func (p *SessionPool) reapLoop() {
	interval := p.idleTTL / 3
	if interval < 15*time.Second {
		interval = 15 * time.Second
	}
	if interval > time.Minute {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.reapIdle()
		}
	}
}

func (p *SessionPool) reapIdle() {
	cutoff := time.Now().Add(-p.idleTTL)
	var expired []PersistentSession
	p.mu.Lock()
	for k, e := range p.entries {
		if !e.inUse && (e.stale || e.generation != p.generation || e.lastUsed.Before(cutoff) || !e.session.Alive()) {
			delete(p.entries, k)
			expired = append(expired, e.session)
			p.evictions.Add(1)
		}
	}
	p.mu.Unlock()
	for _, s := range expired {
		_ = s.Close()
	}
	if len(expired) > 0 {
		slog.Debug("reaped idle warm agent sessions", "count", len(expired))
	}
}

func (p *SessionPool) Close() {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		close(p.stopCh)
		var all []PersistentSession
		p.mu.Lock()
		p.closed = true
		for k, e := range p.entries {
			delete(p.entries, k)
			all = append(all, e.session)
		}
		p.mu.Unlock()
		for _, s := range all {
			_ = s.Close()
		}
	})
}
