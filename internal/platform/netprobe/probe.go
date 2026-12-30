// Package netprobe is the shared liveness check used by remote model adapters.
// It answers one question: can this process reach the provider with the
// configured credential? It deliberately does not assert a specific status
// body: providers expose different health paths, and a reachable 404 is still
// evidence that the gateway is up.
package netprobe

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/egress"
)

const probeTimeout = 3 * time.Second

var (
	client = &http.Client{Timeout: probeTimeout}

	guardedMu     sync.Mutex
	guardedFor    *egress.Guard
	guardedClient *http.Client
)

func clientForGuard(guard *egress.Guard) *http.Client {
	if guard == nil {
		return client
	}
	guardedMu.Lock()
	defer guardedMu.Unlock()
	if guardedFor == guard && guardedClient != nil {
		return guardedClient
	}
	if guardedClient != nil {
		guardedClient.CloseIdleConnections()
	}
	guardedFor = guard
	guardedClient = guard.HTTPClient(probeTimeout)
	return guardedClient
}

// Check reports whether endpoint answered. 401/403 is a failure because the
// configured credential was rejected; 429 is a failure because the provider is
// actively rate limiting; 5xx is a failure because the provider itself reports
// it cannot serve; any other status below 500 counts as reachable. When a
// process-wide model egress guard is active, Check enforces the same allowlist,
// DNS-rebinding and redirect rules as model calls.
func Check(ctx context.Context, endpoint, apiKey string) error {
	httpClient := clientForGuard(egress.DefaultGuard())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("build probe request: %w", err)
	}
	if apiKey != "" {
		request.Header.Set("Authorization", "Bearer "+apiKey)
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("probe %s: %w", endpoint, err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return fmt.Errorf("probe %s: provider rejected the configured credential with %d", endpoint, response.StatusCode)
	case response.StatusCode == http.StatusTooManyRequests:
		return fmt.Errorf("probe %s: provider is rate limiting with %d", endpoint, response.StatusCode)
	case response.StatusCode >= http.StatusInternalServerError:
		return fmt.Errorf("probe %s: provider returned %d", endpoint, response.StatusCode)
	default:
		return nil
	}
}
