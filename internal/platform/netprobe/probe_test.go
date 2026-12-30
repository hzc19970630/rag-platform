package netprobe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/platform/egress"
)

func TestClientForGuardReusesTransportAndSwapsCleanly(t *testing.T) {
	policy, err := egress.NewPolicy(egress.Config{Mode: egress.ModeEnforce, Allowlist: []string{"127.0.0.1"}})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	guardA := egress.NewGuard(policy, nil, nil)
	guardB := egress.NewGuard(policy, nil, nil)

	c1 := clientForGuard(guardA)
	c2 := clientForGuard(guardA)
	if c1 != c2 {
		t.Fatal("expected consecutive probes with the same egress guard to reuse one *http.Client/transport")
	}

	c3 := clientForGuard(guardB)
	if c3 == c1 {
		t.Fatal("expected new egress guard to allocate a fresh guarded *http.Client")
	}

	if cNil := clientForGuard(nil); cNil != client {
		t.Fatal("expected nil guard to use default probe client")
	}
}

func TestCheckClassifiesProviderStatusesUnderGuardedClient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusNotFound) // reachable provider
		case "/unauth":
			w.WriteHeader(http.StatusUnauthorized)
		case "/ratelimit":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/down":
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer server.Close()

	policy, err := egress.NewPolicy(egress.Config{Mode: egress.ModeEnforce, Allowlist: []string{"127.0.0.1"}})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	egress.SetDefaultGuard(egress.NewGuard(policy, nil, nil))
	defer egress.SetDefaultGuard(nil)

	if err := Check(context.Background(), server.URL+"/ok", "tok"); err != nil {
		t.Fatalf("404 reachable provider failed probe: %v", err)
	}
	if err := Check(context.Background(), server.URL+"/unauth", "tok"); err == nil {
		t.Fatal("401 must fail probe")
	}
	if err := Check(context.Background(), server.URL+"/ratelimit", "tok"); err == nil {
		t.Fatal("429 must fail probe")
	}
	if err := Check(context.Background(), server.URL+"/down", "tok"); err == nil {
		t.Fatal("502 must fail probe")
	}
}
