// Command edgeproxy runs a lightweight active-probing HTTP reverse proxy for
// stateless API replicas (SSE-capable) and distributed MinIO/S3 nodes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	defaultResponseHeaderTimeout = 300 * time.Second
	defaultUnhealthyThreshold    = 3
)

type config struct {
	listenAddr            string
	upstreams             []string
	healthPath            string
	healthInterval        time.Duration
	healthTimeout         time.Duration
	responseHeaderTimeout time.Duration
	unhealthyThreshold    int
	preserveHost          bool
}

type balancerOptions struct {
	upstreams             []string
	healthPath            string
	healthTimeout         time.Duration
	responseHeaderTimeout time.Duration
	unhealthyThreshold    int
	preserveHost          bool
	logger                *slog.Logger
}

type upstream struct {
	target              *url.URL
	rawURL              string
	proxy               *httputil.ReverseProxy
	transport           *http.Transport
	healthy             atomic.Bool
	consecutiveFailures atomic.Int32
}

type balancer struct {
	upstreams          []*upstream
	healthPath         string
	healthTimeout      time.Duration
	unhealthyThreshold int32
	probeClient        *http.Client
	logger             *slog.Logger
	cursor             atomic.Uint64
}

type dialErrorKey struct{}

type bodyReadKey struct{}

type transportErr struct {
	mu    sync.Mutex
	err   error
	retry bool
}

func (t *transportErr) setDialErr(err error) {
	t.mu.Lock()
	t.err = err
	t.mu.Unlock()
}

func (t *transportErr) dialErr() error {
	t.mu.Lock()
	err := t.err
	t.mu.Unlock()
	return err
}

func (t *transportErr) setRetry(retry bool) {
	t.mu.Lock()
	t.retry = retry
	t.mu.Unlock()
}

func (t *transportErr) shouldRetry() bool {
	t.mu.Lock()
	retry := t.retry
	t.mu.Unlock()
	return retry
}

type readTrackingBody struct {
	rc       io.ReadCloser
	consumed atomic.Bool
}

func (b *readTrackingBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.consumed.Store(true)
	}
	return n, err
}

func (b *readTrackingBody) Close() error {
	return b.rc.Close()
}

func newBalancer(rawUpstreams []string, healthPath string, healthTimeout time.Duration, preserveHost bool, logger *slog.Logger) (*balancer, error) {
	return newBalancerWithOptions(balancerOptions{
		upstreams:             rawUpstreams,
		healthPath:            healthPath,
		healthTimeout:         healthTimeout,
		responseHeaderTimeout: defaultResponseHeaderTimeout,
		unhealthyThreshold:    defaultUnhealthyThreshold,
		preserveHost:          preserveHost,
		logger:                logger,
	})
}

func newBalancerWithOptions(opts balancerOptions) (*balancer, error) {
	logger := opts.logger
	if logger == nil {
		logger = slog.Default()
	}
	healthPath := opts.healthPath
	if strings.TrimSpace(healthPath) == "" {
		healthPath = "/readyz"
	}
	if !strings.HasPrefix(healthPath, "/") {
		healthPath = "/" + healthPath
	}
	healthTimeout := opts.healthTimeout
	if healthTimeout <= 0 {
		healthTimeout = 1500 * time.Millisecond
	}
	responseHeaderTimeout := opts.responseHeaderTimeout
	if responseHeaderTimeout <= 0 {
		responseHeaderTimeout = defaultResponseHeaderTimeout
	}
	unhealthyThreshold := opts.unhealthyThreshold
	if unhealthyThreshold <= 0 {
		unhealthyThreshold = defaultUnhealthyThreshold
	}

	dialer := &net.Dialer{
		Timeout:   2 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	b := &balancer{
		healthPath:         healthPath,
		healthTimeout:      healthTimeout,
		unhealthyThreshold: int32(unhealthyThreshold),
		probeClient: &http.Client{
			Timeout: healthTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Transport: &http.Transport{
				Proxy:                 nil,
				DialContext:           dialer.DialContext,
				DisableKeepAlives:     true,
				TLSHandshakeTimeout:   10 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
			},
		},
		logger: logger,
	}

	for _, raw := range opts.upstreams {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		parsed, err := url.Parse(trimmed)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return nil, fmt.Errorf("invalid upstream url %q", trimmed)
		}
		u := &upstream{
			target: parsed,
			rawURL: trimmed,
		}
		transport := &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := dialer.DialContext(ctx, network, addr)
				if err != nil {
					if marker, ok := ctx.Value(dialErrorKey{}).(*transportErr); ok && marker != nil {
						marker.setDialErr(err)
					}
					return nil, err
				}
				return conn, nil
			},
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       30 * time.Second,
			ResponseHeaderTimeout: responseHeaderTimeout,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
		rp := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(parsed)
				pr.SetXForwarded()
				if opts.preserveHost {
					pr.Out.Host = pr.In.Host
				}
			},
			Transport:     transport,
			FlushInterval: -1,
			ModifyResponse: func(*http.Response) error {
				u.consecutiveFailures.Store(0)
				return nil
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				// Client-initiated cancellation or request deadline expiration
				// is not an upstream health failure and must not evict healthy
				// replicas or trigger failover retries.
				if r.Context().Err() != nil || errors.Is(err, context.Canceled) {
					return
				}
				if u.transport != nil {
					u.transport.CloseIdleConnections()
				}
				u.recordFailure(b.logger, b.unhealthyThreshold, err.Error())
				if marker, ok := r.Context().Value(dialErrorKey{}).(*transportErr); ok && marker != nil && marker.dialErr() != nil {
					if tracker, hasTracker := r.Context().Value(bodyReadKey{}).(*readTrackingBody); !hasTracker || tracker == nil || !tracker.consumed.Load() {
						// Pre-write TCP dial failed before headers or body left the proxy;
						// defer writing a response so handler() can fail over cleanly.
						marker.setRetry(true)
						return
					}
				}
				if b.logger != nil {
					b.logger.Warn("edgeproxy_upstream_error", "upstream", u.rawURL, "error", err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error": "upstream_unavailable",
				})
			},
		}
		u.proxy = rp
		u.transport = transport
		u.healthy.Store(true)
		b.upstreams = append(b.upstreams, u)
	}
	if len(b.upstreams) == 0 {
		return nil, errors.New("at least one EDGEPROXY_UPSTREAMS entry is required")
	}
	return b, nil
}

func (u *upstream) recordFailure(logger *slog.Logger, threshold int32, reason string) {
	if threshold <= 0 {
		threshold = defaultUnhealthyThreshold
	}
	failures := u.consecutiveFailures.Add(1)
	if failures >= threshold {
		u.setHealthy(logger, u.rawURL, false, fmt.Sprintf("%s (consecutive_failures=%d)", reason, failures))
	}
}

func (u *upstream) setHealthy(logger *slog.Logger, rawURL string, next bool, reason string) {
	if next {
		u.consecutiveFailures.Store(0)
	}
	prev := u.healthy.Swap(next)
	if !next && prev && u.transport != nil {
		// Evict cached keep-alive sockets immediately on unhealthy transition
		// so subsequent requests never stall on a dead upstream connection.
		u.transport.CloseIdleConnections()
	}
	if prev == next || logger == nil {
		return
	}
	if next {
		logger.Info("edgeproxy_upstream_healthy", "upstream", rawURL)
	} else {
		logger.Warn("edgeproxy_upstream_unhealthy", "upstream", rawURL, "reason", reason)
	}
}

func (b *balancer) probeAll(ctx context.Context) {
	var wg sync.WaitGroup
	for _, u := range b.upstreams {
		wg.Add(1)
		go func(up *upstream) {
			defer wg.Done()
			probeURL := strings.TrimRight(up.rawURL, "/") + b.healthPath
			reqCtx, cancel := context.WithTimeout(ctx, b.healthTimeout)
			defer cancel()
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, probeURL, nil)
			if err != nil {
				up.setHealthy(b.logger, up.rawURL, false, err.Error())
				return
			}
			resp, err := b.probeClient.Do(req)
			if err != nil {
				up.setHealthy(b.logger, up.rawURL, false, err.Error())
				return
			}
			_ = resp.Body.Close()
			if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
				up.setHealthy(b.logger, up.rawURL, true, "")
				return
			}
			up.setHealthy(b.logger, up.rawURL, false, fmt.Sprintf("status=%d", resp.StatusCode))
		}(u)
	}
	wg.Wait()
}

func (b *balancer) healthyCount() int {
	count := 0
	for _, u := range b.upstreams {
		if u.healthy.Load() {
			count++
		}
	}
	return count
}

func (b *balancer) pickHealthy(tried map[*upstream]bool) *upstream {
	total := len(b.upstreams)
	if total == 0 {
		return nil
	}
	start := int(b.cursor.Add(1)-1) % total
	for offset := 0; offset < total; offset++ {
		idx := (start + offset) % total
		candidate := b.upstreams[idx]
		if tried[candidate] || !candidate.healthy.Load() {
			continue
		}
		return candidate
	}
	return nil
}

func (b *balancer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/__edgeproxy/healthz":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		case "/__edgeproxy/readyz":
			healthy := b.healthyCount()
			w.Header().Set("Content-Type", "application/json")
			if healthy == 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				w.WriteHeader(http.StatusOK)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":            map[bool]string{true: "ok", false: "not_ready"}[healthy > 0],
				"healthy_upstreams": healthy,
				"total_upstreams":   len(b.upstreams),
			})
			return
		}

		var tracker *readTrackingBody
		if r.Body != nil && r.Body != http.NoBody {
			tracker = &readTrackingBody{rc: r.Body}
		}
		tried := make(map[*upstream]bool, len(b.upstreams))
		for attempt := 0; attempt < len(b.upstreams); attempt++ {
			target := b.pickHealthy(tried)
			if target == nil {
				break
			}
			tried[target] = true

			marker := &transportErr{}
			reqCtx := context.WithValue(r.Context(), dialErrorKey{}, marker)
			if tracker != nil {
				reqCtx = context.WithValue(reqCtx, bodyReadKey{}, tracker)
			}
			attemptReq := r.Clone(reqCtx)
			if tracker != nil {
				attemptReq.Body = io.NopCloser(tracker)
			}
			target.proxy.ServeHTTP(w, attemptReq)
			if marker.shouldRetry() {
				continue
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"no_healthy_upstreams"}`))
	})
}

func loadConfig() (config, error) {
	healthInterval, err := parseDurationEnv("EDGEPROXY_HEALTH_INTERVAL", time.Second)
	if err != nil {
		return config{}, err
	}
	healthTimeout, err := parseDurationEnv("EDGEPROXY_HEALTH_TIMEOUT", 1500*time.Millisecond)
	if err != nil {
		return config{}, err
	}
	responseHeaderTimeout, err := parseDurationEnv("EDGEPROXY_RESPONSE_HEADER_TIMEOUT", defaultResponseHeaderTimeout)
	if err != nil {
		return config{}, err
	}
	unhealthyThreshold, err := parsePositiveIntEnv("EDGEPROXY_UNHEALTHY_THRESHOLD", defaultUnhealthyThreshold)
	if err != nil {
		return config{}, err
	}
	preserveHost, err := parseBoolEnv("EDGEPROXY_PRESERVE_HOST", true)
	if err != nil {
		return config{}, err
	}
	return config{
		listenAddr:            envOr("EDGEPROXY_LISTEN_ADDR", ":8080"),
		upstreams:             strings.Split(os.Getenv("EDGEPROXY_UPSTREAMS"), ","),
		healthPath:            envOr("EDGEPROXY_HEALTH_PATH", "/readyz"),
		healthInterval:        healthInterval,
		healthTimeout:         healthTimeout,
		responseHeaderTimeout: responseHeaderTimeout,
		unhealthyThreshold:    unhealthyThreshold,
		preserveHost:          preserveHost,
	}, nil
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func parseDurationEnv(key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration, got %q", key, raw)
	}
	return d, nil
}

func parsePositiveIntEnv(key string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer, got %q", key, raw)
	}
	return n, nil
}

func parseBoolEnv(key string, fallback bool) (bool, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean, got %q", key, raw)
	}
	return parsed, nil
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := loadConfig()
	if err != nil {
		logger.Error("edgeproxy_config_invalid", "error", err)
		os.Exit(1)
	}
	bal, err := newBalancerWithOptions(balancerOptions{
		upstreams:             cfg.upstreams,
		healthPath:            cfg.healthPath,
		healthTimeout:         cfg.healthTimeout,
		responseHeaderTimeout: cfg.responseHeaderTimeout,
		unhealthyThreshold:    cfg.unhealthyThreshold,
		preserveHost:          cfg.preserveHost,
		logger:                logger,
	})
	if err != nil {
		logger.Error("edgeproxy_config_invalid", "error", err)
		os.Exit(1)
	}

	rootCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	bal.probeAll(rootCtx)
	go func() {
		ticker := time.NewTicker(cfg.healthInterval)
		defer ticker.Stop()
		for {
			select {
			case <-rootCtx.Done():
				return
			case <-ticker.C:
				bal.probeAll(rootCtx)
			}
		}
	}()

	srv := newHTTPServer(cfg.listenAddr, bal.handler())
	serveErr := make(chan error, 1)
	go func() {
		logger.Info("edgeproxy_listening", "addr", cfg.listenAddr, "upstreams", len(bal.upstreams), "health_path", cfg.healthPath)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	select {
	case err := <-serveErr:
		logger.Error("edgeproxy_listen_failed", "error", err)
		os.Exit(1)
	case <-rootCtx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}
