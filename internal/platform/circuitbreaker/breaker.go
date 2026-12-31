// Package circuitbreaker provides a minimal in-process breaker for calls to
// external model providers. Consecutive failures open the breaker; after the
// cooldown a single half-open probe decides whether to close it again. Callers
// keep serving degraded results while the breaker is open.
package circuitbreaker

import (
	"sync"
	"time"
)

const (
	DefaultFailureThreshold = 5
	DefaultCooldown         = 30 * time.Second
)

type Config struct {
	// FailureThreshold is the number of consecutive failures that opens the
	// breaker. Values <= 0 use DefaultFailureThreshold.
	FailureThreshold int
	// Cooldown is how long the breaker stays open before admitting a probe.
	// Values <= 0 use DefaultCooldown.
	Cooldown time.Duration
	// Now is the clock. Nil uses time.Now.
	Now func() time.Time
}

type state int

const (
	stateClosed state = iota
	stateOpen
	stateHalfOpen
)

type Breaker struct {
	mu sync.Mutex

	failureThreshold int
	cooldown         time.Duration
	now              func() time.Time

	state      state
	failures   int
	openedAt   time.Time
	probing    bool
	generation uint64
}

func New(config Config) *Breaker {
	threshold := config.FailureThreshold
	if threshold <= 0 {
		threshold = DefaultFailureThreshold
	}
	cooldown := config.Cooldown
	if cooldown <= 0 {
		cooldown = DefaultCooldown
	}
	now := config.Now
	if now == nil {
		now = time.Now
	}
	return &Breaker{failureThreshold: threshold, cooldown: cooldown, now: now}
}

// AllowProbeWithToken reports whether the caller may make a provider call,
// whether this caller owns the exclusive half-open probe slot, and the
// breaker's current generation token. Callers pass the token to
// SuccessWithToken, FailureWithToken, or ReleaseWithToken so slow pre-open
// requests finishing during half-open cannot corrupt the breaker state.
func (b *Breaker) AllowProbeWithToken() (allowed bool, isProbe bool, gen uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case stateOpen:
		if b.now().Sub(b.openedAt) < b.cooldown {
			return false, false, 0
		}
		b.state = stateHalfOpen
		b.probing = true
		b.generation++
		return true, true, b.generation
	case stateHalfOpen:
		if b.probing {
			return false, false, 0
		}
		b.probing = true
		b.generation++
		return true, true, b.generation
	default:
		return true, false, b.generation
	}
}

// AllowWithToken reports whether the caller may make a provider call and
// returns the generation token to pass back to SuccessWithToken or
// FailureWithToken.
func (b *Breaker) AllowWithToken() (bool, uint64) {
	allowed, _, gen := b.AllowProbeWithToken()
	return allowed, gen
}

// AllowProbe reports whether the caller may make a provider call and whether
// this caller owns the exclusive half-open probe slot. Only callers that
// received isProbe=true should call Release() when exiting without a verdict.
func (b *Breaker) AllowProbe() (allowed bool, isProbe bool) {
	allowed, isProbe, _ = b.AllowProbeWithToken()
	return allowed, isProbe
}

// Allow reports whether the caller may make a provider call. An open breaker
// admits one probe once the cooldown elapsed; a half-open breaker admits
// nothing while that probe is still in flight.
func (b *Breaker) Allow() bool {
	allowed, _, _ := b.AllowProbeWithToken()
	return allowed
}

// SuccessWithToken records a provider success only if gen matches the current
// breaker generation and the breaker is not open. Stale requests from a prior
// generation are ignored so they cannot prematurely close a half-open breaker.
func (b *Breaker) SuccessWithToken(gen uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if gen != b.generation || b.state == stateOpen {
		return
	}
	if b.state == stateHalfOpen {
		b.state = stateClosed
		b.probing = false
		b.generation++
	}
	b.failures = 0
}

// FailureWithToken records a provider failure only if gen matches the current
// breaker generation and the breaker is not open. Stale failures from a prior
// generation are ignored so they cannot re-open a half-open breaker or
// immediately re-trip a freshly closed breaker.
func (b *Breaker) FailureWithToken(gen uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if gen != b.generation || b.state == stateOpen {
		return
	}
	if b.state == stateHalfOpen {
		b.open()
		return
	}
	b.failures++
	if b.failures >= b.failureThreshold {
		b.open()
	}
}

// ReleaseWithToken ends a half-open probe without a verdict only if gen
// matches the current half-open probe generation.
func (b *Breaker) ReleaseWithToken(gen uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if gen != b.generation || b.state != stateHalfOpen {
		return
	}
	b.probing = false
	b.generation++
}

// Success closes the breaker and clears the consecutive failure count.
func (b *Breaker) Success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != stateClosed {
		b.generation++
	}
	b.state = stateClosed
	b.failures = 0
	b.probing = false
}

// Failure records a provider failure. A failed half-open probe reopens the
// breaker and restarts the cooldown.
func (b *Breaker) Failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == stateHalfOpen {
		b.open()
		return
	}
	b.failures++
	if b.failures >= b.failureThreshold {
		b.open()
	}
}

// Release ends a half-open probe without a verdict, for example when the
// caller's context was canceled. The next request may probe again immediately.
func (b *Breaker) Release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == stateHalfOpen && b.probing {
		b.probing = false
		b.generation++
		return
	}
	b.probing = false
}

func (b *Breaker) open() {
	b.state = stateOpen
	b.openedAt = b.now()
	b.failures = 0
	b.probing = false
	b.generation++
}
