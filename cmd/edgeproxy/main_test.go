package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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
