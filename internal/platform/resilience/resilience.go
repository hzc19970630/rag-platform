// Package resilience owns the guard shared by model adapters: one circuit
// breaker per adapter, a per-tenant concurrency bulkhead, and a bounded retry
// policy for transient provider failures. The queue's retry budget is separate;
// these retries never outlive a single stage attempt.
package resilience

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/circuitbreaker"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
)

const (
	defaultMaxTrackedTenants = 4096
	defaultMaxRetryBackoff   = 30 * time.Second
	tenantIdleEvictTTL       = 5 * time.Minute
)

// ErrCircuitOpen is returned without calling the provider while the breaker is
// open. Callers can degrade (rerank) or fail the request (chat/embedding).
var ErrCircuitOpen = errors.New("model provider circuit is open")

// Config is the shared budget. Zero values fall back to the defaults.
type Config struct {
	FailureThreshold       int
	Cooldown               time.Duration
	MaxConcurrentPerTenant int
	MaxAttempts            int
	BaseBackoff            time.Duration
}

func DefaultConfig() Config {
	return Config{
		FailureThreshold:       5,
		Cooldown:               30 * time.Second,
		MaxConcurrentPerTenant: 4,
		MaxAttempts:            2,
		BaseBackoff:            200 * time.Millisecond,
	}
}

func (c Config) withDefaults() Config {
	defaults := DefaultConfig()
	if c.FailureThreshold <= 0 {
		c.FailureThreshold = defaults.FailureThreshold
	}
	if c.Cooldown <= 0 {
		c.Cooldown = defaults.Cooldown
	}
	if c.MaxConcurrentPerTenant <= 0 {
		c.MaxConcurrentPerTenant = defaults.MaxConcurrentPerTenant
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = defaults.MaxAttempts
	}
	if c.BaseBackoff <= 0 {
		c.BaseBackoff = defaults.BaseBackoff
	}
	return c
}

type tenantSlot struct {
	sem      chan struct{}
	refs     int
	lastUsed time.Time
}

type Guard struct {
	cfg        Config
	breaker    *circuitbreaker.Breaker
	mu         sync.Mutex
	tenants    map[string]*tenantSlot
	maxTenants int
	now        func() time.Time
	sleep      func(context.Context, time.Duration) error
}

func New(cfg Config) *Guard {
	cfg = cfg.withDefaults()
	return &Guard{
		cfg:        cfg,
		breaker:    circuitbreaker.New(circuitbreaker.Config{FailureThreshold: cfg.FailureThreshold, Cooldown: cfg.Cooldown}),
		tenants:    map[string]*tenantSlot{},
		maxTenants: defaultMaxTrackedTenants,
		now:        time.Now,
		sleep:      sleepContext,
	}
}

// Do runs one provider operation under the tenant bulkhead, the breaker and
// the retry policy. Retryable errors are wrapped with Retryable by the adapter.
func (g *Guard) Do(ctx context.Context, fn func(context.Context) error) error {
	return g.DoWithTimeout(ctx, 0, fn)
}

// DoWithTimeout runs one provider operation with a per-attempt timeout created
// inside the guard. When attemptTimeout > 0 and an attempt times out while the
// parent ctx is still alive, the timeout is treated as a retryable transient
// failure and counted against the circuit breaker using the request's
// generation token.
func (g *Guard) DoWithTimeout(ctx context.Context, attemptTimeout time.Duration, fn func(context.Context) error) error {
	// Acquire the per-tenant bulkhead BEFORE claiming a half-open probe slot so
	// one tenant queued on its own bulkhead never pins the global breaker probe.
	release, err := g.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()

	allowed, isProbe, gen := g.breaker.AllowProbeWithToken()
	if !allowed {
		return ErrCircuitOpen
	}
	settled := false
	defer func() {
		if isProbe && !settled {
			g.breaker.ReleaseWithToken(gen)
		}
	}()

	var last error
	for attempt := 1; attempt <= g.cfg.MaxAttempts; attempt++ {
		callCtx := ctx
		var cancel context.CancelFunc
		if attemptTimeout > 0 {
			callCtx, cancel = context.WithTimeout(ctx, attemptTimeout)
		}
		last = fn(callCtx)
		attemptTimedOut := cancel != nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		if cancel != nil {
			cancel()
		}
		if last == nil {
			settled = true
			g.breaker.SuccessWithToken(gen)
			return nil
		}
		if attemptTimedOut && countsAsBreakerFailure(last) && !IsRetryable(last) {
			last = Retryable(last)
		}
		if !IsRetryable(last) || attempt == g.cfg.MaxAttempts || ctx.Err() != nil {
			break
		}
		delay := retryBackoff(g.cfg.BaseBackoff, attempt)
		if err := g.sleep(ctx, delay); err != nil {
			last = err
			break
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		// Caller-supplied cancellation or caller deadline exhaustion must not
		// trip the process-wide circuit breaker for all other callers/tenants.
		if errors.Is(ctxErr, context.Canceled) {
			return ctxErr
		}
		if last == nil || !errors.Is(last, ctxErr) {
			last = ctxErr
		}
		return last
	}
	if !countsAsBreakerFailure(last) {
		return last
	}
	settled = true
	g.breaker.FailureWithToken(gen)
	return last
}

// retryBackoff computes bounded exponential backoff with equal jitter
// ([cap/2, cap]) so synchronized provider failures do not thundering-herd.
func retryBackoff(base time.Duration, attempt int) time.Duration {
	if base <= 0 {
		return 0
	}
	maxDelay := defaultMaxRetryBackoff
	if base > maxDelay {
		maxDelay = base
	}
	shift := attempt - 1
	if shift < 0 {
		shift = 0
	}
	delay := base
	for i := 0; i < shift; i++ {
		if delay >= maxDelay/2 {
			delay = maxDelay
			break
		}
		delay *= 2
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	half := delay / 2
	if half <= 0 {
		return delay
	}
	return half + time.Duration(rand.Int64N(int64(delay-half)+1))
}

// countsAsBreakerFailure reports whether err indicates a provider health
// problem that should count toward tripping the circuit breaker. Deterministic
// client validation/auth/policy errors and caller cancellations do not open
// the breaker; deferred Release() frees any in-flight half-open probe instead.
func countsAsBreakerFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var statusErr *StatusError
	if errors.As(err, &statusErr) {
		if statusErr.StatusCode >= 400 && statusErr.StatusCode < 500 && statusErr.StatusCode != 429 {
			return false
		}
		return true
	}
	if _, ok := apperror.AsValidation(err); ok {
		return false
	}
	if errors.Is(err, apperror.ErrUnauthenticated) ||
		errors.Is(err, apperror.ErrForbidden) ||
		errors.Is(err, apperror.ErrNotFound) ||
		errors.Is(err, apperror.ErrEgressDenied) ||
		errors.Is(err, apperror.ErrDLPBlocked) {
		return false
	}
	return true
}

func (g *Guard) acquire(ctx context.Context) (func(), error) {
	key, ok := tenantdb.TenantFrom(ctx)
	if !ok {
		key = "_unscoped"
	}
	now := time.Now()
	if g.now != nil {
		now = g.now()
	}
	maxTenants := g.maxTenants
	if maxTenants <= 0 {
		maxTenants = defaultMaxTrackedTenants
	}
	g.mu.Lock()
	slot, exists := g.tenants[key]
	if !exists {
		if len(g.tenants) >= maxTenants {
			g.evictIdleLocked(now, maxTenants)
		}
		slot = &tenantSlot{
			sem: make(chan struct{}, g.cfg.MaxConcurrentPerTenant),
		}
		g.tenants[key] = slot
	}
	slot.refs++
	slot.lastUsed = now
	semaphore := slot.sem
	g.mu.Unlock()

	releaseSlotRef := func() {
		releaseNow := time.Now()
		if g.now != nil {
			releaseNow = g.now()
		}
		g.mu.Lock()
		slot.refs--
		slot.lastUsed = releaseNow
		if slot.refs == 0 && len(g.tenants) > maxTenants && g.tenants[key] == slot {
			delete(g.tenants, key)
		}
		g.mu.Unlock()
	}

	select {
	case semaphore <- struct{}{}:
		return func() {
			<-semaphore
			releaseSlotRef()
		}, nil
	case <-ctx.Done():
		releaseSlotRef()
		return nil, ctx.Err()
	}
}

// evictIdleLocked removes unused tenant bulkhead entries (refs == 0) so
// high-cardinality tenant churn cannot grow g.tenants without bound.
func (g *Guard) evictIdleLocked(now time.Time, maxTenants int) {
	for k, slot := range g.tenants {
		if slot.refs == 0 && now.Sub(slot.lastUsed) >= tenantIdleEvictTTL {
			delete(g.tenants, k)
		}
	}
	if len(g.tenants) < maxTenants {
		return
	}
	target := maxTenants - max(1, maxTenants/4)
	for k, slot := range g.tenants {
		if len(g.tenants) <= target {
			return
		}
		if slot.refs == 0 {
			delete(g.tenants, k)
		}
	}
}

// RetryableError marks a provider failure that is safe to retry (transport,
// 429 or 5xx). Deterministic 4xx and decode errors stay unwrapped.
type RetryableError struct {
	Err error
}

func (e *RetryableError) Error() string { return e.Err.Error() }

func (e *RetryableError) Unwrap() error { return e.Err }

func Retryable(err error) error {
	if err == nil {
		return nil
	}
	return &RetryableError{Err: err}
}

func IsRetryable(err error) bool {
	var target *RetryableError
	return errors.As(err, &target)
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// StatusError preserves the upstream HTTP status code so callers can decide
// whether an error is eligible for model fallback (429 / 5xx) without parsing
// error strings.
type StatusError struct {
	StatusCode int
	Message    string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("model provider returned %d: %s", e.StatusCode, e.Message)
}

// ProviderStatusError classifies an HTTP status for the adapters without
// leaking the provider response body into the retry decision.
func ProviderStatusError(status int, message string) error {
	err := &StatusError{StatusCode: status, Message: message}
	if status == 429 || status >= 500 {
		return Retryable(err)
	}
	return err
}

// FallbackReason reports whether a provider failure that occurred BEFORE any
// answer content bytes or tool-call events were emitted is eligible to switch
// to the next ordered fallback model, returning a low-cardinality reason label.
func FallbackReason(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	if errors.Is(err, context.Canceled) {
		return "", false
	}
	if errors.Is(err, ErrCircuitOpen) {
		return "circuit_open", true
	}
	var statusErr *StatusError
	if errors.As(err, &statusErr) {
		if statusErr.StatusCode == 429 {
			return "http_429", true
		}
		if statusErr.StatusCode >= 500 && statusErr.StatusCode < 600 {
			return fmt.Sprintf("http_%d", statusErr.StatusCode), true
		}
		return "", false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", true
	}
	if IsRetryable(err) {
		return "transport_error", true
	}
	return "", false
}
