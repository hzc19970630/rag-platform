package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
)

// ReadinessCheck reports the live state of the database and the object store.
type ReadinessCheck func(ctx context.Context) (database, objects string)

// ReadinessChecks bundles live backend probes used by /readyz.
type ReadinessChecks struct {
	DatabaseObjects ReadinessCheck
	Redis           func(ctx context.Context) string
}

func NewRouter(cfg config.Config) *gin.Engine {
	return NewRouterWithLogger(cfg, slog.Default())
}

func NewRouterWithLogger(cfg config.Config, logger *slog.Logger) *gin.Engine {
	return NewRouterWithMetrics(cfg, logger, observability.New())
}

// NewRouterWithMetrics is the composition-root constructor: the request
// middleware and the application services must record into the same registry.
func NewRouterWithMetrics(cfg config.Config, logger *slog.Logger, registry *observability.Registry) *gin.Engine {
	return NewRouterWithReadiness(cfg, logger, registry, nil)
}

// NewRouterWithReadiness wires /readyz to real database and bucket checks. A
// nil check keeps the TCP-only behavior used by tests and lightweight builds.
func NewRouterWithReadiness(cfg config.Config, logger *slog.Logger, registry *observability.Registry, check ReadinessCheck) *gin.Engine {
	return NewRouterWithChecks(cfg, logger, registry, ReadinessChecks{DatabaseObjects: check})
}

// NewRouterWithChecks wires /readyz to live database, object-store, and Redis/Sentinel probes.
func NewRouterWithChecks(cfg config.Config, logger *slog.Logger, registry *observability.Registry, liveChecks ReadinessChecks) *gin.Engine {
	if cfg.AppEnv == "production" {
		gin.SetMode(gin.ReleaseMode)
	}

	r := gin.New()
	if err := r.SetTrustedProxies(cfg.TrustedProxies); err != nil {
		// Validation rejects malformed entries at startup; a router built from a
		// raw Config still fails closed instead of trusting every peer.
		logger.Error("trusted_proxies_invalid", "error", err)
		_ = r.SetTrustedProxies(nil)
	}
	r.Use(gin.CustomRecovery(func(c *gin.Context, recovered any) {
		logger.Error("http_panic", "path", c.Request.URL.Path, "panic", recovered, "stack", string(debug.Stack()))
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "internal_server_error"})
	}), securityHeadersMiddleware(), requestIDMiddleware(), tracingMiddleware(), corsMiddleware(cfg), requestLogger(logger), metricsMiddleware(registry), csrfProtection(cfg), requestBodyLimitForConfig(cfg, maxJSONRequestBodyBytes), requestDeadline(cfg))

	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
	r.GET("/readyz", func(c *gin.Context) {
		checks := map[string]string{
			"docreader": probeTCP(cfg.DocreaderAddr),
		}
		if liveChecks.Redis != nil {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 800*time.Millisecond)
			status := strings.TrimSpace(liveChecks.Redis(ctx))
			cancel()
			if status != "" {
				checks["redis"] = readinessStatus(status)
			} else {
				checks["redis"] = probeTCPAddrs(cfg.RedisProbeAddrs())
			}
		} else {
			checks["redis"] = probeTCPAddrs(cfg.RedisProbeAddrs())
		}
		if liveChecks.DatabaseObjects != nil {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 800*time.Millisecond)
			database, objects := liveChecks.DatabaseObjects(ctx)
			cancel()
			checks["postgres"] = readinessStatus(database)
			checks["minio"] = readinessStatus(objects)
		} else {
			checks["postgres"] = probeTCP(cfg.DatabaseURL)
			checks["minio"] = probeTCP(cfg.S3Endpoint)
		}
		ready := true
		for _, result := range checks {
			if result != "ok" {
				ready = false
				break
			}
		}

		status := "ok"
		code := http.StatusOK
		if !ready {
			status = "not_ready"
			code = http.StatusServiceUnavailable
		}
		c.JSON(code, gin.H{
			"status":            status,
			"app_env":           cfg.AppEnv,
			"checks":            checks,
			"parser_sandbox":    cfg.ParserSandbox,
			"supported_formats": cfg.SupportedFormats,
		})
	})

	v1 := r.Group("/api/v1")
	v1.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok", "version": "v1"})
	})

	return r
}

func requestIDMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		requestID := sanitizeHeaderValue(c.GetHeader("X-Request-ID"), 128)
		if requestID == "" {
			requestID = newRequestID()
			c.Request.Header.Set("X-Request-ID", requestID)
		} else if requestID != c.GetHeader("X-Request-ID") {
			c.Request.Header.Set("X-Request-ID", requestID)
		}
		c.Header("X-Request-ID", requestID)
		c.Next()
	}
}

func newRequestID() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	return "req-" + hex.EncodeToString(raw[:])
}

func corsMiddleware(cfg config.Config) gin.HandlerFunc {
	allowHeaders := "Content-Type, Idempotency-Key, X-Request-ID, X-Trace-ID, Authorization, X-MCP-Tool, X-MCP-Client, Mcp-Session-Id, MCP-Protocol-Version, Last-Event-ID"
	if cfg.Auth.DevAuthEnabled && (cfg.AppEnv == "development" || cfg.AppEnv == "test") {
		allowHeaders = "Content-Type, Idempotency-Key, X-Dev-User-ID, X-Dev-Tenant-ID, X-Request-ID, X-Trace-ID, Authorization, X-MCP-Tool, X-MCP-Client, Mcp-Session-Id, MCP-Protocol-Version, Last-Event-ID"
	}
	return func(c *gin.Context) {
		origin := c.GetHeader("Origin")
		if origin != "" {
			c.Header("Vary", "Origin")
		}
		if origin != "" && corsOriginAllowed(origin, c.Request.Host, cfg) {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Access-Control-Allow-Credentials", "true")
			c.Header("Access-Control-Allow-Headers", allowHeaders)
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			c.Header("Access-Control-Expose-Headers", "Content-Disposition, X-Bundle-SHA256, X-Bundle-Digest-Alg, X-Bundle-Digest, X-Request-ID, X-Trace-ID, Mcp-Session-Id, X-Audit-Export-SHA256, X-Audit-Export-Digest-Alg, X-Audit-Export-Digest, X-Audit-Export-Signature, X-Audit-Export-Algorithm, X-Audit-Export-Signature-Version, X-Audit-Export-Key-ID, X-Audit-Export-Count, X-Audit-Chain-Head-Seq, X-Audit-Chain-Head-Hash, X-Audit-Export-Truncated, X-Provenance-Format, X-Provenance-SHA256, X-Provenance-Digest-Alg, X-Provenance-Digest, X-Provenance-Signature, X-Provenance-Algorithm, X-Provenance-Signature-Version, X-Provenance-Key-ID, X-Provenance-Node-Count, X-Provenance-Generated-At")
		}
		if c.Request.Method == http.MethodOptions {
			c.Status(http.StatusNoContent)
			c.Abort()
			return
		}
		c.Next()
	}
}

// maxJSONRequestBodyBytes bounds every non-multipart request body. JSON
// payloads (queries, overrides, membership changes) are small; without a cap an
// authenticated client can make the server buffer or decode an arbitrary body.
// Uploads are multipart and enforce their own limit against MaxFileBytes.
const maxJSONRequestBodyBytes = 1 << 20

// maxMultipartEnvelopeBytes is the allowance for multipart boundaries and small
// text fields on top of the configured file-size cap.
const maxMultipartEnvelopeBytes = 1 << 20

// documentUploadPath is the only route that accepts multipart bodies. The
// global JSON cap skips it by matched route, not by Content-Type: the header is
// caller-controlled, so trusting it would let a forged multipart request bypass
// the cap on any JSON endpoint.
const (
	documentUploadPath = "/knowledge-bases/:id/documents"
	uploadPartPath     = "/uploads/:id/parts/:part"
	mcpRemotePath      = "/mcp"
	mcpRemoteSSEPath   = "/mcp/sse"
)

// requestBodyLimit replaces the body with a MaxBytesReader so over-limit reads
// fail with *http.MaxBytesError, which writeError maps to 413.
func requestBodyLimit(limit int64) gin.HandlerFunc {
	return requestBodyLimitForConfig(config.Config{}, limit)
}

func requestBodyLimitForConfig(cfg config.Config, limit int64) gin.HandlerFunc {
	mcpLimit := limit
	if cfg.MCP.WriteMaxUploadBytes > 0 {
		candidate := cfg.MCP.WriteMaxUploadBytes + (512 << 10)
		if candidate > mcpLimit {
			mcpLimit = candidate
		}
	}
	return func(c *gin.Context) {
		if c.Request.Body == nil ||
			(c.Request.Method == http.MethodPost && c.FullPath() == "/api/v1"+documentUploadPath) ||
			(c.Request.Method == http.MethodPut && c.FullPath() == "/api/v1"+uploadPartPath) {
			c.Next()
			return
		}
		effectiveLimit := limit
		if c.Request.Method == http.MethodPost && (c.FullPath() == "/api/v1"+mcpRemotePath || c.FullPath() == "/api/v1"+mcpRemoteSSEPath) {
			effectiveLimit = mcpLimit
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, effectiveLimit)
		c.Next()
	}
}

// requestDeadline puts a context deadline on handler execution so a stalled
// database, object store or model call cannot pin a request (and the tenant
// transaction it holds) forever. SSE answers carry their own tail timeout and a
// user-facing cancel, so they run without this deadline; uploads and file
// transfers get transport-sized budgets instead of the default.
func requestDeadline(cfg config.Config) gin.HandlerFunc {
	// Env parsing rejects non-positive values; a hand-built Config (tests,
	// embedders) still fails closed on the production default rather than
	// silently running without a deadline.
	defaultBudget := time.Duration(cfg.RequestTimeoutSeconds) * time.Second
	if defaultBudget <= 0 {
		defaultBudget = time.Minute
	}
	return func(c *gin.Context) {
		budget, ok := routeDeadline(c.Request.Method, c.FullPath())
		if !ok {
			budget = defaultBudget
		}
		// A proxy part is bounded by the body-read window: it can be a large
		// file on a slow link, and the next part retries independently.
		if c.Request.Method == http.MethodPut && c.FullPath() == "/api/v1"+uploadPartPath {
			budget = time.Duration(cfg.HTTPReadTimeoutSeconds) * time.Second
			if budget <= 0 {
				budget = uploadDeadline
			}
		}
		if c.Request.Method == http.MethodPost && (c.FullPath() == "/api/v1"+mcpRemotePath || c.FullPath() == "/api/v1"+mcpRemoteSSEPath) {
			budget = time.Duration(cfg.MCP.RemoteToolTimeoutSeconds) * time.Second
			if budget <= 0 {
				budget = 180 * time.Second
			}
		}
		if budget <= 0 {
			c.Next()
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), budget)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

const (
	// uploadDeadline matches the API server's five-minute body-read window.
	uploadDeadline = 5 * time.Minute
	// exportDeadline covers compliance/provenance/eDiscovery archive exports.
	exportDeadline = 5 * time.Minute
	// transferDeadline covers preview/download blobs and export-style scans.
	transferDeadline = 2 * time.Minute
)

var routeDeadlines = map[string]time.Duration{
	"POST /api/v1" + documentUploadPath:                uploadDeadline,
	"POST /api/v1/uploads/:id/complete":                transferDeadline,
	"GET /api/v1/documents/:id/preview":                transferDeadline,
	"POST /api/v1/documents/:id/pages/:page/ocr-retry": transferDeadline,
	"GET /api/v1/audit":                                transferDeadline,
	"POST /api/v1/audit/verify":                        transferDeadline,
	"GET /api/v1/audit/export":                         transferDeadline,
	"POST /api/v1/compliance/kms/rotate-credentials":   transferDeadline,
	"POST /api/v1/ops/reconcile":                       transferDeadline,
	"GET /api/v1/ediscovery/exports/:id/download":      exportDeadline,
	"GET /api/v1/access-reviews/export":                exportDeadline,
	"GET /api/v1/provenance/answers/:messageId/export": exportDeadline,
	"GET /api/v1/provenance/snapshots":                 transferDeadline,
}

// routeDeadline returns the budget for one method+route. A zero budget with ok
// set means "exempt". Matching by route template keeps the decision independent
// of the concrete URL while c.FullPath() is available to global middleware.
func routeDeadline(method, path string) (time.Duration, bool) {
	switch {
	case method == http.MethodPost && path == "/api/v1"+conversationSessionsPath+answerMessagePath,
		method == http.MethodGet && path == "/api/v1/requests/:requestID/events",
		method == http.MethodPost && path == openaiChatCompletionsFullPath,
		method == http.MethodGet && path == "/api/v1"+mcpRemotePath,
		method == http.MethodGet && path == "/api/v1"+mcpRemoteSSEPath:
		return 0, true
	}
	budget, ok := routeDeadlines[method+" "+path]
	return budget, ok
}

// metricsMiddleware records request count and latency. c.FullPath() is the
// route template rather than the concrete URL, so metric cardinality stays
// bounded no matter how many document ids are requested.
func metricsMiddleware(registry *observability.Registry) gin.HandlerFunc {
	if registry == nil {
		registry = observability.New()
	}
	return func(c *gin.Context) {
		started := time.Now()
		c.Next()
		path := c.FullPath()
		if path == "" {
			path = "unmatched"
		}
		registry.Inc("http_requests_total", observability.Labels("method", c.Request.Method, "path", path, "status", strconv.Itoa(c.Writer.Status())))
		registry.Observe("http_request_duration_ms", time.Since(started), observability.Labels("method", c.Request.Method, "path", path))
	}
}

func requestLogger(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		started := time.Now()
		c.Next()
		fields := []any{
			"method", c.Request.Method,
			"path", c.Request.URL.Path,
			"status", c.Writer.Status(),
			"duration_ms", time.Since(started).Milliseconds(),
		}
		// Correlation fields are read after c.Next() because authentication
		// resolves the principal; unauthenticated requests carry no tenant.
		if requestID := strings.TrimSpace(c.GetHeader("X-Request-ID")); requestID != "" {
			fields = append(fields, "request_id", requestID)
		}
		if access := accessContext(c); access.Principal.TenantID != "" {
			fields = append(fields, "tenant_id", access.Principal.TenantID)
		}
		if traceID := observability.TraceID(c.Request.Context()); traceID != "" {
			fields = append(fields, "trace_id", traceID)
		}
		logger.Info("http_request", fields...)
	}
}

func readinessStatus(status string) string {
	if strings.TrimSpace(status) == "" {
		return "unreachable"
	}
	return status
}

func probeTCPAddrs(addrs []string) string {
	if len(addrs) == 0 {
		return "not_configured"
	}
	lastStatus := "unreachable"
	for _, addr := range addrs {
		status := probeTCP(addr)
		if status == "ok" {
			return "ok"
		}
		if status != "not_configured" {
			lastStatus = status
		}
	}
	return lastStatus
}

// extractProbeTarget normalizes bare host:port values, standard URLs, and gRPC
// resolver target strings (such as dns:///host:port, dns://authority/host:port,
// dns:host:port, passthrough:///host:port, passthrough:host:port, and
// ipv4:/ipv6: endpoints) into a TCP dial target. An empty return value for a
// non-empty input indicates an invalid target.
func extractProbeTarget(raw string) string {
	address := strings.TrimSpace(raw)
	if address == "" {
		return ""
	}
	lower := strings.ToLower(address)
	switch {
	case strings.HasPrefix(lower, "dns://"):
		rest := address[len("dns://"):]
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			// In gRPC dns://[authority]/endpoint syntax, a missing slash after
			// authority leaves no service endpoint (the segment is only the DNS
			// authority, never the target host).
			return ""
		}
		return strings.Trim(strings.TrimSpace(rest[slash+1:]), "/")
	case strings.HasPrefix(lower, "dns:"):
		return strings.Trim(strings.TrimSpace(address[len("dns:"):]), "/")
	case strings.HasPrefix(lower, "passthrough://"):
		rest := address[len("passthrough://"):]
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			return ""
		}
		return strings.Trim(strings.TrimSpace(rest[slash+1:]), "/")
	case strings.HasPrefix(lower, "passthrough:"):
		return strings.Trim(strings.TrimSpace(address[len("passthrough:"):]), "/")
	case strings.HasPrefix(lower, "ipv4:"):
		return strings.TrimSpace(address[len("ipv4:"):])
	case strings.HasPrefix(lower, "ipv6:"):
		return strings.TrimSpace(address[len("ipv6:"):])
	}
	if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return address
}

func probeTCP(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "not_configured"
	}
	address := extractProbeTarget(raw)
	if address == "" {
		return "invalid_address"
	}
	if strings.Contains(address, ",") {
		return probeTCPAddrs(strings.Split(address, ","))
	}
	if !strings.Contains(address, ":") {
		return "invalid_address"
	}

	conn, err := net.DialTimeout("tcp", address, 800*time.Millisecond)
	if err != nil {
		return "unreachable"
	}
	_ = conn.Close()
	return "ok"
}
