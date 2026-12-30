// Package ratelimit implements fixed-window per-key rate limiting with
// either an in-process memory backend or a shared Redis backend.
package ratelimit

import (
	"sync"
	"time"
)

// Limiter enforces per-key request budgets across middleware callers.
type Limiter interface {
	Allow(key string) bool
	AllowWithLimit(key string, limit int) (bool, time.Duration)
	RetryAfter() time.Duration
}

const defaultMaxMemoryLimiterEntries = 65536

// MemoryLimiter is an in-process fixed-window limiter.
type MemoryLimiter struct {
	mu         sync.Mutex
	limit      int
	window     time.Duration
	now        func() time.Time
	states     map[string]*windowState
	maxEntries int
	// lastSweep bounds the sweep cost: expired windows are dropped at most once
	// per window, on the first request after the previous sweep.
	lastSweep time.Time
}

type windowState struct {
	start time.Time
	count int
	limit int
}

// New constructs an in-process fixed-window limiter. A non-positive limit
// disables limiting.
func New(limit int) *MemoryLimiter {
	return &MemoryLimiter{
		limit:      limit,
		window:     time.Minute,
		now:        time.Now,
		states:     map[string]*windowState{},
		maxEntries: defaultMaxMemoryLimiterEntries,
	}
}

// Allow reports whether the key may make another request in the current window
// using the limiter's default budget. A non-positive limit disables limiting.
func (l *MemoryLimiter) Allow(key string) bool {
	if l == nil {
		return true
	}
	allowed, _ := l.AllowWithLimit(key, l.limit)
	return allowed
}

// AllowWithLimit enforces an explicit fixed-window limit for key and returns
// whether the request is permitted along with the retry-after duration when
// throttled. A non-positive limit disables limiting.
func (l *MemoryLimiter) AllowWithLimit(key string, limit int) (bool, time.Duration) {
	if l == nil || limit <= 0 {
		return true, 0
	}
	window := l.window
	if window <= 0 {
		window = time.Minute
	}
	nowFn := l.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.states == nil {
		l.states = map[string]*windowState{}
	}
	if l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= window {
		l.sweepLocked(now, window)
		l.lastSweep = now
	}
	state, ok := l.states[key]
	if !ok {
		l.evictIfFullLocked(now, window)
		l.states[key] = &windowState{start: now, count: 1, limit: limit}
		return true, 0
	}
	if now.Sub(state.start) >= window {
		state.start = now
		state.count = 1
		state.limit = limit
		return true, 0
	}
	state.limit = limit
	if state.count >= limit {
		return false, windowRemaining(now, state.start, window)
	}
	state.count++
	return true, 0
}

func windowRemaining(now, start time.Time, window time.Duration) time.Duration {
	remaining := start.Add(window).Sub(now)
	if remaining < time.Second {
		return time.Second
	}
	return remaining
}

// RetryAfter reports how long the caller should wait before the window resets.
func (l *MemoryLimiter) RetryAfter() time.Duration {
	if l == nil {
		return 0
	}
	return l.window
}

// sweepLocked drops expired windows so a long-lived process does not retain one
// entry per tenant forever. Allow calls it at most once per window, so the cost
// is amortized and the limiter needs no background goroutine to stop.
func (l *MemoryLimiter) sweepLocked(now time.Time, window time.Duration) {
	for key, state := range l.states {
		if now.Sub(state.start) >= window {
			delete(l.states, key)
		}
	}
}

// evictIfFullLocked bounds MemoryLimiter.states to prevent unbounded map growth
// under random-IP floods. It sweeps expired windows first, then evicts
// non-throttled single-hit entries, then non-throttled entries using each
// entry's own limit (count < state.limit), and only evicts throttled abusers as
// a last resort so high-limit callers cannot evict throttled low-limit abusers.
func (l *MemoryLimiter) evictIfFullLocked(now time.Time, window time.Duration) {
	maxEntries := l.maxEntries
	if maxEntries <= 0 {
		maxEntries = defaultMaxMemoryLimiterEntries
	}
	if len(l.states) < maxEntries {
		return
	}
	l.sweepLocked(now, window)
	l.lastSweep = now
	if len(l.states) < maxEntries {
		return
	}
	target := maxEntries - max(1, maxEntries/10)
	for key, state := range l.states {
		if len(l.states) <= target {
			return
		}
		if state.count <= 1 && state.count < state.limit {
			delete(l.states, key)
		}
	}
	for key, state := range l.states {
		if len(l.states) <= target {
			return
		}
		if state.count < state.limit {
			delete(l.states, key)
		}
	}
	for key := range l.states {
		if len(l.states) <= target {
			return
		}
		delete(l.states, key)
	}
}
