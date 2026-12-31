package circuitbreaker

import (
	"testing"
	"time"
)

type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) Advance(duration time.Duration) { c.now = c.now.Add(duration) }

func newTestBreaker(threshold int, cooldown time.Duration) (*Breaker, *fakeClock) {
	clock := &fakeClock{now: time.Unix(1700000000, 0)}
	return New(Config{FailureThreshold: threshold, Cooldown: cooldown, Now: clock.Now}), clock
}

func TestNewAppliesDefaults(t *testing.T) {
	breaker := New(Config{})
	if breaker.failureThreshold != DefaultFailureThreshold {
		t.Fatalf("failure threshold = %d, want %d", breaker.failureThreshold, DefaultFailureThreshold)
	}
	if breaker.cooldown != DefaultCooldown {
		t.Fatalf("cooldown = %v, want %v", breaker.cooldown, DefaultCooldown)
	}
}

func TestBreakerOpensAfterConsecutiveFailures(t *testing.T) {
	breaker, clock := newTestBreaker(3, 30*time.Second)
	for i := 0; i < 3; i++ {
		if !breaker.Allow() {
			t.Fatalf("call %d must be allowed while closed", i+1)
		}
		breaker.Failure()
	}
	if breaker.Allow() {
		t.Fatalf("an open breaker must reject calls before the cooldown")
	}
	clock.Advance(30 * time.Second)
	if !breaker.Allow() {
		t.Fatalf("the cooldown must admit a half-open probe")
	}
	if breaker.Allow() {
		t.Fatalf("a half-open probe must be exclusive")
	}
}

func TestBreakerHalfOpenSuccessCloses(t *testing.T) {
	breaker, clock := newTestBreaker(2, time.Minute)
	breaker.Failure()
	breaker.Failure()
	clock.Advance(time.Minute)
	if !breaker.Allow() {
		t.Fatalf("expected a probe after the cooldown")
	}
	breaker.Success()
	if !breaker.Allow() {
		t.Fatalf("a successful probe must close the breaker")
	}
	// The consecutive failure count must reset with the close: one failure on a
	// two-failure threshold stays closed.
	breaker.Failure()
	if !breaker.Allow() {
		t.Fatalf("closed breaker must stay closed below the threshold")
	}
}

func TestBreakerHalfOpenFailureRestartsCooldown(t *testing.T) {
	breaker, clock := newTestBreaker(1, time.Minute)
	breaker.Failure()
	clock.Advance(2 * time.Minute)
	if !breaker.Allow() {
		t.Fatalf("expected a probe after the cooldown")
	}
	breaker.Failure()
	if breaker.Allow() {
		t.Fatalf("a failed probe must reopen the breaker")
	}
	clock.Advance(time.Minute - time.Nanosecond)
	if breaker.Allow() {
		t.Fatalf("a failed probe must restart the cooldown")
	}
	clock.Advance(time.Nanosecond)
	if !breaker.Allow() {
		t.Fatalf("the restarted cooldown must admit the next probe")
	}
}

func TestBreakerReleaseAllowsAnotherProbeWithoutCounting(t *testing.T) {
	breaker, clock := newTestBreaker(2, time.Minute)
	breaker.Failure()
	breaker.Failure()
	clock.Advance(time.Minute)
	if !breaker.Allow() {
		t.Fatalf("expected a probe after the cooldown")
	}
	// A canceled probe has no verdict: release it and let the next request try.
	breaker.Release()
	if !breaker.Allow() {
		t.Fatalf("a released probe must admit another probe")
	}
	breaker.Success()
	breaker.Failure()
	if !breaker.Allow() {
		t.Fatalf("release must not leave the breaker open")
	}
}

func TestBreakerAllowProbeDistinguishesClosedFromHalfOpenProbe(t *testing.T) {
	breaker, clock := newTestBreaker(1, time.Minute)
	if allowed, isProbe := breaker.AllowProbe(); !allowed || isProbe {
		t.Fatalf("closed breaker AllowProbe = (%v, %v), want (true, false)", allowed, isProbe)
	}
	breaker.Failure()
	if allowed, isProbe := breaker.AllowProbe(); allowed || isProbe {
		t.Fatalf("open breaker AllowProbe = (%v, %v), want (false, false)", allowed, isProbe)
	}
	clock.Advance(time.Minute)
	if allowed, isProbe := breaker.AllowProbe(); !allowed || !isProbe {
		t.Fatalf("half-open probe AllowProbe = (%v, %v), want (true, true)", allowed, isProbe)
	}
	if allowed, isProbe := breaker.AllowProbe(); allowed || isProbe {
		t.Fatalf("second half-open AllowProbe while probing = (%v, %v), want (false, false)", allowed, isProbe)
	}
}

func TestBreakerGenerationTokenIgnoresStalePreOpenVerdicts(t *testing.T) {
	breaker, clock := newTestBreaker(1, time.Minute)

	// Stale request A enters while breaker is closed.
	allowedA, genA := breaker.AllowWithToken()
	if !allowedA {
		t.Fatal("request A must be allowed while closed")
	}

	// Another closed request fails and trips the breaker open.
	allowedTrip, genTrip := breaker.AllowWithToken()
	if !allowedTrip {
		t.Fatal("trip request must be allowed while closed")
	}
	breaker.FailureWithToken(genTrip)
	if allowed, _ := breaker.AllowWithToken(); allowed {
		t.Fatal("breaker must be open after hitting threshold")
	}

	// Cooldown elapses; probe B claims the exclusive half-open slot.
	clock.Advance(time.Minute)
	allowedB, isProbeB, genB := breaker.AllowProbeWithToken()
	if !allowedB || !isProbeB || genB == genA {
		t.Fatalf("probe B = (%v, %v, %d), want (true, true, != %d)", allowedB, isProbeB, genB, genA)
	}

	// Stale pre-open request A finishing with success, failure, or release MUST
	// NOT prematurely close, reopen, or unlock probe B's half-open slot.
	breaker.SuccessWithToken(genA)
	if allowed, _ := breaker.AllowWithToken(); allowed {
		t.Fatal("stale SuccessWithToken must not close half-open breaker")
	}
	breaker.ReleaseWithToken(genA)
	if allowed, _ := breaker.AllowWithToken(); allowed {
		t.Fatal("stale ReleaseWithToken must not unlock active half-open probe")
	}
	breaker.FailureWithToken(genA)
	// Probe B must still be able to close the breaker with its own token.
	breaker.SuccessWithToken(genB)
	if allowed, isProbe, _ := breaker.AllowProbeWithToken(); !allowed || isProbe {
		t.Fatalf("breaker must be closed after probe B succeeds, got (%v, %v)", allowed, isProbe)
	}

	// Stale failure from probe B's old generation must not count in the new closed epoch.
	breaker.FailureWithToken(genB)
	if allowed, _ := breaker.AllowWithToken(); !allowed {
		t.Fatal("stale FailureWithToken after close must be ignored")
	}
}
