package wecom

import (
	"context"
	"errors"
	"sync"
	"time"
)

// OutboundPacer paces outgoing WeCom frames per recipient chat so concurrent
// users in one group stay within WeCom's 20/min and 900/hour limits.
type OutboundPacer struct {
	mu      sync.Mutex
	perMin  int
	perHour int
	minHits map[string][]time.Time
	hrHits  map[string][]time.Time
}

func NewOutboundPacer(perMin, perHour int) *OutboundPacer {
	if perMin <= 0 {
		perMin = 20
	}
	if perHour <= 0 {
		perHour = 900
	}
	return &OutboundPacer{
		perMin:  perMin,
		perHour: perHour,
		minHits: make(map[string][]time.Time),
		hrHits:  make(map[string][]time.Time),
	}
}

func (p *OutboundPacer) Wait(ctx context.Context, target string) error {
	if p == nil || target == "" {
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		wait := p.reserveOrDelay(target, time.Now(), false)
		if wait <= 0 {
			return nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

var errThrottled = errors.New("wecom: progress skipped to preserve final delivery capacity")

func (p *OutboundPacer) TryProgress(chat string) bool {
	return p == nil || chat == "" || p.reserveOrDelay(chat, time.Now(), true) == 0
}
func (p *OutboundPacer) reserveOrDelay(target string, now time.Time, progress bool) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()

	minCut := now.Add(-time.Minute)
	hrCut := now.Add(-time.Hour)

	m := pruneTimes(p.minHits[target], minCut)
	h := pruneTimes(p.hrHits[target], hrCut)

	if progress && (len(m) >= max(1, p.perMin*3/4) || len(h) >= max(1, p.perHour*3/4)) {
		return time.Second
	}
	var wait time.Duration
	if len(m) >= p.perMin {
		if d := m[0].Add(time.Minute).Sub(now) + 25*time.Millisecond; d > wait {
			wait = d
		}
	}
	if len(h) >= p.perHour {
		if d := h[0].Add(time.Hour).Sub(now) + 25*time.Millisecond; d > wait {
			wait = d
		}
	}
	if wait > 0 {
		p.minHits[target] = m
		p.hrHits[target] = h
		return wait
	}
	p.minHits[target] = append(m, now)
	p.hrHits[target] = append(h, now)
	return 0
}

func pruneTimes(ts []time.Time, cutoff time.Time) []time.Time {
	idx := 0
	for idx < len(ts) && ts[idx].Before(cutoff) {
		idx++
	}
	if idx == 0 {
		return ts
	}
	if idx >= len(ts) {
		return ts[:0]
	}
	copy(ts, ts[idx:])
	return ts[:len(ts)-idx]
}
