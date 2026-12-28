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

// MemoryLimiter is an in-process fixed-window limiter.
type MemoryLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	now    func() time.Time
	states map[string]*windowState
	// lastSweep bounds the sweep cost: expired windows are dropped at most once
	// per window, on the first request after the previous sweep.
	lastSweep time.Time
}

type windowState struct {
	start time.Time
	count int
}

// New constructs an in-process fixed-window limiter. A non-positive limit
// disables limiting.
func New(limit int) *MemoryLimiter {
	return &MemoryLimiter{limit: limit, window: time.Minute, now: time.Now, states: map[string]*windowState{}}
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
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= window {
		l.sweepLocked(now)
		l.lastSweep = now
	}
	state, ok := l.states[key]
	if !ok || now.Sub(state.start) >= window {
		l.states[key] = &windowState{start: now, count: 1}
		return true, 0
	}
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
func (l *MemoryLimiter) sweepLocked(now time.Time) {
	for key, state := range l.states {
		if now.Sub(state.start) >= l.window {
			delete(l.states, key)
		}
	}
}
