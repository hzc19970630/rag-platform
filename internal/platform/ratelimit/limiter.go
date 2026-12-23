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

// Allow reports whether the key may make another request in the current window.
// A non-positive limit disables limiting.
func (l *MemoryLimiter) Allow(key string) bool {
	if l == nil || l.limit <= 0 {
		return true
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= l.window {
		l.sweepLocked(now)
		l.lastSweep = now
	}
	state, ok := l.states[key]
	if !ok || now.Sub(state.start) >= l.window {
		l.states[key] = &windowState{start: now, count: 1}
		return true
	}
	if state.count >= l.limit {
		return false
	}
	state.count++
	return true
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
