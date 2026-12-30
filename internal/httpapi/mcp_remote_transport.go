package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	configassets "github.com/hzc19970630/rag-platform/config"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/hzc19970630/rag-platform/internal/transport/mcpserver"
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

func newMCPRequestID() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("mcp-%d", time.Now().UnixNano())
	}
	return "mcp-" + hex.EncodeToString(raw[:])
}
