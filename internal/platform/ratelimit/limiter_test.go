package ratelimit

import (
	"fmt"
	"testing"
	"time"
)

func TestAllowStopsAtLimitAndResetsWithWindow(t *testing.T) {
	now := time.Unix(1000, 0)
	limiter := New(2)
	limiter.now = func() time.Time { return now }

	if !limiter.Allow("tenant-a") || !limiter.Allow("tenant-a") {
		t.Fatal("the first requests in a window must be allowed")
	}
	if limiter.Allow("tenant-a") {
		t.Fatal("the request beyond the limit must be rejected")
	}
	if !limiter.Allow("tenant-b") {
		t.Fatal("limits must be per key, not global")
	}

	now = now.Add(time.Minute)
	if !limiter.Allow("tenant-a") {
		t.Fatal("a new window must reset the counter")
	}
}

func TestNonPositiveLimitDisablesLimiting(t *testing.T) {
	for _, limit := range []int{0, -1} {
		limiter := New(limit)
		for index := 0; index < 1000; index++ {
			if !limiter.Allow("tenant") {
				t.Fatalf("limit %d must disable limiting", limit)
			}
		}
	}
	var nilLimiter *MemoryLimiter
	if !nilLimiter.Allow("tenant") {
		t.Fatal("a nil limiter must allow requests")
	}
}

func TestAllowSweepsExpiredWindows(t *testing.T) {
	now := time.Unix(1000, 0)
	limiter := New(1)
	limiter.now = func() time.Time { return now }
	limiter.Allow("expired")
	now = now.Add(30 * time.Second)
	limiter.Allow("current")

	// The next request after a full window triggers the sweep without any
	// owner or background goroutine calling it explicitly.
	now = now.Add(31 * time.Second)
	limiter.Allow("new")
	if _, ok := limiter.states["expired"]; ok {
		t.Fatal("the sweep must drop expired windows")
	}
	if _, ok := limiter.states["current"]; !ok {
		t.Fatal("the sweep must keep windows still inside the current window")
	}
	if _, ok := limiter.states["new"]; !ok {
		t.Fatal("the triggering request must still be tracked")
	}
	if limiter.RetryAfter() != time.Minute {
		t.Fatalf("RetryAfter = %s, want 1m", limiter.RetryAfter())
	}
}

func TestAllowWithLimitOverridesBaseLimitAndComputesRetryAfter(t *testing.T) {
	now := time.Unix(1000, 0)
	// Base limit 0 disables tenant limiting while explicit per-key budgets remain enforceable.
	limiter := New(0)
	limiter.now = func() time.Time { return now }

	if allowed, retry := limiter.AllowWithLimit("apikey:k1", 2); !allowed || retry != 0 {
		t.Fatalf("1st request = (%v, %s), want (true, 0)", allowed, retry)
	}
	now = now.Add(15 * time.Second)
	if allowed, retry := limiter.AllowWithLimit("apikey:k1", 2); !allowed || retry != 0 {
		t.Fatalf("2nd request = (%v, %s), want (true, 0)", allowed, retry)
	}
	allowed, retry := limiter.AllowWithLimit("apikey:k1", 2)
	if allowed || retry != 45*time.Second {
		t.Fatalf("3rd request = (%v, %s), want (false, 45s)", allowed, retry)
	}
	// Separate API key keeps independent budget.
	if ok, _ := limiter.AllowWithLimit("apikey:k2", 1); !ok {
		t.Fatal("independent key k2 must be allowed")
	}
	if ok, _ := limiter.AllowWithLimit("apikey:k2", 0); !ok {
		t.Fatal("non-positive explicit limit must disable per-key limiting")
	}
}

func TestMemoryLimiterCapsMapSizeUnderRandomIPFlood(t *testing.T) {
	now := time.Unix(2000, 0)
	limiter := New(2)
	limiter.now = func() time.Time { return now }
	limiter.maxEntries = 32

	// Create an active heavy hitter that has hit its rate limit.
	if !limiter.Allow("abuser-ip") || !limiter.Allow("abuser-ip") || limiter.Allow("abuser-ip") {
		t.Fatal("expected abuser-ip to hit limit of 2")
	}

	// Flood with 200 distinct single-hit random IPs within the same window.
	for i := 0; i < 200; i++ {
		limiter.Allow(fmt.Sprintf("198.51.100.%d", i))
	}

	limiter.mu.Lock()
	size := len(limiter.states)
	limiter.mu.Unlock()
	if size > limiter.maxEntries {
		t.Fatalf("states map size = %d, want <= %d", size, limiter.maxEntries)
	}
	if limiter.Allow("abuser-ip") {
		t.Fatal("single-hit spray eviction must not clear active heavy-hitter budget")
	}
}

func TestMemoryLimiterPreservesThrottledAbuserUnderTwoHitSpray(t *testing.T) {
	now := time.Unix(3000, 0)
	limiter := New(5)
	limiter.now = func() time.Time { return now }
	limiter.maxEntries = 20

	// Saturate abuser-ip at limit=5.
	for i := 0; i < 5; i++ {
		if !limiter.Allow("abuser-ip") {
			t.Fatalf("abuser request %d should be allowed", i+1)
		}
	}
	if limiter.Allow("abuser-ip") {
		t.Fatal("abuser-ip should now be throttled")
	}

	// Flood with 100 distinct IPs making 2 requests each (above pass-1 count<=1 threshold, below limit=5).
	for i := 0; i < 100; i++ {
		ip := fmt.Sprintf("203.0.113.%d", i)
		limiter.Allow(ip)
		limiter.Allow(ip)
	}
	if limiter.Allow("abuser-ip") {
		t.Fatal("two-hit spray eviction must evict non-throttled entries before throttled abuser")
	}

	// Zero-value MemoryLimiter must not panic when AllowWithLimit is called.
	var zero MemoryLimiter
	if allowed, _ := zero.AllowWithLimit("k", 1); !allowed {
		t.Fatal("zero-value MemoryLimiter first request should succeed")
	}
}

func TestMemoryLimiterHighLimitFloodCannotEvictLowLimitAbuser(t *testing.T) {
	now := time.Unix(4000, 0)
	limiter := New(0)
	limiter.now = func() time.Time { return now }
	limiter.maxEntries = 20

	// 1. Login brute-forcer exhausts strict limit=5.
	for i := 0; i < 5; i++ {
		if ok, _ := limiter.AllowWithLimit("login:198.51.100.7", 5); !ok {
			t.Fatalf("login request %d should be allowed", i+1)
		}
	}
	if ok, _ := limiter.AllowWithLimit("login:198.51.100.7", 5); ok {
		t.Fatal("login abuser should now be throttled")
	}

	// 2. Strict single-shot endpoint abuser exhausts limit=1.
	if ok, _ := limiter.AllowWithLimit("otp:198.51.100.8", 1); !ok {
		t.Fatal("first otp request should be allowed")
	}
	if ok, _ := limiter.AllowWithLimit("otp:198.51.100.8", 1); ok {
		t.Fatal("otp abuser should now be throttled")
	}

	// 3. Flood shared limiter with 200 distinct high-limit keys (limit=1000, 2 hits each).
	for i := 0; i < 200; i++ {
		key := fmt.Sprintf("api:203.0.113.%d", i)
		limiter.AllowWithLimit(key, 1000)
		limiter.AllowWithLimit(key, 1000)
	}

	// Neither throttled low-limit abuser may be evicted by high-limit callers!
	if ok, _ := limiter.AllowWithLimit("login:198.51.100.7", 5); ok {
		t.Fatal("high-limit flood evicted throttled limit=5 login brute-forcer")
	}
	if ok, _ := limiter.AllowWithLimit("otp:198.51.100.8", 1); ok {
		t.Fatal("high-limit flood evicted throttled limit=1 abuser")
	}
}
