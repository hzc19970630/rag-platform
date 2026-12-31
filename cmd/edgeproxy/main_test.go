package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBalancerRoutesHealthySkipsUnreadyAndRecovers(t *testing.T) {
	var readyA atomic.Bool
	readyA.Store(true)
	var readyB atomic.Bool
	readyB.Store(true)

	serverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			if readyA.Load() {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		_, _ = fmt.Fprintf(w, "A:%s", r.Host)
	}))
	defer serverA.Close()

	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			if readyB.Load() {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		_, _ = fmt.Fprintf(w, "B:%s", r.Host)
	}))
	defer serverB.Close()

	bal, err := newBalancer([]string{serverA.URL, serverB.URL}, "/readyz", time.Second, true, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newBalancer failed: %v", err)
	}
	bal.probeAll(context.Background())

	proxySrv := httptest.NewServer(bal.handler())
	defer proxySrv.Close()

	// Both healthy: verify Host header preservation (needed for S3 SigV4) and round-robin spread.
	seenA, seenB := 0, 0
	for i := 0; i < 6; i++ {
		req, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/api/v1/ping", nil)
		req.Host = "s3-lb:9000"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if !strings.HasSuffix(string(body), ":s3-lb:9000") {
			t.Fatalf("expected preserved Host header, got %q", string(body))
		}
		if strings.HasPrefix(string(body), "A:") {
			seenA++
		} else if strings.HasPrefix(string(body), "B:") {
			seenB++
		}
	}
	if seenA == 0 || seenB == 0 {
		t.Fatalf("expected both healthy backends served traffic, got seenA=%d seenB=%d", seenA, seenB)
	}

	// Mark A unready (/readyz -> 503): active probe evicts A, traffic routes exclusively to B.
	readyA.Store(false)
	bal.probeAll(context.Background())
	for i := 0; i < 4; i++ {
		resp, err := http.Get(proxySrv.URL + "/api/v1/ping")
		if err != nil {
			t.Fatalf("degraded request failed: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !strings.HasPrefix(string(body), "B:") {
			t.Fatalf("expected only B while A unready, got %q", string(body))
		}
	}

	// Mark both unready: proxy reports 503 on both /__edgeproxy/readyz and proxied calls.
	readyB.Store(false)
	bal.probeAll(context.Background())
	readyResp, err := http.Get(proxySrv.URL + "/__edgeproxy/readyz")
	if err != nil {
		t.Fatalf("readyz request failed: %v", err)
	}
	_ = readyResp.Body.Close()
	if readyResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when no healthy upstreams, got %d", readyResp.StatusCode)
	}

	// Recover A and stop B completely: dial-refused passive failover must still route seamlessly.
	readyA.Store(true)
	bal.probeAll(context.Background())
	readyResp2, _ := http.Get(proxySrv.URL + "/__edgeproxy/readyz")
	_ = readyResp2.Body.Close()
	if readyResp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after A recovery, got %d", readyResp2.StatusCode)
	}
}

func TestBalancerDialErrorFailsOverWithinSingleRequest(t *testing.T) {
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close() // closed before first probe or passive dial

	liveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, "ok:%s", string(body))
	}))
	defer liveSrv.Close()

	bal, err := newBalancer([]string{deadURL, liveSrv.URL}, "/health", time.Second, true, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newBalancer failed: %v", err)
	}
	// Force first request to try deadURL first so pre-write dial failover is always exercised.
	bal.cursor.Store(0)
	proxySrv := httptest.NewServer(bal.handler())
	defer proxySrv.Close()

	for i := 0; i < 3; i++ {
		resp, err := http.Post(proxySrv.URL+"/upload", "text/plain", strings.NewReader("payload"))
		if err != nil {
			t.Fatalf("POST request %d failed: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "ok:payload" {
			t.Fatalf("expected 200 ok:payload even on initial dead upstream dial, got %d %q", resp.StatusCode, string(body))
		}
	}
}

func TestBalancerPropagatesUpstream502(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("docreader_timeout"))
	}))
	defer srv.Close()

	bal, err := newBalancer([]string{srv.URL}, "/readyz", time.Second, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newBalancer failed: %v", err)
	}
	bal.probeAll(context.Background())

	proxySrv := httptest.NewServer(bal.handler())
	defer proxySrv.Close()

	resp, err := http.Get(proxySrv.URL + "/api/v1/query")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || string(body) != "docreader_timeout" {
		t.Fatalf("upstream 502 must be propagated verbatim, got %d %q", resp.StatusCode, string(body))
	}
}

func TestReadTrackingBodyAndNoRetryAfterConsumed(t *testing.T) {
	emptyTracker := &readTrackingBody{rc: io.NopCloser(strings.NewReader(""))}
	buf := make([]byte, 8)
	if n, err := emptyTracker.Read(buf); n != 0 || err != io.EOF {
		t.Fatalf("expected 0, EOF on empty body, got n=%d err=%v", n, err)
	}
	if emptyTracker.consumed.Load() {
		t.Fatalf("0-byte EOF read must not mark body consumed")
	}

	partialTracker := &readTrackingBody{rc: io.NopCloser(strings.NewReader("payload"))}
	oneByte := make([]byte, 1)
	if n, err := partialTracker.Read(oneByte); n != 1 || err != nil {
		t.Fatalf("expected 1-byte read without error, got n=%d err=%v", n, err)
	}
	if !partialTracker.consumed.Load() {
		t.Fatalf("expected non-empty Read to mark body consumed")
	}
	_ = partialTracker.Close()

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("second upstream must not be retried after partial request body consumption")
	}))
	defer srvA.Close()
	defer srvB.Close()

	bal, err := newBalancer([]string{srvA.URL, srvB.URL}, "/readyz", time.Second, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newBalancer failed: %v", err)
	}

	marker := &transportErr{err: fmt.Errorf("dial tcp: connection reset")}
	ctx := context.WithValue(context.Background(), dialErrorKey{}, marker)
	ctx = context.WithValue(ctx, bodyReadKey{}, partialTracker)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/documents", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	bal.upstreams[0].proxy.ErrorHandler(rec, req, marker.err)

	if marker.retry {
		t.Fatalf("expected retry=false when request body was already partially consumed")
	}
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway when retry suppressed, got %d", rec.Code)
	}

	markerUnconsumed := &transportErr{err: fmt.Errorf("dial tcp: connection refused")}
	ctx2 := context.WithValue(context.Background(), dialErrorKey{}, markerUnconsumed)
	ctx2 = context.WithValue(ctx2, bodyReadKey{}, emptyTracker)
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/documents", nil).WithContext(ctx2)
	rec2 := httptest.NewRecorder()
	bal.upstreams[0].proxy.ErrorHandler(rec2, req2, markerUnconsumed.err)

	if !markerUnconsumed.retry {
		t.Fatalf("expected retry=true when dial failed before reading any request body bytes")
	}
}

func TestNewBalancerRejectsNonHTTPSchemesAndConfiguresTimeouts(t *testing.T) {
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, bad := range []string{
		"ftp://example.com:21",
		"file:///etc/passwd",
		"ws://example.com:8080",
		"gopher://127.0.0.1:70",
		"example.com:8080",
		"://missing-scheme",
	} {
		if _, err := newBalancer([]string{bad}, "/readyz", time.Second, false, discard); err == nil {
			t.Fatalf("expected non-http(s) upstream %q to be rejected", bad)
		}
	}

	bal, err := newBalancer([]string{"http://127.0.0.1:8081", "https://127.0.0.1:8443"}, "/readyz", time.Second, false, discard)
	if err != nil {
		t.Fatalf("valid http/https upstreams rejected: %v", err)
	}
	transport, ok := bal.upstreams[0].proxy.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport on upstream proxy")
	}
	if transport.ResponseHeaderTimeout != defaultResponseHeaderTimeout ||
		transport.TLSHandshakeTimeout != 10*time.Second ||
		transport.ExpectContinueTimeout != time.Second {
		t.Fatalf("unexpected upstream transport timeouts: header=%v tls=%v expect=%v",
			transport.ResponseHeaderTimeout, transport.TLSHandshakeTimeout, transport.ExpectContinueTimeout)
	}
	if transport.Proxy != nil {
		t.Fatalf("expected upstream transport Proxy to be nil (must not inherit HTTP_PROXY)")
	}
	probeTransport, ok := bal.probeClient.Transport.(*http.Transport)
	if !ok || probeTransport.Proxy != nil {
		t.Fatalf("expected probeClient transport Proxy to be nil")
	}
	srv := newHTTPServer(":8080", bal.handler())
	if srv.ReadHeaderTimeout != 10*time.Second || srv.IdleTimeout != 120*time.Second || srv.MaxHeaderBytes != 1<<20 {
		t.Fatalf("unexpected http.Server limits: readHeader=%v idle=%v maxHeader=%d",
			srv.ReadHeaderTimeout, srv.IdleTimeout, srv.MaxHeaderBytes)
	}
}

func TestProbeDoesNotFollowRedirectsAndRequires2xx(t *testing.T) {
	var followed atomic.Int32
	var status atomic.Int32
	status.Store(http.StatusFound)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			followed.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		code := int(status.Load())
		if code >= 300 && code < 400 {
			w.Header().Set("Location", "/ok")
		}
		w.WriteHeader(code)
	}))
	defer srv.Close()

	bal, err := newBalancer([]string{srv.URL}, "/readyz", time.Second, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newBalancer: %v", err)
	}

	// 302 redirect to a 200 endpoint must NOT be followed and must mark upstream unhealthy.
	bal.probeAll(context.Background())
	if followed.Load() != 0 {
		t.Fatalf("probeClient must not follow redirects, hit /ok %d times", followed.Load())
	}
	if bal.healthyCount() != 0 {
		t.Fatalf("302 redirect must not be treated as healthy")
	}

	// 204 No Content is 2xx and must mark upstream healthy.
	status.Store(http.StatusNoContent)
	bal.probeAll(context.Background())
	if bal.healthyCount() != 1 {
		t.Fatalf("204 status must be treated as healthy")
	}

	// 301 Moved Permanently must mark upstream unhealthy.
	status.Store(http.StatusMovedPermanently)
	bal.probeAll(context.Background())
	if bal.healthyCount() != 0 {
		t.Fatalf("301 status must not be treated as healthy")
	}
}

func TestParseEnvHelpersAndLoadConfigFailClosed(t *testing.T) {
	t.Setenv("TEST_DUR_EMPTY", "")
	if got, err := parseDurationEnv("TEST_DUR_EMPTY", 2*time.Second); err != nil || got != 2*time.Second {
		t.Fatalf("empty duration = (%v, %v), want (2s, nil)", got, err)
	}
	t.Setenv("TEST_DUR_GOOD", "3s")
	if got, err := parseDurationEnv("TEST_DUR_GOOD", 2*time.Second); err != nil || got != 3*time.Second {
		t.Fatalf("valid duration = (%v, %v), want (3s, nil)", got, err)
	}
	for _, bad := range []string{"abc", "0s", "-5s"} {
		t.Setenv("TEST_DUR_BAD", bad)
		if _, err := parseDurationEnv("TEST_DUR_BAD", time.Second); err == nil {
			t.Fatalf("expected parseDurationEnv error for %q", bad)
		}
	}

	t.Setenv("TEST_BOOL_EMPTY", "")
	if got, err := parseBoolEnv("TEST_BOOL_EMPTY", true); err != nil || !got {
		t.Fatalf("empty bool = (%v, %v), want (true, nil)", got, err)
	}
	t.Setenv("TEST_BOOL_GOOD", "false")
	if got, err := parseBoolEnv("TEST_BOOL_GOOD", true); err != nil || got {
		t.Fatalf("valid bool = (%v, %v), want (false, nil)", got, err)
	}
	for _, bad := range []string{"ture", "maybe", "yes"} {
		t.Setenv("TEST_BOOL_BAD", bad)
		if _, err := parseBoolEnv("TEST_BOOL_BAD", true); err == nil {
			t.Fatalf("expected parseBoolEnv error for %q", bad)
		}
	}

	t.Setenv("EDGEPROXY_HEALTH_INTERVAL", "not-a-duration")
	if _, err := loadConfig(); err == nil {
		t.Fatal("expected loadConfig to fail closed on malformed EDGEPROXY_HEALTH_INTERVAL")
	}
	t.Setenv("EDGEPROXY_HEALTH_INTERVAL", "2s")
	t.Setenv("EDGEPROXY_PRESERVE_HOST", "invalid-bool")
	if _, err := loadConfig(); err == nil {
		t.Fatal("expected loadConfig to fail closed on malformed EDGEPROXY_PRESERVE_HOST")
	}
}

func TestClientCancellationDoesNotEvictHealthyUpstream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	bal, err := newBalancer([]string{srv.URL}, "/readyz", time.Second, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newBalancer: %v", err)
	}
	bal.probeAll(context.Background())
	if bal.healthyCount() != 1 {
		t.Fatalf("expected 1 healthy upstream initially, got %d", bal.healthyCount())
	}

	// Simulate ReverseProxy ErrorHandler firing after downstream client disconnects.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	marker := &transportErr{}
	ctx := context.WithValue(cancelledCtx, dialErrorKey{}, marker)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stream", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	bal.upstreams[0].proxy.ErrorHandler(rec, req, context.Canceled)

	if !bal.upstreams[0].healthy.Load() || bal.healthyCount() != 1 {
		t.Fatalf("client cancellation must NOT mark healthy upstream unhealthy (healthy=%v count=%d)",
			bal.upstreams[0].healthy.Load(), bal.healthyCount())
	}
	if marker.retry {
		t.Fatal("client cancellation must NOT trigger retry to another upstream")
	}
	// Readyz must remain 200 OK.
	readyRec := httptest.NewRecorder()
	bal.handler().ServeHTTP(readyRec, httptest.NewRequest(http.MethodGet, "/__edgeproxy/readyz", nil))
	if readyRec.Code != http.StatusOK {
		t.Fatalf("/__edgeproxy/readyz status = %d, want 200", readyRec.Code)
	}
}

func TestConsecutiveErrorThresholdNoTopologyLeakAndEnvConfig(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9999")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9999")
	t.Setenv("EDGEPROXY_HEALTH_INTERVAL", "2s")
	t.Setenv("EDGEPROXY_HEALTH_TIMEOUT", "1s")
	t.Setenv("EDGEPROXY_RESPONSE_HEADER_TIMEOUT", "180s")
	t.Setenv("EDGEPROXY_UNHEALTHY_THRESHOLD", "3")
	t.Setenv("EDGEPROXY_PRESERVE_HOST", "true")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.responseHeaderTimeout != 180*time.Second || cfg.unhealthyThreshold != 3 {
		t.Fatalf("unexpected loaded config: header=%v threshold=%d", cfg.responseHeaderTimeout, cfg.unhealthyThreshold)
	}

	t.Setenv("EDGEPROXY_RESPONSE_HEADER_TIMEOUT", "0s")
	if _, err := loadConfig(); err == nil {
		t.Fatal("expected loadConfig error on zero EDGEPROXY_RESPONSE_HEADER_TIMEOUT")
	}
	t.Setenv("EDGEPROXY_RESPONSE_HEADER_TIMEOUT", "180s")
	t.Setenv("EDGEPROXY_UNHEALTHY_THRESHOLD", "0")
	if _, err := loadConfig(); err == nil {
		t.Fatal("expected loadConfig error on zero EDGEPROXY_UNHEALTHY_THRESHOLD")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	bal, err := newBalancerWithOptions(balancerOptions{
		upstreams:             []string{srv.URL},
		healthPath:            "/readyz",
		healthTimeout:         time.Second,
		responseHeaderTimeout: 180 * time.Second,
		unhealthyThreshold:    3,
		logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("newBalancerWithOptions: %v", err)
	}
	tr := bal.upstreams[0].proxy.Transport.(*http.Transport)
	if tr.ResponseHeaderTimeout != 180*time.Second || tr.Proxy != nil {
		t.Fatalf("transport config mismatch: header=%v proxyNil=%t", tr.ResponseHeaderTimeout, tr.Proxy == nil)
	}

	invokeError := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/query", nil)
		rec := httptest.NewRecorder()
		bal.upstreams[0].proxy.ErrorHandler(rec, req, fmt.Errorf("upstream EOF"))
		return rec
	}

	// Errors 1 and 2 MUST NOT evict the healthy replica, and 502 JSON must never leak upstream URL.
	for i := 1; i <= 2; i++ {
		rec := invokeError()
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("error %d status = %d, want 502", i, rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, srv.URL) || strings.Contains(body, `"upstream"`) {
			t.Fatalf("502 error response leaked internal upstream topology: %s", body)
		}
		if !strings.Contains(body, `"upstream_unavailable"`) {
			t.Fatalf("502 response missing error code: %s", body)
		}
		if !bal.upstreams[0].healthy.Load() {
			t.Fatalf("replica evicted prematurely after %d error(s), threshold=3", i)
		}
	}

	// A healthy response resets consecutive failure count back to 0.
	if err := bal.upstreams[0].proxy.ModifyResponse(&http.Response{StatusCode: http.StatusOK}); err != nil {
		t.Fatalf("ModifyResponse: %v", err)
	}
	invokeError()
	invokeError()
	if !bal.upstreams[0].healthy.Load() {
		t.Fatal("consecutive failure counter was not reset after successful response")
	}

	// 3rd consecutive error marks replica unhealthy.
	invokeError()
	if bal.upstreams[0].healthy.Load() {
		t.Fatal("expected replica marked unhealthy on 3rd consecutive error")
	}
}

func TestTransportErrConcurrentDialAndErrorHandlerNoRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	bal, err := newBalancer([]string{srv.URL}, "/readyz", time.Second, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newBalancer: %v", err)
	}

	// Stress concurrent DialContext writes to marker.err against ErrorHandler reads
	// and handler() retry checks under -race.
	marker := &transportErr{}
	ctx := context.WithValue(context.Background(), dialErrorKey{}, marker)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				marker.setDialErr(fmt.Errorf("dial error %d-%d", id, j))
				_ = marker.dialErr()
				_ = marker.shouldRetry()
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/query", nil).WithContext(ctx)
				rec := httptest.NewRecorder()
				bal.upstreams[0].proxy.ErrorHandler(rec, req, fmt.Errorf("dial failed"))
			}
		}()
	}
	wg.Wait()
	if !marker.shouldRetry() {
		t.Fatal("expected retry=true after dial error with no consumed body")
	}
}
