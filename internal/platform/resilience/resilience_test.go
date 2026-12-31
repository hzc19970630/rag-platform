package resilience

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/circuitbreaker"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
)

func TestGuardRetriesRetryableAndStopsOnSuccess(t *testing.T) {
	guard := New(Config{MaxAttempts: 3})
	guard.sleep = func(context.Context, time.Duration) error { return nil }
	var calls int
	err := guard.Do(context.Background(), func(context.Context) error {
		calls++
		if calls < 3 {
			return Retryable(errors.New("transient"))
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("retry = %v after %d calls, want success after 3", err, calls)
	}
}

func TestGuardDoesNotRetryDeterministicFailure(t *testing.T) {
	guard := New(Config{MaxAttempts: 3})
	guard.sleep = func(context.Context, time.Duration) error { return nil }
	var calls int
	err := guard.Do(context.Background(), func(context.Context) error {
		calls++
		return errors.New("bad request")
	})
	if err == nil || calls != 1 {
		t.Fatalf("deterministic failure = %v after %d calls, want one", err, calls)
	}
}

func TestGuardOpensCircuitAfterThreshold(t *testing.T) {
	guard := New(Config{FailureThreshold: 2, MaxAttempts: 1})
	guard.sleep = func(context.Context, time.Duration) error { return nil }
	for i := 0; i < 2; i++ {
		if err := guard.Do(context.Background(), func(context.Context) error {
			return errors.New("provider down")
		}); err == nil {
			t.Fatal("expected provider failure")
		}
	}
	var calls int32
	err := guard.Do(context.Background(), func(context.Context) error {
		atomic.AddInt32(&calls, 1)
		return nil
	})
	if !errors.Is(err, ErrCircuitOpen) || calls != 0 {
		t.Fatalf("open circuit = %v, calls=%d", err, calls)
	}
}

func TestGuardBulkheadIsPerTenant(t *testing.T) {
	guard := New(Config{MaxConcurrentPerTenant: 1})
	ctxA := tenantdb.WithTenant(context.Background(), "tenant-a")
	releaseA, err := guard.acquire(ctxA)
	if err != nil {
		t.Fatalf("acquire tenant-a: %v", err)
	}
	blockedCtx, cancel := context.WithTimeout(ctxA, 20*time.Millisecond)
	defer cancel()
	if _, err := guard.acquire(blockedCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second tenant-a acquire = %v, want deadline", err)
	}
	ctxB := tenantdb.WithTenant(context.Background(), "tenant-b")
	releaseB, err := guard.acquire(ctxB)
	if err != nil {
		t.Fatalf("tenant-b must not be blocked by tenant-a: %v", err)
	}
	releaseB()
	releaseA()
}

func TestFallbackReasonClassification(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantOK   bool
		wantCode string
	}{
		{"nil", nil, false, ""},
		{"429", ProviderStatusError(429, "too many"), true, "http_429"},
		{"500", ProviderStatusError(500, "ise"), true, "http_500"},
		{"503", ProviderStatusError(503, "unavail"), true, "http_503"},
		{"circuit_open", ErrCircuitOpen, true, "circuit_open"},
		{"transport", Retryable(errors.New("eof")), true, "transport_error"},
		{"timeout", context.DeadlineExceeded, true, "timeout"},
		{"400", ProviderStatusError(400, "bad req"), false, ""},
		{"401", ProviderStatusError(401, "unauth"), false, ""},
		{"canceled", context.Canceled, false, ""},
		{"plain", errors.New("decode error"), false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, ok := FallbackReason(tc.err)
			if ok != tc.wantOK || reason != tc.wantCode {
				t.Fatalf("FallbackReason(%v) = (%q, %v), want (%q, %v)", tc.err, reason, ok, tc.wantCode, tc.wantOK)
			}
		})
	}
}

func newGuardWithFakeClock(cfg Config, now func() time.Time) *Guard {
	g := New(cfg)
	g.breaker = circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: g.cfg.FailureThreshold,
		Cooldown:         g.cfg.Cooldown,
		Now:              now,
	})
	g.sleep = func(context.Context, time.Duration) error { return nil }
	return g
}

func TestGuardHalfOpenProbeReleasePreventsPermanentLockout(t *testing.T) {
	t.Run("bulkhead timeout during half-open probe", func(t *testing.T) {
		current := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
		guard := newGuardWithFakeClock(Config{
			FailureThreshold:       1,
			Cooldown:               10 * time.Second,
			MaxConcurrentPerTenant: 1,
			MaxAttempts:            1,
		}, func() time.Time { return current })

		// Trip the breaker open.
		_ = guard.Do(context.Background(), func(context.Context) error {
			return ProviderStatusError(503, "unavailable")
		})
		// Advance past cooldown so the next call enters half-open probe.
		current = current.Add(15 * time.Second)

		// Saturate tenant-a bulkhead so acquire() fails with DeadlineExceeded during probe.
		ctxA := tenantdb.WithTenant(context.Background(), "tenant-a")
		releaseA, err := guard.acquire(ctxA)
		if err != nil {
			t.Fatalf("acquire tenant-a: %v", err)
		}
		timeoutCtx, cancel := context.WithTimeout(ctxA, 10*time.Millisecond)
		defer cancel()
		err = guard.Do(timeoutCtx, func(context.Context) error { return nil })
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("probe bulkhead timeout = %v, want DeadlineExceeded", err)
		}
		releaseA()

		// Breaker must have released the half-open probe slot so the next call succeeds and closes it.
		if err := guard.Do(ctxA, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("breaker permanently locked out after probe bulkhead timeout: %v", err)
		}
	})

	t.Run("context canceled during half-open probe", func(t *testing.T) {
		current := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
		guard := newGuardWithFakeClock(Config{
			FailureThreshold: 1,
			Cooldown:         10 * time.Second,
			MaxAttempts:      2,
		}, func() time.Time { return current })

		_ = guard.Do(context.Background(), func(context.Context) error {
			return ProviderStatusError(500, "down")
		})
		current = current.Add(15 * time.Second)

		ctx, cancel := context.WithCancel(context.Background())
		err := guard.Do(ctx, func(context.Context) error {
			cancel()
			return Retryable(errors.New("aborted"))
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled probe = %v, want context.Canceled", err)
		}

		if err := guard.Do(context.Background(), func(context.Context) error { return nil }); err != nil {
			t.Fatalf("breaker permanently locked out after probe cancellation: %v", err)
		}
	})

	t.Run("panic during half-open probe", func(t *testing.T) {
		current := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
		guard := newGuardWithFakeClock(Config{
			FailureThreshold: 1,
			Cooldown:         10 * time.Second,
			MaxAttempts:      1,
		}, func() time.Time { return current })

		_ = guard.Do(context.Background(), func(context.Context) error {
			return ProviderStatusError(502, "bad gateway")
		})
		current = current.Add(15 * time.Second)

		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = guard.Do(context.Background(), func(context.Context) error {
				panic("adapter bug")
			})
		}()
		if !panicked {
			t.Fatal("expected panic to propagate")
		}

		if err := guard.Do(context.Background(), func(context.Context) error { return nil }); err != nil {
			t.Fatalf("breaker permanently locked out after probe panic: %v", err)
		}
	})
}

func TestGuardDoesNotTripCircuitOnClientValidationOrAuthErrors(t *testing.T) {
	guard := New(Config{FailureThreshold: 2, MaxAttempts: 1})
	guard.sleep = func(context.Context, time.Duration) error { return nil }

	clientErrors := []error{
		ProviderStatusError(400, "invalid prompt"),
		ProviderStatusError(401, "invalid api key"),
		ProviderStatusError(403, "forbidden"),
		ProviderStatusError(404, "model not found"),
		ProviderStatusError(422, "unprocessable"),
		apperror.Invalidf("bad input"),
		apperror.ErrForbidden,
		apperror.ErrEgressDenied,
	}
	for _, clientErr := range clientErrors {
		err := guard.Do(context.Background(), func(context.Context) error { return clientErr })
		if !errors.Is(err, clientErr) {
			t.Fatalf("Do(%v) = %v, want original error", clientErr, err)
		}
	}

	// Circuit must still be closed after repeated deterministic client errors.
	if err := guard.Do(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("client errors must not open circuit breaker, got: %v", err)
	}

	// 429 and 5xx still trip the breaker as expected.
	_ = guard.Do(context.Background(), func(context.Context) error { return ProviderStatusError(429, "rate limit") })
	_ = guard.Do(context.Background(), func(context.Context) error { return ProviderStatusError(503, "down") })
	if err := guard.Do(context.Background(), func(context.Context) error { return nil }); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen after 429 + 503, got %v", err)
	}
}

func TestStaleClosedCallCancelDoesNotClearActiveHalfOpenProbe(t *testing.T) {
	var clockNano atomic.Int64
	baseTime := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	clockNano.Store(baseTime.UnixNano())
	guard := newGuardWithFakeClock(Config{
		FailureThreshold: 1,
		Cooldown:         10 * time.Second,
		MaxAttempts:      1,
	}, func() time.Time { return time.Unix(0, clockNano.Load()) })

	// Goroutine A enters while the breaker is CLOSED (not a half-open probe).
	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	doneA := make(chan error, 1)
	ctxA, cancelA := context.WithCancel(context.Background())
	go func() {
		doneA <- guard.Do(ctxA, func(context.Context) error {
			close(startedA)
			<-releaseA
			return ctxA.Err()
		})
	}()
	<-startedA

	// Another call trips the breaker open, and cooldown elapses.
	_ = guard.Do(context.Background(), func(context.Context) error {
		return ProviderStatusError(503, "down")
	})
	clockNano.Store(baseTime.Add(15 * time.Second).UnixNano())

	// Goroutine C acquires the exclusive half-open probe slot.
	startedC := make(chan struct{})
	releaseC := make(chan struct{})
	doneC := make(chan error, 1)
	go func() {
		doneC <- guard.Do(context.Background(), func(context.Context) error {
			close(startedC)
			<-releaseC
			return nil
		})
	}()
	<-startedC

	// Goroutine A now cancels and exits. Because A was NOT the half-open probe,
	// it must NOT clear C's exclusive probe lock.
	cancelA()
	close(releaseA)
	if err := <-doneA; !errors.Is(err, context.Canceled) {
		t.Fatalf("stale closed call = %v, want context.Canceled", err)
	}

	// Goroutine D must still see ErrCircuitOpen while C is probing.
	if err := guard.Do(context.Background(), func(context.Context) error { return nil }); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("concurrent call during active half-open probe = %v, want ErrCircuitOpen", err)
	}

	close(releaseC)
	if err := <-doneC; err != nil {
		t.Fatalf("half-open probe C failed: %v", err)
	}
}

func TestGuardDeadlineExceededTripsBreakerWhileCanceledDoesNot(t *testing.T) {
	t.Run("upstream deadline exceeded trips circuit breaker when caller ctx is alive", func(t *testing.T) {
		guard := New(Config{FailureThreshold: 2, Cooldown: time.Minute, MaxAttempts: 1})
		for i := 0; i < 2; i++ {
			err := guard.Do(context.Background(), func(context.Context) error {
				return context.DeadlineExceeded
			})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("attempt %d err = %v, want context.DeadlineExceeded", i+1, err)
			}
		}
		var calls int32
		err := guard.Do(context.Background(), func(context.Context) error {
			atomic.AddInt32(&calls, 1)
			return nil
		})
		if !errors.Is(err, ErrCircuitOpen) || calls != 0 {
			t.Fatalf("expected breaker to open after upstream timeouts, got err=%v calls=%d", err, calls)
		}
	})

	t.Run("caller supplied deadline exceeded does not trip process-wide breaker", func(t *testing.T) {
		guard := New(Config{FailureThreshold: 2, Cooldown: time.Minute, MaxAttempts: 1})
		for i := 0; i < 4; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
			err := guard.Do(ctx, func(callCtx context.Context) error {
				<-callCtx.Done()
				return callCtx.Err()
			})
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("attempt %d err = %v, want context.DeadlineExceeded", i+1, err)
			}
		}
		if err := guard.Do(context.Background(), func(context.Context) error { return nil }); err != nil {
			t.Fatalf("caller deadline expiry must not open circuit breaker for other callers, got %v", err)
		}
	})

	t.Run("context canceled does not trip circuit breaker", func(t *testing.T) {
		guard := New(Config{FailureThreshold: 2, Cooldown: time.Minute, MaxAttempts: 1})
		for i := 0; i < 4; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			err := guard.Do(ctx, func(callCtx context.Context) error {
				cancel()
				return callCtx.Err()
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("attempt %d err = %v, want context.Canceled", i+1, err)
			}
		}
		if err := guard.Do(context.Background(), func(context.Context) error { return nil }); err != nil {
			t.Fatalf("canceled requests must not open circuit breaker, got %v", err)
		}
	})
}

func TestGuardBulkheadWaitDoesNotPinHalfOpenProbeSlot(t *testing.T) {
	var clockNano atomic.Int64
	baseTime := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	clockNano.Store(baseTime.UnixNano())
	guard := newGuardWithFakeClock(Config{
		FailureThreshold:       1,
		Cooldown:               10 * time.Second,
		MaxConcurrentPerTenant: 1,
		MaxAttempts:            1,
	}, func() time.Time { return time.Unix(0, clockNano.Load()) })

	// Open the breaker and advance past cooldown so it enters half-open state.
	_ = guard.Do(context.Background(), func(context.Context) error {
		return ProviderStatusError(503, "down")
	})
	clockNano.Store(baseTime.Add(15 * time.Second).UnixNano())

	// Saturate tenant-a's bulkhead and launch a queued call on tenant-a.
	ctxA := tenantdb.WithTenant(context.Background(), "tenant-a")
	releaseA, err := guard.acquire(ctxA)
	if err != nil {
		t.Fatalf("acquire tenant-a: %v", err)
	}
	queuedCtxA, cancelA := context.WithCancel(ctxA)
	doneA := make(chan error, 1)
	go func() {
		doneA <- guard.Do(queuedCtxA, func(context.Context) error { return nil })
	}()
	// Give goroutine A time to enter acquire() and block on tenant-a's bulkhead.
	time.Sleep(25 * time.Millisecond)

	// While tenant-a is blocked on its bulkhead, tenant-b must NOT see ErrCircuitOpen:
	// tenant-a must not have pinned the global half-open probe slot before acquiring its bulkhead.
	ctxB := tenantdb.WithTenant(context.Background(), "tenant-b")
	if err := guard.Do(ctxB, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("tenant-b blocked by tenant-a pinning half-open probe: %v", err)
	}
	cancelA()
	releaseA()
	<-doneA
}

func TestRetryBackoffAppliesBoundedJitterWithoutOverflow(t *testing.T) {
	base := 100 * time.Millisecond
	seen := make(map[time.Duration]bool)
	for i := 0; i < 64; i++ {
		d := retryBackoff(base, 2) // nominal 200ms -> equal jitter [100ms, 200ms]
		if d < 100*time.Millisecond || d > 200*time.Millisecond {
			t.Fatalf("retryBackoff(%s, 2) = %s, want [100ms, 200ms]", base, d)
		}
		seen[d] = true
	}
	if len(seen) < 2 {
		t.Fatalf("expected jittered delays to vary, saw only %v", seen)
	}
	// Huge attempt count must remain positive and bounded by defaultMaxRetryBackoff.
	capped := retryBackoff(base, 100)
	if capped < defaultMaxRetryBackoff/2 || capped > defaultMaxRetryBackoff {
		t.Fatalf("retryBackoff(%s, 100) = %s, want [%s, %s]", base, capped, defaultMaxRetryBackoff/2, defaultMaxRetryBackoff)
	}
}

func TestGuardEvictsIdleTenantsAndKeepsActiveBulkheads(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	guard := New(Config{MaxConcurrentPerTenant: 1})
	guard.maxTenants = 4
	guard.now = func() time.Time { return now }

	// Hold one active slot on tenant-active; it must never be evicted while held.
	activeCtx := tenantdb.WithTenant(context.Background(), "tenant-active")
	releaseActive, err := guard.acquire(activeCtx)
	if err != nil {
		t.Fatalf("acquire tenant-active: %v", err)
	}
	defer releaseActive()

	for i := 0; i < 20; i++ {
		now = now.Add(time.Second)
		ctx := tenantdb.WithTenant(context.Background(), "tenant-churn-"+time.Duration(i).String())
		rel, err := guard.acquire(ctx)
		if err != nil {
			t.Fatalf("acquire churn %d: %v", i, err)
		}
		rel()
	}

	guard.mu.Lock()
	count := len(guard.tenants)
	_, activePresent := guard.tenants["tenant-active"]
	guard.mu.Unlock()
	if count > guard.maxTenants {
		t.Fatalf("tracked tenants = %d, want <= %d", count, guard.maxTenants)
	}
	if !activePresent {
		t.Fatal("active tenant bulkhead must not be evicted while in use")
	}

	// Verify tenant-active bulkhead still blocks concurrent acquisition.
	blockedCtx, cancel := context.WithTimeout(activeCtx, 15*time.Millisecond)
	defer cancel()
	if _, err := guard.acquire(blockedCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second acquire on active tenant = %v, want DeadlineExceeded", err)
	}
}

func TestGuardDoWithTimeoutTripsBreakerAndRetries(t *testing.T) {
	guard := New(Config{
		FailureThreshold: 2,
		Cooldown:         time.Minute,
		MaxAttempts:      2,
		BaseBackoff:      time.Millisecond,
	})
	guard.sleep = func(context.Context, time.Duration) error { return nil }

	var attempts atomic.Int32
	for call := 0; call < 2; call++ {
		err := guard.DoWithTimeout(context.Background(), 20*time.Millisecond, func(callCtx context.Context) error {
			attempts.Add(1)
			<-callCtx.Done()
			return callCtx.Err()
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("call %d err = %v, want DeadlineExceeded", call+1, err)
		}
	}
	if got := attempts.Load(); got != 4 {
		t.Fatalf("expected 4 total attempts (2 calls x 2 retries), got %d", got)
	}

	// Third call must be rejected immediately because hung attempt timeouts tripped the breaker.
	err := guard.DoWithTimeout(context.Background(), 20*time.Millisecond, func(context.Context) error {
		attempts.Add(1)
		return nil
	})
	if !errors.Is(err, ErrCircuitOpen) || attempts.Load() != 4 {
		t.Fatalf("expected ErrCircuitOpen with 0 extra calls, got err=%v attempts=%d", err, attempts.Load())
	}

	// Attempt 1 timeout followed by attempt 2 success succeeds cleanly.
	guard2 := New(Config{FailureThreshold: 2, MaxAttempts: 2, BaseBackoff: time.Millisecond})
	guard2.sleep = func(context.Context, time.Duration) error { return nil }
	var n atomic.Int32
	err = guard2.DoWithTimeout(context.Background(), 25*time.Millisecond, func(callCtx context.Context) error {
		if n.Add(1) == 1 {
			<-callCtx.Done()
			return callCtx.Err()
		}
		return nil
	})
	if err != nil || n.Load() != 2 {
		t.Fatalf("retry after attempt timeout = %v (attempts=%d), want nil after 2", err, n.Load())
	}
}

func TestGuardHalfOpenStalePreOpenVerdictsDoNotCorruptBreaker(t *testing.T) {
	var clockNano atomic.Int64
	baseTime := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	clockNano.Store(baseTime.UnixNano())
	guard := newGuardWithFakeClock(Config{
		FailureThreshold:       1,
		Cooldown:               10 * time.Second,
		MaxConcurrentPerTenant: 8,
		MaxAttempts:            1,
	}, func() time.Time { return time.Unix(0, clockNano.Load()) })

	// Two slow calls enter while breaker is CLOSED (gen 0).
	started1, release1, done1 := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	started2, release2, done2 := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done1 <- guard.Do(context.Background(), func(context.Context) error {
			close(started1)
			<-release1
			return nil // stale success
		})
	}()
	go func() {
		done2 <- guard.Do(context.Background(), func(context.Context) error {
			close(started2)
			<-release2
			return ProviderStatusError(503, "stale failure")
		})
	}()
	<-started1
	<-started2

	// Trip the breaker open and advance past cooldown.
	_ = guard.Do(context.Background(), func(context.Context) error {
		return ProviderStatusError(503, "down")
	})
	clockNano.Store(baseTime.Add(15 * time.Second).UnixNano())

	// Probe C acquires the exclusive half-open slot.
	startedC, releaseC, doneC := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		doneC <- guard.Do(context.Background(), func(context.Context) error {
			close(startedC)
			<-releaseC
			return nil
		})
	}()
	<-startedC

	// Both stale pre-open calls finish (one success, one failure) during C's half-open probe.
	close(release1)
	close(release2)
	if err := <-done1; err != nil {
		t.Fatalf("stale call 1 err = %v", err)
	}
	if err := <-done2; err == nil {
		t.Fatal("stale call 2 expected 503 error")
	}

	// Breaker must STILL be half-open with probe C active (not closed by call 1, not reopened by call 2).
	if err := guard.Do(context.Background(), func(context.Context) error { return nil }); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen while probe C is in flight, got %v", err)
	}

	// Probe C succeeds -> breaker closes.
	close(releaseC)
	if err := <-doneC; err != nil {
		t.Fatalf("probe C err = %v", err)
	}
	if err := guard.Do(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("breaker must be closed after probe C succeeded, got %v", err)
	}
}
