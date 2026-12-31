package httpapi

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
)

func TestHealthEndpoint(t *testing.T) {
	router := NewRouter(config.Config{})
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	router.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", recorder.Code)
	}
}

func TestReadinessReportsUnavailableDependencies(t *testing.T) {
	cfg := config.Config{
		AppEnv:        "test",
		DatabaseURL:   "postgres://user:pass@127.0.0.1:1/db",
		RedisAddr:     "127.0.0.1:1",
		DocreaderAddr: "127.0.0.1:1",
		S3Endpoint:    "127.0.0.1:1",
	}
	router := NewRouter(cfg)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	router.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", recorder.Code)
	}
}

// startTCPProbe listens on a loopback port so probeTCP reports the dependency
// as reachable without standing up the real service.
func startTCPProbe(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener.Addr().String()
}

func TestReadinessUsesInjectedChecks(t *testing.T) {
	cfg := config.Config{
		AppEnv:        "test",
		RedisAddr:     startTCPProbe(t),
		DocreaderAddr: startTCPProbe(t),
	}
	calls := 0
	router := NewRouterWithReadiness(cfg, slog.Default(), observability.New(), func(ctx context.Context) (string, string) {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("readiness check must run under a deadline")
		}
		return "unreachable", "ok"
	})

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	for _, want := range []string{`"postgres":"unreachable"`, `"minio":"ok"`, `"redis":"ok"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("readyz body is missing %s: %s", want, body)
		}
	}
	if calls != 1 {
		t.Fatalf("expected one readiness probe, got %d", calls)
	}
}

func TestReadinessPassesWhenInjectedChecksSucceed(t *testing.T) {
	cfg := config.Config{
		AppEnv:        "test",
		RedisAddr:     startTCPProbe(t),
		DocreaderAddr: startTCPProbe(t),
	}
	router := NewRouterWithReadiness(cfg, slog.Default(), observability.New(), func(context.Context) (string, string) {
		return "ok", "ok"
	})

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if body := recorder.Body.String(); !strings.Contains(body, `"postgres":"ok"`) || !strings.Contains(body, `"minio":"ok"`) {
		t.Fatalf("readyz body must report the injected checks: %s", body)
	}
}

func TestReadinessAcceptsGRPCResolverDocreaderTargets(t *testing.T) {
	addr := startTCPProbe(t)
	redisAddr := startTCPProbe(t)
	for _, target := range []string{
		"dns:///" + addr,
		"dns:///" + addr + "/",
		"dns://10.96.0.10:53/" + addr,
		"dns:" + addr,
		"passthrough:///" + addr,
		"passthrough:" + addr,
		"ipv4:" + addr,
	} {
		t.Run(target, func(t *testing.T) {
			cfg := config.Config{
				AppEnv:        "test",
				RedisAddr:     redisAddr,
				DocreaderAddr: target,
			}
			router := NewRouterWithReadiness(cfg, slog.Default(), observability.New(), func(context.Context) (string, string) {
				return "ok", "ok"
			})
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if recorder.Code != http.StatusOK {
				t.Fatalf("expected 200 for docreader target %q, got %d: %s", target, recorder.Code, recorder.Body.String())
			}
			if !strings.Contains(recorder.Body.String(), `"docreader":"ok"`) {
				t.Fatalf("expected docreader=ok for %q, got %s", target, recorder.Body.String())
			}
		})
	}
	for _, invalid := range []string{
		"dns:///",
		"dns://10.96.0.10:53",
		"passthrough:///",
		"ipv4:",
	} {
		if got := probeTCP(invalid); got != "invalid_address" {
			t.Fatalf("probeTCP(%q) = %q, want invalid_address", invalid, got)
		}
	}
	if got := extractProbeTarget("dns:///[::1]:50051"); got != "[::1]:50051" {
		t.Fatalf("extractProbeTarget(ipv6 dns) = %q, want [::1]:50051", got)
	}
	if got := extractProbeTarget("ipv6:[::1]:50051"); got != "[::1]:50051" {
		t.Fatalf("extractProbeTarget(ipv6) = %q, want [::1]:50051", got)
	}
}

func TestReadinessMergesUnconfiguredDependencies(t *testing.T) {
	router := NewRouterWithReadiness(config.Config{AppEnv: "test"}, slog.Default(), observability.New(), func(context.Context) (string, string) {
		return "ok", "ok"
	})

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 while redis and docreader are unconfigured, got %d: %s", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	for _, want := range []string{`"redis":"not_configured"`, `"docreader":"not_configured"`, `"postgres":"ok"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("readyz body is missing %s: %s", want, body)
		}
	}
}

func TestRequestBodyLimitRejectsOversizedJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(requestBodyLimit(8))
	router.POST("/echo", func(c *gin.Context) {
		if _, err := io.ReadAll(c.Request.Body); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusOK)
	})

	request := httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader(`{"query":"too large"}`))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "payload_too_large") {
		t.Fatalf("expected payload_too_large, got %s", recorder.Body.String())
	}
}

func TestRequestBodyLimitSkipsOnlyUploadRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(requestBodyLimit(8))
	router.POST("/api/v1"+documentUploadPath, func(c *gin.Context) {
		if _, err := io.ReadAll(c.Request.Body); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusOK)
	})

	body := "--boundary\r\nmore than eight bytes\r\n--boundary--\r\n"
	request := httptest.NewRequest(http.MethodPost, "/api/v1/knowledge-bases/kb-1/documents", strings.NewReader(body))
	request.Header.Set("Content-Type", "multipart/form-data; boundary=boundary")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("the upload route must enforce its own cap, got %d: %s", recorder.Code, recorder.Body.String())
	}
}

// The multipart header is caller-controlled. Only the matched upload route may
// opt out of the JSON cap; a forged header on a JSON endpoint must not.
func TestRequestBodyLimitIgnoresSpoofedMultipartHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(requestBodyLimit(8))
	router.POST("/api/v1/search", func(c *gin.Context) {
		if _, err := io.ReadAll(c.Request.Body); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusOK)
	})

	request := httptest.NewRequest(http.MethodPost, "/api/v1/search", strings.NewReader("more than eight bytes"))
	request.Header.Set("Content-Type", "multipart/form-data; boundary=boundary")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for a spoofed multipart header, got %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestRequestLoggerIncludesCorrelationFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))

	router := gin.New()
	router.Use(requestLogger(logger))
	router.Use(func(c *gin.Context) {
		c.Set(accessContextKey, authz.AccessContext{Principal: authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}})
		c.Next()
	})
	router.GET("/api/v1/me", func(c *gin.Context) { c.Status(http.StatusOK) })

	request := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	request.Header.Set("X-Request-ID", "req-1")
	router.ServeHTTP(httptest.NewRecorder(), request)

	line := output.String()
	for _, want := range []string{`"request_id":"req-1"`, `"tenant_id":"tenant-a"`} {
		if !strings.Contains(line, want) {
			t.Fatalf("access log must contain %s, got %s", want, line)
		}
	}
}

func TestDevelopmentCORSPreflight(t *testing.T) {
	router := NewRouter(config.Config{AppEnv: "development"})
	request := httptest.NewRequest(http.MethodOptions, "/api/v1/knowledge-bases", nil)
	request.Header.Set("Origin", "http://localhost:5173")
	request.Header.Set("Access-Control-Request-Headers", "idempotency-key")
	request.Header.Set("Access-Control-Request-Method", http.MethodPut)
	response := httptest.NewRecorder()

	router.ServeHTTP(response, request)

	if response.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", response.Code)
	}
	if got := response.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, http.MethodPut) {
		t.Fatalf("expected PUT in CORS allow methods, got %q", got)
	}
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:5173" {
		t.Fatalf("expected development CORS origin, got %q", got)
	}
	if got := response.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(strings.ToLower(got), "idempotency-key") {
		t.Fatalf("expected idempotency-key in CORS allow headers, got %q", got)
	}
	expose := response.Header().Get("Access-Control-Expose-Headers")
	for _, want := range []string{
		"Content-Disposition",
		"X-Bundle-SHA256",
		"X-Bundle-Digest-Alg",
		"X-Bundle-Digest",
		"X-Audit-Export-Signature-Version",
		"X-Provenance-SHA256",
		"X-Provenance-Signature",
		"X-Provenance-Signature-Version",
	} {
		if !strings.Contains(expose, want) {
			t.Fatalf("expected %s in CORS expose headers, got %q", want, expose)
		}
	}
}

func TestDevelopmentCORSAllowsLANAndConfiguredWebPublicURL(t *testing.T) {
	router := NewRouter(config.Config{AppEnv: "development", WebPublicURL: "http://10.0.0.8:5173"})

	lanSameHost := httptest.NewRequest(http.MethodOptions, "/api/v1/knowledge-bases", nil)
	lanSameHost.Host = "192.168.6.45:8082"
	lanSameHost.Header.Set("Origin", "http://192.168.6.45:5173")
	lanResp := httptest.NewRecorder()
	router.ServeHTTP(lanResp, lanSameHost)
	if got := lanResp.Header().Get("Access-Control-Allow-Origin"); got != "http://192.168.6.45:5173" {
		t.Fatalf("expected same-host LAN CORS origin, got %q", got)
	}

	configured := httptest.NewRequest(http.MethodOptions, "/api/v1/knowledge-bases", nil)
	configured.Host = "192.168.6.45:8082"
	configured.Header.Set("Origin", "http://10.0.0.8:5173")
	configuredResp := httptest.NewRecorder()
	router.ServeHTTP(configuredResp, configured)
	if got := configuredResp.Header().Get("Access-Control-Allow-Origin"); got != "http://10.0.0.8:5173" {
		t.Fatalf("expected configured WEB_PUBLIC_URL CORS origin, got %q", got)
	}

	evil := httptest.NewRequest(http.MethodOptions, "/api/v1/knowledge-bases", nil)
	evil.Host = "192.168.6.45:8082"
	evil.Header.Set("Origin", "https://evil.example:5173")
	evilResp := httptest.NewRecorder()
	router.ServeHTTP(evilResp, evil)
	if got := evilResp.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("evil origin must not receive CORS allow header, got %q", got)
	}

	prodRouter := NewRouter(config.Config{AppEnv: "production", WebPublicURL: "https://app.example.com"})
	prodResp := httptest.NewRecorder()
	prodRouter.ServeHTTP(prodResp, lanSameHost)
	if got := prodResp.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("production router must not emit dev CORS allow header, got %q", got)
	}
	if got := prodResp.Header().Get("Access-Control-Allow-Headers"); got != "" {
		t.Fatalf("disallowed origin must not receive Access-Control-Allow-Headers, got %q", got)
	}
	if got := prodResp.Header().Get("Access-Control-Allow-Methods"); got != "" {
		t.Fatalf("disallowed origin must not receive Access-Control-Allow-Methods, got %q", got)
	}

	prodAllowed := httptest.NewRequest(http.MethodOptions, "/api/v1/knowledge-bases", nil)
	prodAllowed.Header.Set("Origin", "https://app.example.com")
	prodAllowedResp := httptest.NewRecorder()
	prodRouter.ServeHTTP(prodAllowedResp, prodAllowed)
	if prodAllowedResp.Code != http.StatusNoContent {
		t.Fatalf("production preflight status = %d, want 204", prodAllowedResp.Code)
	}
	if got := prodAllowedResp.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("production configured WebPublicURL CORS origin = %q, want https://app.example.com", got)
	}
	if got := prodAllowedResp.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("production CORS credentials = %q, want true", got)
	}
}

func TestPanicRecoveryLogsStackTrace(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	router := NewRouterWithLogger(config.Config{AppEnv: "test"}, logger)
	router.GET("/boom", func(c *gin.Context) {
		panic("kaboom")
	})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boom", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("panic status = %d, want 500", rec.Code)
	}
	logged := output.String()
	if !strings.Contains(logged, `"msg":"http_panic"`) || !strings.Contains(logged, `"stack":`) || !strings.Contains(logged, "TestPanicRecoveryLogsStackTrace") {
		t.Fatalf("panic log missing stack trace: %s", logged)
	}
}

func TestReadinessMultiHostPostgresAndLiveRedisChecks(t *testing.T) {
	pgAddr := startTCPProbe(t)
	s3Addr := startTCPProbe(t)
	docAddr := startTCPProbe(t)

	cfg := config.Config{
		AppEnv:              "development",
		DatabaseURL:         "postgres://rag:pass@127.0.0.1:1," + pgAddr + "/rag?sslmode=disable",
		S3Endpoint:          s3Addr,
		DocreaderAddr:       docAddr,
		RedisSentinelAddrs:  []string{"127.0.0.1:1"},
		RedisSentinelMaster: "rag-primary",
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	router := NewRouterWithChecks(cfg, logger, nil, ReadinessChecks{
		Redis: func(context.Context) string {
			return "ok"
		},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 when multi-host PG reaches second host and live Redis check is ok, got %d body=%s", rec.Code, rec.Body.String())
	}

	downRouter := NewRouterWithChecks(cfg, logger, nil, ReadinessChecks{
		Redis: func(context.Context) string {
			return "unreachable"
		},
	})
	downRec := httptest.NewRecorder()
	downRouter.ServeHTTP(downRec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if downRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when live Redis check returns unreachable, got %d body=%s", downRec.Code, downRec.Body.String())
	}

	redisAddr := startTCPProbe(t)
	fallbackCfg := cfg
	fallbackCfg.RedisSentinelAddrs = nil
	fallbackCfg.RedisSentinelMaster = ""
	fallbackCfg.RedisAddr = redisAddr
	fallbackRouter := NewRouterWithChecks(fallbackCfg, logger, nil, ReadinessChecks{
		Redis: func(context.Context) string { return "" },
	})
	fallbackRec := httptest.NewRecorder()
	fallbackRouter.ServeHTTP(fallbackRec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if fallbackRec.Code != http.StatusOK {
		t.Fatalf("expected empty live Redis check to fall back to TCP probe and return 200, got %d body=%s", fallbackRec.Code, fallbackRec.Body.String())
	}
}
