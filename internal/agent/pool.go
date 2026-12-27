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
	mu          sync.Mutex
	maxSessions int
	idleTTL     time.Duration
	closed      bool
	reapStarted bool
	generation  uint64
	sequence    uint64
	entries     map[string]*poolEntry
	unpooled    map[*poolEntry]struct{} // active cold-started entries not yet in entries (still tracked for eviction/close)

	hits      atomic.Int64
	misses    atomic.Int64
	evictions atomic.Int64

	reapWakeCh chan struct{}
	stopCh     chan struct{}
	stopOnce   sync.Once
}

func normalizePoolOptions(opts PoolOptions) PoolOptions {
	if opts.MaxSessions < 0 {
		opts.MaxSessions = 0
	}
	if opts.IdleTTL <= 0 {
		opts.IdleTTL = 10 * time.Minute
	}
	return opts
}

func NewSessionPool(opts PoolOptions) *SessionPool {
	opts = normalizePoolOptions(opts)
	p := &SessionPool{
		maxSessions: opts.MaxSessions,
		idleTTL:     opts.IdleTTL,
		entries:     make(map[string]*poolEntry),
		unpooled:    make(map[*poolEntry]struct{}),
		reapWakeCh:  make(chan struct{}, 1),
		stopCh:      make(chan struct{}),
	}
	if p.maxSessions > 0 {
		p.reapStarted = true
		go p.reapLoop()
	}
	return p
}

func (p *SessionPool) Enabled() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	enabled := !p.closed && p.maxSessions > 0
	p.mu.Unlock()
	return enabled
}

// UpdateOptions hot-reloads pool capacity and idle TTL without dropping active turns.
// Shrinking capacity evicts oldest idle entries immediately; setting MaxSessions=0
// evicts all idle entries and marks active turns stale so they close on completion.
func (p *SessionPool) UpdateOptions(opts PoolOptions) {
	if p == nil {
		return
	}
	opts = normalizePoolOptions(opts)
	var toClose []PersistentSession
	startReaper := false
	wakeReaper := false

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	ttlChanged := p.idleTTL != opts.IdleTTL
	p.maxSessions = opts.MaxSessions
	p.idleTTL = opts.IdleTTL

	if p.maxSessions == 0 {
		for k, e := range p.entries {
			if e.inUse {
				e.stale = true
				continue
			}
			delete(p.entries, k)
			toClose = append(toClose, e.session)
			p.evictions.Add(1)
		}
		for e := range p.unpooled {
			e.stale = true
		}
	} else {
		for len(p.entries) > p.maxSessions {
			victim := p.oldestIdleLocked()
			if victim == nil {
				break
			}
			delete(p.entries, victim.key)
			toClose = append(toClose, victim.session)
			p.evictions.Add(1)
		}
		if !p.reapStarted {
			p.reapStarted = true
			startReaper = true
		} else if ttlChanged {
			wakeReaper = true
		}
	}
	p.mu.Unlock()

	for _, s := range toClose {
		_ = s.Close()
	}
	if startReaper {
		go p.reapLoop()
	} else if wakeReaper {
		select {
		case p.reapWakeCh <- struct{}{}:
		default:
		}
	}
}

func (p *SessionPool) Stats() PoolStats {
	if p == nil {
		return PoolStats{}
	}
	p.mu.Lock()
	maxSess := p.maxSessions
	cur := len(p.entries)
	inUse := 0
	for _, e := range p.entries {
		if e.inUse {
			inUse++
		}
	}
	p.mu.Unlock()
	return PoolStats{
		Enabled:     maxSess > 0,
		MaxSessions: maxSess,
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
	if p.maxSessions <= 0 {
		p.mu.Unlock()
		return nil, ErrNotSent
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
	if p.maxSessions <= 0 {
		p.mu.Unlock()
		return nil, ErrNotSent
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
		if p.generation != startGen || p.maxSessions <= 0 {
			// EvictAll bumped generation or pool was disabled while OpenSession ran; never pool this session.
			entry.stale = true
		} else if _, exists := p.entries[key]; !exists && len(p.entries) < p.maxSessions {
			p.entries[key] = entry
		} else {
			p.unpooled[entry] = struct{}{}
		}
		p.mu.Unlock()
	}

	res, err := entry.session.SendTurn(ctx, req.UserPrompt, emit)
	if err != nil || !entry.session.Alive() {
		p.removeAndClose(key, entry)
		return res, err
	}

	// Mark idle and keep warm only if still current, non-stale, and pool is open.
	// Cold-started entries that could not enter while all slots were busy get a
	// second chance to enter on return (evicting an LRU idle victim if needed).
	var returnClose []PersistentSession
	p.mu.Lock()
	delete(p.unpooled, entry)
	cur, exists := p.entries[key]
	if !p.closed && !entry.stale && entry.generation == p.generation && p.maxSessions > 0 {
		if exists && cur == entry {
			for len(p.entries) > p.maxSessions {
				victim := p.oldestIdleLocked()
				if victim == nil || victim == entry {
					break
				}
				delete(p.entries, victim.key)
				returnClose = append(returnClose, victim.session)
				p.evictions.Add(1)
			}
			if len(p.entries) <= p.maxSessions {
				p.sequence++
				entry.order = p.sequence
				entry.inUse = false
				entry.lastUsed = time.Now()
			} else {
				delete(p.entries, key)
				returnClose = append(returnClose, entry.session)
				p.evictions.Add(1)
			}
		} else if !exists {
			for len(p.entries) >= p.maxSessions {
				victim := p.oldestIdleLocked()
				if victim == nil {
					break
				}
				delete(p.entries, victim.key)
				returnClose = append(returnClose, victim.session)
				p.evictions.Add(1)
			}
			if len(p.entries) < p.maxSessions {
				p.sequence++
				entry.order = p.sequence
				entry.inUse = false
				entry.lastUsed = time.Now()
				p.entries[key] = entry
			} else {
				returnClose = append(returnClose, entry.session)
			}
		} else {
			returnClose = append(returnClose, entry.session)
		}
	} else {
		removedStale := false
		if exists && cur == entry {
			delete(p.entries, key)
			removedStale = entry.stale || entry.generation != p.generation
		}
		if removedStale {
			p.evictions.Add(1)
		}
		returnClose = append(returnClose, entry.session)
	}
	p.mu.Unlock()
	for _, s := range returnClose {
		_ = s.Close()
	}

	if res != nil {
		res.WarmHit = warmHit
	}
	return res, nil
}

func (p *SessionPool) removeAndClose(key string, target *poolEntry) {
	p.mu.Lock()
	delete(p.unpooled, target)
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
	for u := range p.unpooled {
		if u.key == sessionKey {
			u.stale = true
		}
	}
	p.mu.Unlock()
	if ok {
		_ = e.session.Close()
	}
}

// EvictPrefix closes and removes all warm sessions whose key starts with prefix
// (e.g. "<chat_id>:" on /off, /init, /dir, or "<chat_id>:<user_id>:" on /reset).
func (p *SessionPool) EvictPrefix(prefix string) int {
	return p.evictPrefix(prefix, true)
}

// Retiring a policy closes idle processes. A running job has its own
// authorization lifetime and must not be interrupted by another user's grant.
func (p *SessionPool) evictPrefix(prefix string, interrupt bool) int {
	if p == nil || prefix == "" {
		return 0
	}
	var closing []PersistentSession
	p.mu.Lock()
	for k, e := range p.entries {
		if strings.HasPrefix(k, prefix) {
			e.stale = true
			if e.inUse && !interrupt {
				continue
			}
			delete(p.entries, k)
			closing = append(closing, e.session)
			p.evictions.Add(1)
		}
	}
	for u := range p.unpooled {
		if strings.HasPrefix(u.key, prefix) {
			u.stale = true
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
	for u := range p.unpooled {
		if sessionKeyMatchesUser(u.key, userID) {
			u.stale = true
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
	for u := range p.unpooled {
		if !u.stale {
			u.stale = true
			markedStale++
		}
	}
	p.mu.Unlock()
	for _, s := range closing {
		_ = s.Close()
	}
	return len(closing) + markedStale
}

func reapIntervalForTTL(ttl time.Duration) time.Duration {
	interval := ttl / 3
	if interval < 15*time.Second {
		interval = 15 * time.Second
	}
	if interval > time.Minute {
		interval = time.Minute
	}
	return interval
}

func (p *SessionPool) reapLoop() {
	p.mu.Lock()
	interval := reapIntervalForTTL(p.idleTTL)
	p.mu.Unlock()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-p.reapWakeCh:
			p.mu.Lock()
			nextInterval := reapIntervalForTTL(p.idleTTL)
			p.mu.Unlock()
			if nextInterval != interval {
				interval = nextInterval
				ticker.Reset(interval)
			}
			p.reapIdle()
		case <-ticker.C:
			p.reapIdle()
		}
	}
}

func (p *SessionPool) reapIdle() {
	var expired []PersistentSession
	p.mu.Lock()
	cutoff := time.Now().Add(-p.idleTTL)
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
		for u := range p.unpooled {
			delete(p.unpooled, u)
			all = append(all, u.session)
		}
		p.mu.Unlock()
		for _, s := range all {
			_ = s.Close()
		}
	})
}
