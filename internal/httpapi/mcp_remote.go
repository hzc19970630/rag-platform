package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	configassets "github.com/hzc19970630/rag-platform/config"
	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/ops"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/transport/mcpserver"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpHeaderSessionID      = "Mcp-Session-Id"
	mcpMaxResourceCountPage = 5
	mcpInternalMetaHeader   = "X-Rag-Mcp-Req-Meta"
)

type mcpRequestMeta struct {
	Principal authz.Principal
	RequestID string
	IPAddress string
	UserAgent string
}

var mcpRequestMetaStore sync.Map

func attachMCPRequestMeta(req *http.Request, authInfo mcpRemoteAuth) (*http.Request, func()) {
	nonce := newMCPRequestID()
	mcpRequestMetaStore.Store(nonce, mcpRequestMeta{
		Principal: authInfo.Principal,
		RequestID: authInfo.Principal.RequestID,
		IPAddress: authInfo.Principal.IPAddress,
		UserAgent: authInfo.Principal.UserAgent,
	})
	cloned := req.Clone(context.WithValue(req.Context(), mcpRemoteAuthCtxKey{}, authInfo))
	cloned.Header.Set(mcpInternalMetaHeader, nonce)
	if authInfo.Principal.RequestID != "" {
		cloned.Header.Set("X-Request-ID", authInfo.Principal.RequestID)
	}
	return cloned, func() { mcpRequestMetaStore.Delete(nonce) }
}

type mcpRemoteAuthCtxKey struct{}
type mcpCallPrincipalCtxKey struct{}

type mcpRemoteAuth struct {
	Principal authz.Principal
	RawToken  string
	RequestID string
	OwnerKey  string
	Transport string
}

// RegisterMCPRemoteRoutes mounts the hosted Streamable HTTP (/api/v1/mcp) and
// legacy SSE (/api/v1/mcp/sse) MCP endpoints. Authentication requires an
// explicit Bearer token (API key or session bearer) on every request; cookies
// and dev headers are never accepted.
func RegisterMCPRemoteRoutes(api *gin.RouterGroup, cfg config.Config, deps MCPRemoteDeps, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	registry := resolveMCPPromptRegistry(deps.Prompts)
	sessionTimeout := time.Duration(cfg.MCP.RemoteSessionTimeoutSeconds) * time.Second
	if sessionTimeout <= 0 {
		sessionTimeout = 30 * time.Minute
	}
	maxSessions := cfg.MCP.RemoteMaxSessions
	if maxSessions <= 0 {
		maxSessions = 256
	}
	maxPerTenant := cfg.MCP.RemoteMaxSessionsPerTenant
	if maxPerTenant <= 0 {
		maxPerTenant = 32
	}
	maxBodyBytes := int64(maxJSONRequestBodyBytes)
	if cfg.MCP.WriteMaxUploadBytes > 0 {
		if candidate := cfg.MCP.WriteMaxUploadBytes + (512 << 10); candidate > maxBodyBytes {
			maxBodyBytes = candidate
		}
	}

	guard := newRemoteSessionGuard(maxSessions, maxPerTenant, sessionTimeout)

	getServer := func(transportPath string) func(*http.Request) *mcp.Server {
		return func(r *http.Request) *mcp.Server {
			authInfo, ok := r.Context().Value(mcpRemoteAuthCtxKey{}).(mcpRemoteAuth)
			if !ok || authInfo.RawToken == "" {
				return nil
			}
			backend := &inProcessMCPBackend{
				cfg:           cfg,
				deps:          deps,
				rawToken:      authInfo.RawToken,
				basePrincipal: authInfo.Principal,
				transportPath: transportPath,
			}
			return mcpserver.New(backend, registry, backend.hooks())
		}
	}

	streamable := mcp.NewStreamableHTTPHandler(getServer("/api/v1"+mcpRemotePath), &mcp.StreamableHTTPOptions{
		Stateless:                  cfg.MCP.RemoteStateless,
		Logger:                     logger,
		EventStore:                 mcp.NewMemoryEventStore(nil),
		SessionTimeout:             sessionTimeout,
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        maxBodyBytes,
	})

	sseHandler := mcp.NewSSEHandler(getServer("/api/v1"+mcpRemoteSSEPath), &mcp.SSEOptions{
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        maxBodyBytes,
	})

	authMW := mcpRemoteAuthMiddleware(cfg, deps)

	handleStreamable := func(c *gin.Context) {
		authInfo, ok := remoteAuthFromContext(c)
		if !ok {
			writeError(c, apperror.ErrUnauthenticated)
			return
		}
		authInfo.Transport = "/api/v1" + mcpRemotePath
		req, releaseMeta := attachMCPRequestMeta(c.Request, authInfo)
		defer releaseMeta()
		sessionID := strings.TrimSpace(c.GetHeader(mcpHeaderSessionID))

		if !cfg.MCP.RemoteStateless {
			if sessionID != "" {
				if mismatch := guard.checkOwner(sessionID, authInfo.OwnerKey); mismatch {
					writeError(c, apperror.ErrForbidden)
					return
				}
			} else if c.Request.Method == http.MethodPost {
				if !guard.reserveSlot(authInfo.Principal.TenantID) {
					writeRateLimited(c, 5*time.Second)
					return
				}
				var bound atomic.Bool
				bindOnce := func(id string) {
					if id == "" {
						return
					}
					if bound.CompareAndSwap(false, true) {
						guard.bindStreamableSlot(id, authInfo.Principal.TenantID, authInfo.OwnerKey)
					}
				}
				defer func() {
					if !bound.Load() {
						if sid := strings.TrimSpace(c.Writer.Header().Get(mcpHeaderSessionID)); sid != "" {
							bindOnce(sid)
						} else {
							guard.releaseSlot(authInfo.Principal.TenantID, "")
						}
					}
				}()
				capture := &streamableSessionCaptureWriter{
					ResponseWriter: c.Writer,
					onSessionID:    bindOnce,
				}
				streamable.ServeHTTP(capture, req)
				return
			}
		}

		streamable.ServeHTTP(c.Writer, req)

		if !cfg.MCP.RemoteStateless && c.Request.Method == http.MethodDelete && sessionID != "" {
			guard.remove(sessionID)
		}
	}

	handleSSE := func(c *gin.Context) {
		authInfo, ok := remoteAuthFromContext(c)
		if !ok {
			writeError(c, apperror.ErrUnauthenticated)
			return
		}
		authInfo.Transport = "/api/v1" + mcpRemoteSSEPath
		req, releaseMeta := attachMCPRequestMeta(c.Request, authInfo)
		defer releaseMeta()

		if c.Request.Method == http.MethodPost {
			sessionID := strings.TrimSpace(c.Query("sessionid"))
			if sessionID != "" && guard.checkOwner(sessionID, authInfo.OwnerKey) {
				writeError(c, apperror.ErrForbidden)
				return
			}
			sseHandler.ServeHTTP(c.Writer, req)
			return
		}

		// GET opens a long-lived SSE stream; reserve a tenant/global session slot
		// up front and pin the emitted sessionid to the authenticated caller.
		if !guard.reserveSlot(authInfo.Principal.TenantID) {
			writeRateLimited(c, 5*time.Second)
			return
		}
		var capturedMu sync.Mutex
		var capturedSessionID string
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() {
				capturedMu.Lock()
				sid := capturedSessionID
				capturedMu.Unlock()
				guard.releaseSlot(authInfo.Principal.TenantID, sid)
			})
		}
		defer release()

		capture := &sseSessionCaptureWriter{
			ResponseWriter: c.Writer,
			onSessionID: func(id string) {
				capturedMu.Lock()
				capturedSessionID = id
				capturedMu.Unlock()
				guard.bindReservedSlot(id, authInfo.Principal.TenantID, authInfo.OwnerKey)
			},
		}
		sseHandler.ServeHTTP(capture, req)
	}

	mcpGroup := api.Group(mcpRemotePath)
	mcpGroup.Use(authMW)
	mcpGroup.POST("", handleStreamable)
	mcpGroup.GET("", handleStreamable)
	mcpGroup.DELETE("", handleStreamable)
	mcpGroup.GET("/sse", handleSSE)
	mcpGroup.POST("/sse", handleSSE)
}

func mcpRemoteAuthMiddleware(cfg config.Config, deps MCPRemoteDeps) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !cfg.MCP.RemoteEnabled {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if origin := strings.TrimSpace(c.GetHeader("Origin")); origin != "" && !requestOriginAllowed(c, cfg) {
			writeError(c, apperror.ErrForbidden)
			return
		}
		if deps.Identity == nil {
			writeError(c, apperror.ErrUnauthenticated)
			return
		}
		rawToken := bearerToken(c)
		if rawToken == "" {
			c.Header("WWW-Authenticate", `Bearer realm="rag-platform-mcp"`)
			writeError(c, apperror.ErrUnauthenticated)
			return
		}
		requestID := strings.TrimSpace(c.GetHeader("X-Request-ID"))
		principal, err := resolveCredential(c, deps.Identity, rawToken)
		if err != nil {
			if errors.Is(err, apperror.ErrUnauthenticated) {
				c.Header("WWW-Authenticate", `Bearer realm="rag-platform-mcp"`)
			}
			writeError(c, err)
			return
		}
		principal = withRequestMetadata(c, principal, requestID)
		if principal.MustChangePassword {
			writeError(c, apperror.ErrPasswordChangeRequired)
			return
		}
		if deps.Limiter != nil {
			if !deps.Limiter.Allow(principal.TenantID) {
				writeRateLimited(c, deps.Limiter.RetryAfter())
				return
			}
			if principal.CredentialType == "api_key" && principal.APIKeyRateLimitPerMinute > 0 {
				if allowed, retryAfter := deps.Limiter.AllowWithLimit("apikey:"+principal.CredentialID, principal.APIKeyRateLimitPerMinute); !allowed {
					writeRateLimited(c, retryAfter)
					return
				}
			}
		}
		c.Set(accessContextKey, authz.AccessContext{Principal: principal, RequestID: requestID})
		c.Set("mcp_remote_auth", mcpRemoteAuth{
			Principal: principal,
			RawToken:  rawToken,
			RequestID: requestID,
			OwnerKey:  mcpSessionOwnerKey(principal),
		})
		ctx := tenantdb.WithTenant(c.Request.Context(), principal.TenantID)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

func remoteAuthFromContext(c *gin.Context) (mcpRemoteAuth, bool) {
	raw, exists := c.Get("mcp_remote_auth")
	if !exists {
		return mcpRemoteAuth{}, false
	}
	info, ok := raw.(mcpRemoteAuth)
	return info, ok
}

func mcpSessionOwnerKey(principal authz.Principal) string {
	return principal.TenantID + "|" + principal.CredentialType + "|" + principal.CredentialID + "|" + principal.SubjectID
}

// remoteSessionGuard enforces bounded global/per-tenant remote MCP session
// capacity and pins every session ID to its creating tenant + credential so a
// second tenant or API key can never hijack an open Streamable HTTP or SSE
// session. All operations are O(1) except bounded expired-session sweeping
// (capped at maxSessions).
type remoteSessionGuard struct {
	mu           sync.Mutex
	maxGlobal    int
	maxPerTenant int
	timeout      time.Duration
	sessions     map[string]remoteSessionEntry
	tenantCount  map[string]int
	reserved     int
	now          func() time.Time
}

type remoteSessionEntry struct {
	tenantID string
	ownerKey string
	lastSeen time.Time
	slotHeld bool
}

func newRemoteSessionGuard(maxGlobal, maxPerTenant int, timeout time.Duration) *remoteSessionGuard {
	return &remoteSessionGuard{
		maxGlobal:    maxGlobal,
		maxPerTenant: maxPerTenant,
		timeout:      timeout,
		sessions:     make(map[string]remoteSessionEntry),
		tenantCount:  make(map[string]int),
		now:          time.Now,
	}
}

func (g *remoteSessionGuard) sweepLocked(now time.Time) {
	if g.timeout <= 0 {
		return
	}
	for id, entry := range g.sessions {
		if entry.slotHeld {
			// Active SSE stream; released explicitly when the GET exits.
			continue
		}
		if now.Sub(entry.lastSeen) > g.timeout {
			delete(g.sessions, id)
			g.decrementTenantLocked(entry.tenantID)
		}
	}
}

func (g *remoteSessionGuard) decrementTenantLocked(tenantID string) {
	if count := g.tenantCount[tenantID]; count <= 1 {
		delete(g.tenantCount, tenantID)
	} else {
		g.tenantCount[tenantID] = count - 1
	}
}

// checkOwner fails closed and returns true when sessionID is unknown or
// registered to a different owner.
func (g *remoteSessionGuard) checkOwner(sessionID, ownerKey string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	g.sweepLocked(now)
	entry, ok := g.sessions[sessionID]
	if !ok {
		return true
	}
	if entry.ownerKey != ownerKey {
		return true
	}
	entry.lastSeen = now
	g.sessions[sessionID] = entry
	return false
}

func (g *remoteSessionGuard) remove(sessionID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if entry, ok := g.sessions[sessionID]; ok {
		delete(g.sessions, sessionID)
		g.decrementTenantLocked(entry.tenantID)
	}
}

func (g *remoteSessionGuard) reserveSlot(tenantID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sweepLocked(g.now())
	if len(g.sessions)+g.reserved >= g.maxGlobal {
		return false
	}
	if g.tenantCount[tenantID] >= g.maxPerTenant {
		return false
	}
	g.reserved++
	g.tenantCount[tenantID]++
	return true
}

func (g *remoteSessionGuard) bindReservedSlot(sessionID, tenantID, ownerKey string) {
	if sessionID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reserved > 0 {
		g.reserved--
	}
	g.sessions[sessionID] = remoteSessionEntry{
		tenantID: tenantID,
		ownerKey: ownerKey,
		lastSeen: g.now(),
		slotHeld: true,
	}
}

func (g *remoteSessionGuard) bindStreamableSlot(sessionID, tenantID, ownerKey string) {
	if sessionID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reserved > 0 {
		g.reserved--
	}
	g.sessions[sessionID] = remoteSessionEntry{
		tenantID: tenantID,
		ownerKey: ownerKey,
		lastSeen: g.now(),
		slotHeld: false,
	}
}

func (g *remoteSessionGuard) releaseSlot(tenantID, sessionID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sessionID != "" {
		if entry, exists := g.sessions[sessionID]; exists {
			delete(g.sessions, sessionID)
			g.decrementTenantLocked(entry.tenantID)
		}
		return
	}
	if g.reserved > 0 {
		g.reserved--
	}
	g.decrementTenantLocked(tenantID)
}

// streamableSessionCaptureWriter binds the issued Mcp-Session-Id to its owner
// before flushing response headers to the client so an immediate follow-up
// request can never race session ownership enforcement.
type streamableSessionCaptureWriter struct {
	http.ResponseWriter
	onSessionID func(string)
	mu          sync.Mutex
	captured    bool
}

func (w *streamableSessionCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *streamableSessionCaptureWriter) Flush() {
	w.captureHeader()
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *streamableSessionCaptureWriter) captureHeader() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.captured {
		return
	}
	if sid := strings.TrimSpace(w.ResponseWriter.Header().Get(mcpHeaderSessionID)); sid != "" {
		w.captured = true
		if w.onSessionID != nil {
			w.onSessionID(sid)
		}
	}
}

func (w *streamableSessionCaptureWriter) WriteHeader(statusCode int) {
	w.captureHeader()
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *streamableSessionCaptureWriter) Write(p []byte) (int, error) {
	w.captureHeader()
	return w.ResponseWriter.Write(p)
}

// sseSessionCaptureWriter wraps Gin's ResponseWriter to capture the sessionid
// emitted in the initial SSE `endpoint` event while preserving streaming flush
// behavior via Unwrap/Flush.
type sseSessionCaptureWriter struct {
	http.ResponseWriter
	onSessionID func(string)
	captured    atomic.Bool
	mu          sync.Mutex
	buf         bytes.Buffer
}

func (w *sseSessionCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *sseSessionCaptureWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *sseSessionCaptureWriter) Write(p []byte) (int, error) {
	if !w.captured.Load() {
		w.mu.Lock()
		if !w.captured.Load() && w.buf.Len() < 1024 {
			w.buf.Write(p)
			if id := extractSSESessionID(w.buf.String()); id != "" {
				w.captured.Store(true)
				w.mu.Unlock()
				if w.onSessionID != nil {
					w.onSessionID(id)
				}
				return w.ResponseWriter.Write(p)
			}
		}
		w.mu.Unlock()
	}
	return w.ResponseWriter.Write(p)
}

func extractSSESessionID(chunk string) string {
	idx := strings.Index(chunk, "sessionid=")
	if idx < 0 {
		return ""
	}
	rest := chunk[idx+len("sessionid="):]
	end := strings.IndexAny(rest, "\r\n& ")
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}

func resolveMCPPromptRegistry(existing *prompts.Registry) *prompts.Registry {
	if existing != nil {
		return existing
	}
	sub, err := fs.Sub(configassets.PromptTemplates, "prompt_templates")
	if err != nil {
		return nil
	}
	reg, err := prompts.LoadFS(sub)
	if err != nil {
		return nil
	}
	return reg
}

// inProcessMCPBackend executes MCP operations directly against the domain
// services using the caller's live, re-authenticated principal.
type inProcessMCPBackend struct {
	cfg           config.Config
	deps          MCPRemoteDeps
	rawToken      string
	basePrincipal authz.Principal
	transportPath string
}

var _ mcpserver.Backend = (*inProcessMCPBackend)(nil)

// liveContext resolves the authenticated principal for one MCP operation.
// It first reuses the principal already verified by mcpRemoteAuthMiddleware for
// the active HTTP request (avoiding a duplicate DB credential lookup per call),
// falling back to re-authentication only when no per-request verified principal
// is attached (e.g., async legacy SSE delivery after POST returned 202).
func (b *inProcessMCPBackend) liveContext(ctx context.Context) (context.Context, authz.Principal, error) {
	if cached, ok := ctx.Value(mcpCallPrincipalCtxKey{}).(authz.Principal); ok && cached.TenantID != "" {
		return tenantdb.WithTenant(ctx, cached.TenantID), cached, nil
	}
	if verified, ok := verifiedRequestPrincipal(ctx); ok {
		if verified.MustChangePassword {
			return ctx, authz.Principal{}, mapDomainError(apperror.ErrPasswordChangeRequired)
		}
		return tenantdb.WithTenant(ctx, verified.TenantID), verified, nil
	}
	if b.deps.Identity == nil {
		return ctx, authz.Principal{}, mapDomainError(apperror.ErrUnauthenticated)
	}
	var principal authz.Principal
	var err error
	if strings.HasPrefix(b.rawToken, "rk_") {
		principal, err = b.deps.Identity.AuthenticateAPIKey(ctx, b.rawToken)
	} else {
		principal, err = b.deps.Identity.Authenticate(ctx, b.rawToken)
	}
	if err != nil {
		return ctx, authz.Principal{}, mapDomainError(err)
	}
	if principal.MustChangePassword {
		return ctx, authz.Principal{}, mapDomainError(apperror.ErrPasswordChangeRequired)
	}
	principal = b.withFreshRequestMetadata(ctx, principal)
	return tenantdb.WithTenant(ctx, principal.TenantID), principal, nil
}

func verifiedRequestPrincipal(ctx context.Context) (authz.Principal, bool) {
	if headers := mcpserver.RequestHeadersFromContext(ctx); headers != nil {
		if nonce := strings.TrimSpace(headers.Get(mcpInternalMetaHeader)); nonce != "" {
			if raw, ok := mcpRequestMetaStore.Load(nonce); ok {
				if meta, ok := raw.(mcpRequestMeta); ok && meta.Principal.TenantID != "" {
					return meta.Principal, true
				}
			}
		}
	}
	return authz.Principal{}, false
}

// withFreshRequestMetadata refreshes per-request RequestID, IPAddress, and
// UserAgent from the current HTTP request instead of reusing stale
// session-creation metadata from basePrincipal. Stateful Streamable HTTP and
// SSE sessions execute tool calls on the session context while carrying each
// incoming HTTP request's headers on RequestExtra.Header.
func (b *inProcessMCPBackend) withFreshRequestMetadata(ctx context.Context, principal authz.Principal) authz.Principal {
	reqPrincipal := b.basePrincipal
	if authInfo, ok := ctx.Value(mcpRemoteAuthCtxKey{}).(mcpRemoteAuth); ok {
		if authInfo.Principal.RequestID != "" {
			reqPrincipal.RequestID = authInfo.Principal.RequestID
		} else if authInfo.RequestID != "" {
			reqPrincipal.RequestID = authInfo.RequestID
		}
		if authInfo.Principal.IPAddress != "" {
			reqPrincipal.IPAddress = authInfo.Principal.IPAddress
		}
		if authInfo.Principal.UserAgent != "" {
			reqPrincipal.UserAgent = authInfo.Principal.UserAgent
		}
	}
	if headers := mcpserver.RequestHeadersFromContext(ctx); headers != nil {
		if nonce := strings.TrimSpace(headers.Get(mcpInternalMetaHeader)); nonce != "" {
			if raw, ok := mcpRequestMetaStore.Load(nonce); ok {
				if meta, ok := raw.(mcpRequestMeta); ok {
					if meta.RequestID != "" {
						reqPrincipal.RequestID = meta.RequestID
					}
					if meta.IPAddress != "" {
						reqPrincipal.IPAddress = meta.IPAddress
					}
					if meta.UserAgent != "" {
						reqPrincipal.UserAgent = meta.UserAgent
					}
					principal.RequestID = reqPrincipal.RequestID
					principal.IPAddress = reqPrincipal.IPAddress
					principal.UserAgent = reqPrincipal.UserAgent
					return principal
				}
			}
		}
		if reqID := sanitizeHeaderValue(headers.Get("X-Request-ID"), 128); reqID != "" {
			reqPrincipal.RequestID = reqID
		}
		if ua := sanitizeHeaderValue(headers.Get("User-Agent"), 512); ua != "" {
			reqPrincipal.UserAgent = ua
		}
	}
	principal.RequestID = reqPrincipal.RequestID
	principal.IPAddress = reqPrincipal.IPAddress
	principal.UserAgent = reqPrincipal.UserAgent
	return principal
}

func (b *inProcessMCPBackend) auditPrincipal(ctx context.Context) authz.Principal {
	principal := b.basePrincipal
	if cached, ok := ctx.Value(mcpCallPrincipalCtxKey{}).(authz.Principal); ok && cached.TenantID != "" {
		principal = cached
	}
	return b.withFreshRequestMetadata(ctx, principal)
}

func (b *inProcessMCPBackend) hooks() mcpserver.Hooks {
	return mcpserver.Hooks{
		// Rate limiting is already enforced once per HTTP request in
		// mcpRemoteAuthMiddleware (no double-charging); BeforeCall re-verifies
		// the credential once and attaches it to callCtx for O(1) reuse.
		BeforeCall: func(ctx context.Context, _, _ string) (context.Context, error) {
			nextCtx, principal, err := b.liveContext(ctx)
			if err != nil {
				return ctx, err
			}
			return context.WithValue(nextCtx, mcpCallPrincipalCtxKey{}, principal), nil
		},
		OnDenied: func(ctx context.Context, toolName string) {
			if b.deps.Authorization == nil {
				return
			}
			principal := b.auditPrincipal(ctx)
			auditCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), principal.TenantID), 2*time.Second)
			defer cancel()
			_ = b.deps.Authorization.RecordMCPToolDenied(auditCtx, principal, toolName, b.transportPath)
		},
		OnInvocation: func(ctx context.Context, ev mcpserver.InvocationEvent) {
			outcome := mcpOutcome(ev.StatusCode)
			if b.deps.Metrics != nil {
				metricTool := mcpMetricToolLabel(ev.ToolName)
				b.deps.Metrics.Inc("mcp_tool_calls_total", observability.Labels(
					"tool", metricTool,
					"status", strconv.Itoa(ev.StatusCode),
					"outcome", outcome,
				))
				b.deps.Metrics.Observe("mcp_tool_duration_ms", ev.Duration, observability.Labels("tool", metricTool))
			}
			principal := b.auditPrincipal(ctx)
			if b.deps.Ops == nil || principal.CredentialType != "api_key" || principal.CredentialID == "" {
				return
			}
			recordCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), principal.TenantID), 2*time.Second)
			defer cancel()
			_ = b.deps.Ops.RecordMCPInvocation(recordCtx, ops.MCPToolInvocationInput{
				TenantID:   principal.TenantID,
				APIKeyID:   principal.CredentialID,
				ActorID:    principal.SubjectID,
				ToolName:   sanitizeHeaderValue(ev.ToolName, 64),
				ClientName: sanitizeHeaderValue(ev.ClientName, 128),
				Method:     "MCP",
				Path:       b.transportPath,
				StatusCode: ev.StatusCode,
				Outcome:    outcome,
				ErrorCode:  ev.ErrorCode,
				DurationMS: ev.Duration.Milliseconds(),
				RequestID:  principal.RequestID,
				CreatedAt:  time.Now(),
			})
		},
	}
}

func (b *inProcessMCPBackend) LoadIdentity(ctx context.Context) (mcpserver.IdentityInfo, error) {
	if b.deps.Authorization == nil {
		return mcpserver.IdentityInfo{}, serviceUnavailableMCPError("authorization")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return mcpserver.IdentityInfo{}, err
	}
	scope, err := b.deps.Authorization.BuildScope(ctx, principal, authz.QueryTarget{})
	if err != nil {
		return mcpserver.IdentityInfo{}, mapDomainError(err)
	}
	return mcpserver.IdentityInfo{
		Available:           true,
		CredentialType:      principal.CredentialType,
		Capabilities:        append([]string(nil), scope.Capabilities...),
		AllowedMCPTools:     append([]string(nil), principal.APIKeyAllowedMCPTools...),
		ScopeKBIDs:          append([]string(nil), scope.KnowledgeBaseIDs...),
		WriteToolsEnabled:   b.cfg.MCP.WriteToolsEnabled,
		WriteMaxUploadBytes: b.cfg.MCP.WriteMaxUploadBytes,
	}, nil
}

func (b *inProcessMCPBackend) ListKnowledgeBases(ctx context.Context) (any, []mcpserver.KnowledgeBaseSummary, error) {
	if b.deps.KnowledgeBase == nil {
		return nil, nil, serviceUnavailableMCPError("knowledge_base")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	rows, err := b.deps.KnowledgeBase.List(ctx, principal)
	if err != nil {
		return nil, nil, mapDomainError(err)
	}
	items := make([]contract.KnowledgeBase, 0, len(rows))
	summaries := make([]mcpserver.KnowledgeBaseSummary, 0, len(rows))
	for _, row := range rows {
		items = append(items, views.KnowledgeBase(row))
		summaries = append(summaries, mcpserver.KnowledgeBaseSummary{
			ID:          row.ID,
			Name:        row.Name,
			Description: row.Description,
		})
	}
	return contract.KnowledgeBaseList{Items: items}, summaries, nil
}

func (b *inProcessMCPBackend) GetKnowledgeBase(ctx context.Context, kbID string) (any, error) {
	if b.deps.KnowledgeBase == nil {
		return nil, serviceUnavailableMCPError("knowledge_base")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	row, err := b.deps.KnowledgeBase.Get(ctx, principal, kbID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.KnowledgeBase(row), nil
}

func (b *inProcessMCPBackend) CountKnowledgeBaseDocuments(ctx context.Context, kbID string) (int, bool, error) {
	if b.deps.Ingestion == nil {
		return 0, false, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return 0, false, err
	}
	total := 0
	cursor := ""
	for pageNum := 0; pageNum < mcpMaxResourceCountPage; pageNum++ {
		page, err := b.deps.Ingestion.ListDocuments(ctx, principal, kbID, ingestion.DocumentFilter{}, cursor, 200)
		if err != nil {
			return 0, false, mapDomainError(err)
		}
		total += len(page.Items)
		if !page.HasMore || page.NextCursor == "" {
			return total, false, nil
		}
		cursor = page.NextCursor
	}
	return total, true, nil
}

func (b *inProcessMCPBackend) ListDocuments(ctx context.Context, kbID, cursor string, limit int) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	page, err := b.deps.Ingestion.ListDocuments(ctx, principal, kbID, ingestion.DocumentFilter{}, cursor, limit)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.DocumentPage(page), nil
}

func (b *inProcessMCPBackend) ListFolders(ctx context.Context, kbID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := b.deps.Ingestion.ListFolders(ctx, principal, kbID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.FolderList(rows), nil
}

func (b *inProcessMCPBackend) ListTags(ctx context.Context, kbID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := b.deps.Ingestion.ListTags(ctx, principal, kbID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.TagList(rows), nil
}

func (b *inProcessMCPBackend) GetDocument(ctx context.Context, docID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	detail, err := b.deps.Ingestion.Get(ctx, principal, docID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.DocumentView(detail), nil
}

func (b *inProcessMCPBackend) GetDocumentContent(ctx context.Context, docID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	preview, err := b.deps.Ingestion.Preview(ctx, principal, docID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.DocumentPreview(preview), nil
}

func (b *inProcessMCPBackend) GetDocumentStatus(ctx context.Context, docID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	status, err := b.deps.Ingestion.Status(ctx, principal, docID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.DocumentStatus(status), nil
}

func (b *inProcessMCPBackend) Search(ctx context.Context, req mcpserver.SearchParams) (any, error) {
	if b.deps.Authorization == nil || b.deps.Retrieval == nil {
		return nil, serviceUnavailableMCPError("retrieval")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	scope, err := b.deps.Authorization.BuildScope(ctx, principal, authz.QueryTarget{
		KnowledgeBaseID:  req.KnowledgeBaseID,
		KnowledgeBaseIDs: req.KnowledgeBaseIDs,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	sessionOverride, err := mergeSearchSessionOverride(req.SessionOverride, req.TopK, req.ContextTokenLimit)
	if err != nil {
		return nil, mapDomainError(err)
	}
	maxPerKB := 0
	if req.MaxPerKnowledgeBase != nil {
		maxPerKB = *req.MaxPerKnowledgeBase
	}
	dedupeCrossKB := req.DedupeAcrossKnowledgeBases != nil && *req.DedupeAcrossKnowledgeBases
	evidence, err := b.deps.Retrieval.Retrieve(ctx, scope, retrieval.QueryInput{
		RequestID:                  newMCPRequestID(),
		Query:                      req.Query,
		KnowledgeBaseID:            req.KnowledgeBaseID,
		KnowledgeBaseIDs:           req.KnowledgeBaseIDs,
		MaxPerKnowledgeBase:        maxPerKB,
		DedupeAcrossKnowledgeBases: dedupeCrossKB,
		SessionOverride:            sessionOverride,
		TagIDs:                     req.TagIDs,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.EvidenceSet(evidence), nil
}

func (b *inProcessMCPBackend) Ask(ctx context.Context, req mcpserver.AskParams) (mcpserver.AskResult, error) {
	if b.deps.Conversation == nil {
		return mcpserver.AskResult{}, serviceUnavailableMCPError("conversation")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return mcpserver.AskResult{}, err
	}
	sessionID := req.SessionID
	if sessionID == "" {
		conv, err := b.deps.Conversation.CreateConversation(ctx, principal, views.CreateConversationInput(contract.ConversationCreateRequest{
			KnowledgeBaseID: req.KnowledgeBaseID,
			Title:           req.Title,
		}))
		if err != nil {
			return mcpserver.AskResult{}, mapDomainError(err)
		}
		sessionID = conv.ID
	}
	requestID := req.RequestID
	if requestID == "" {
		requestID = newMCPRequestID()
	}
	askIn := views.AskInput(sessionID, contract.MessageCreateRequest{
		Query:     req.Question,
		RequestID: requestID,
	}, requestID)

	if !b.deps.Conversation.AsyncEnabled() {
		ans, err := b.deps.Conversation.Ask(ctx, principal, askIn, func(conversation.Event) error { return nil })
		if err != nil {
			return mcpserver.AskResult{}, mapDomainError(err)
		}
		return mcpserver.AskResult{
			SessionID: sessionID,
			RequestID: ans.RequestID,
			Content:   ans.Content,
			Status:    ans.Status,
			Code:      ans.ErrorCode,
			Citations: ans.Citations,
		}, nil
	}

	prepared, err := b.deps.Conversation.PrepareAnswer(ctx, principal, askIn)
	if err != nil {
		return mcpserver.AskResult{}, mapDomainError(err)
	}
	if prepared.Existing != nil {
		return mcpserver.AskResult{
			SessionID: sessionID,
			RequestID: prepared.RequestID,
			Content:   prepared.Existing.Content,
			Status:    prepared.Existing.Status,
			Code:      prepared.Existing.ErrorCode,
			Citations: prepared.Existing.Citations,
		}, nil
	}
	return b.waitAsyncAnswer(ctx, principal, sessionID, prepared.RequestID)
}

func (b *inProcessMCPBackend) waitAsyncAnswer(ctx context.Context, principal authz.Principal, sessionID, requestID string) (mcpserver.AskResult, error) {
	defer enterAnswerTail(b.deps.Metrics)()
	poll := time.Duration(b.cfg.Answer.PollIntervalMS) * time.Millisecond
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	timeout := time.Duration(b.cfg.MCP.RemoteToolTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	deadline := time.Now().Add(timeout)
	after := 0
	result := mcpserver.AskResult{SessionID: sessionID, RequestID: requestID, Citations: []any{}}

	for {
		if ctx.Err() != nil {
			return result, mapDomainError(ctx.Err())
		}
		events, err := b.deps.Conversation.ReplayEvents(ctx, principal, requestID, after)
		if err != nil {
			return result, mapDomainError(err)
		}
		for _, event := range events {
			if event.Sequence > after {
				after = event.Sequence
			}
			switch event.Type {
			case conversation.EventAnswer:
				if content, ok := event.Data["content"].(string); ok {
					result.Content = content
				}
				if citations, ok := event.Data["citations"]; ok && citations != nil {
					result.Citations = citations
				}
				if status, ok := event.Data["status"].(string); ok {
					result.Status = status
				}
			case conversation.EventComplete:
				if status, ok := event.Data["status"].(string); ok {
					result.Status = status
				}
				if code, ok := event.Data["code"].(string); ok {
					result.Code = code
				}
				switch result.Status {
				case "FAILED", "TIMEOUT", "CANCELLED":
					return result, &mcpserver.StatusError{
						Status:  http.StatusInternalServerError,
						Code:    result.Code,
						Message: "answer finished with status " + result.Status,
					}
				}
				return result, nil
			case conversation.EventError:
				code, _ := event.Data["code"].(string)
				msg, _ := event.Data["message"].(string)
				if code == tailTimeoutCode {
					continue
				}
				return result, &mcpserver.StatusError{
					Status:  http.StatusInternalServerError,
					Code:    code,
					Message: msg,
				}
			}
		}
		if !time.Now().Before(deadline) {
			return result, &mcpserver.StatusError{
				Status:  http.StatusGatewayTimeout,
				Code:    apperror.CodeTimeout,
				Message: "timed out waiting for answer completion (request " + requestID + ")",
				Err:     context.DeadlineExceeded,
			}
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return result, mapDomainError(ctx.Err())
		case <-timer.C:
		}
	}
}

func (b *inProcessMCPBackend) GetCitation(ctx context.Context, chunkID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	chunk, err := b.deps.Ingestion.ChunkDetailRevision(ctx, principal, chunkID, 0)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.Chunk(chunk), nil
}

func (b *inProcessMCPBackend) ListTables(ctx context.Context, kbID string) ([]map[string]any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := b.deps.Ingestion.ListTableAssets(ctx, principal, kbID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	wire := views.TableAssets(rows)
	encoded, err := json.Marshal(wire)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *inProcessMCPBackend) QueryTable(ctx context.Context, kbID, question, assetID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	result, err := b.deps.Ingestion.AskTableSQL(ctx, principal, kbID, ingestion.TableAskSQLInput{
		Question: question,
		AssetID:  assetID,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.TableAskSQLResult(result), nil
}

func (b *inProcessMCPBackend) UploadDocument(ctx context.Context, req mcpserver.UploadDocumentParams) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	result, err := b.deps.Ingestion.Upload(ctx, principal, ingestion.UploadInput{
		KnowledgeBaseID: req.KnowledgeBaseID,
		DocumentID:      req.DocumentID,
		FolderID:        req.FolderID,
		Filename:        req.Filename,
		MimeType:        req.MimeType,
		Content:         req.Content,
		IdempotencyKey:  req.IdempotencyKey,
		RequestID:       principal.RequestID,
		ActorID:         principal.SubjectID,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.UploadResult(result), nil
}

func (b *inProcessMCPBackend) CreateFolder(ctx context.Context, kbID, name, parentID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	row, err := b.deps.Ingestion.CreateFolder(ctx, principal, kbID, name, parentID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.Folder(row), nil
}

func (b *inProcessMCPBackend) MoveDocuments(ctx context.Context, kbID string, documentIDs []string, folderID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	results, err := b.deps.Ingestion.BatchDocuments(ctx, principal, kbID, ingestion.BatchInput{
		Action:      ingestion.BatchMove,
		DocumentIDs: documentIDs,
		FolderID:    folderID,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.BatchResults(results), nil
}

func (b *inProcessMCPBackend) CreateTag(ctx context.Context, kbID, name string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	row, err := b.deps.Ingestion.CreateTag(ctx, principal, kbID, name)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.Tag(row), nil
}

func (b *inProcessMCPBackend) TagDocuments(ctx context.Context, kbID string, documentIDs, tagIDs []string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	results, err := b.deps.Ingestion.BatchDocuments(ctx, principal, kbID, ingestion.BatchInput{
		Action:      ingestion.BatchTag,
		DocumentIDs: documentIDs,
		TagIDs:      tagIDs,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.BatchResults(results), nil
}

func (b *inProcessMCPBackend) UntagDocuments(ctx context.Context, kbID string, documentIDs, tagIDs []string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	results, err := b.deps.Ingestion.BatchDocuments(ctx, principal, kbID, ingestion.BatchInput{
		Action:      ingestion.BatchUntag,
		DocumentIDs: documentIDs,
		TagIDs:      tagIDs,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.BatchResults(results), nil
}

func (b *inProcessMCPBackend) SetFolderACL(ctx context.Context, req mcpserver.SetFolderACLParams) (any, error) {
	if b.deps.KnowledgeBase == nil {
		return nil, serviceUnavailableMCPError("knowledge_base")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	if req.Remove {
		if err := b.deps.KnowledgeBase.DeleteFolderACL(ctx, principal, req.FolderID, req.UserID); err != nil {
			return nil, mapDomainError(err)
		}
		return map[string]any{"folderId": req.FolderID, "userId": req.UserID, "removed": true}, nil
	}
	entry, err := b.deps.KnowledgeBase.SetFolderACL(ctx, principal, req.FolderID, views.SetFolderACLInput(contract.FolderACLUpsertRequest{
		UserID: req.UserID,
		Role:   req.Role,
	}))
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.FolderACLEntry(entry), nil
}

func mapDomainError(err error) error {
	if err == nil {
		return nil
	}
	spec := classifyDomainError(err)
	if !spec.matched {
		// Never expose raw internal/database error strings to remote MCP clients.
		return &mcpserver.StatusError{
			Status:  http.StatusInternalServerError,
			Code:    apperror.CodeInternal,
			Message: "rag api 500 internal_error",
			Err:     err,
		}
	}
	detail := spec.message
	if detail == "" {
		detail = err.Error()
	}
	cause := err
	if spec.code == apperror.CodeNotFound {
		cause = mcpserver.ErrNotFound
	}
	return &mcpserver.StatusError{
		Status:  spec.status,
		Code:    spec.code,
		Message: fmt.Sprintf("rag api %d %s: %s", spec.status, spec.code, detail),
		Err:     cause,
	}
}

func serviceUnavailableMCPError(service string) error {
	return &mcpserver.StatusError{
		Status:  http.StatusServiceUnavailable,
		Code:    "service_unavailable",
		Message: "rag api 503 service_unavailable: " + service + " service is unavailable",
	}
}

func newMCPRequestID() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("mcp-%d", time.Now().UnixNano())
	}
	return "mcp-" + hex.EncodeToString(raw[:])
}
