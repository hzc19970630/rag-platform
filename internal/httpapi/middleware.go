package httpapi

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/ops"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const (
	oidcStateCookie    = "rag_oidc_state"
	oidcNonceCookie    = "rag_oidc_nonce"
	oidcVerifierCookie = "rag_oidc_verifier"
	oidcCookieTTL      = 600
)

func authenticationMiddleware(cfg config.Config, deps MiddlewareDeps) gin.HandlerFunc {
	return func(c *gin.Context) {
		requestID := strings.TrimSpace(c.GetHeader("X-Request-ID"))
		// X-MCP-Tool and X-MCP-Client are strictly telemetry metadata and never
		// participate in authentication, scope resolution, or rate-limit bypasses.
		mcpTool := sanitizeHeaderValue(c.GetHeader("X-MCP-Tool"), 64)
		mcpClient := sanitizeHeaderValue(c.GetHeader("X-MCP-Client"), 128)
		started := time.Now()
		var resolvedPrincipal authz.Principal
		if mcpTool != "" {
			defer func() {
				recordMCPTelemetry(c, deps, mcpTool, mcpClient, resolvedPrincipal, requestID, time.Since(started))
			}()
		}

		raw := bearerToken(c)
		if raw == "" {
			if cookie, err := c.Cookie(cfg.Auth.CookieName); err == nil {
				raw = cookie
			}
		}
		if raw != "" {
			principal, err := resolveCredential(c, deps.Identity, raw)
			if err != nil {
				writeError(c, err)
				return
			}
			principal = withRequestMetadata(c, principal, requestID)
			resolvedPrincipal = principal
			if deps.Limiter != nil && !deps.Limiter.Allow(principal.TenantID) {
				writeRateLimited(c, deps.Limiter.RetryAfter())
				return
			}
			if deps.Limiter != nil && principal.CredentialType == "api_key" && principal.APIKeyRateLimitPerMinute > 0 {
				if allowed, retryAfter := deps.Limiter.AllowWithLimit("apikey:"+principal.CredentialID, principal.APIKeyRateLimitPerMinute); !allowed {
					writeRateLimited(c, retryAfter)
					return
				}
			}
			c.Set(accessContextKey, authz.AccessContext{Principal: principal, RequestID: requestID})
			runWithTenantTx(c, deps.DB, principal.TenantID)
			return
		}
		if !cfg.Auth.DevAuthEnabled || (cfg.AppEnv != "development" && cfg.AppEnv != "test") {
			writeError(c, apperror.ErrUnauthenticated)
			return
		}
		userID := strings.TrimSpace(c.GetHeader("X-Dev-User-ID"))
		if userID == "" {
			userID = identity.DefaultDevUserID
		}
		tenantID := strings.TrimSpace(c.GetHeader("X-Dev-Tenant-ID"))
		if tenantID == "" {
			tenantID = identity.DefaultDevTenantID
		}
		principal, err := deps.Identity.ResolveDevelopmentPrincipal(c.Request.Context(), userID, tenantID)
		if err != nil {
			writeError(c, err)
			return
		}
		principal.CredentialType = "dev"
		principal = withRequestMetadata(c, principal, requestID)
		resolvedPrincipal = principal
		if deps.Limiter != nil && !deps.Limiter.Allow(principal.TenantID) {
			writeRateLimited(c, deps.Limiter.RetryAfter())
			return
		}
		c.Set(accessContextKey, authz.AccessContext{Principal: principal, RequestID: requestID, DevIdentity: true})
		runWithTenantTx(c, deps.DB, principal.TenantID)
	}
}

var knownMCPToolLabels = map[string]bool{
	"list_knowledge_bases":    true,
	"list_documents":          true,
	"get_document":            true,
	"get_document_content":    true,
	"search":                  true,
	"ask":                     true,
	"get_document_status":     true,
	"get_citation":            true,
	"list_tables":             true,
	"table_schema":            true,
	"table_query":             true,
	"resources:list":          true,
	"resource:knowledge_base": true,
	"resource:document":       true,
	"resource:content":        true,
	"prompt:grounded_answer":  true,
	"prompt:evidence_review":  true,
}

func mcpMetricToolLabel(tool string) string {
	if knownMCPToolLabels[tool] {
		return tool
	}
	return "other"
}

func mcpOutcome(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "ok"
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "denied"
	case status == http.StatusTooManyRequests:
		return "rate_limited"
	case status == http.StatusGatewayTimeout || status == http.StatusRequestTimeout:
		return "timeout"
	default:
		return "error"
	}
}

func recordMCPTelemetry(c *gin.Context, deps MiddlewareDeps, tool, client string, principal authz.Principal, requestID string, elapsed time.Duration) {
	status := c.Writer.Status()
	outcome := mcpOutcome(status)
	errorCode := c.GetString(errorCodeCtxKey)
	if deps.Metrics != nil {
		metricTool := mcpMetricToolLabel(tool)
		deps.Metrics.Inc("mcp_tool_calls_total", observability.Labels(
			"tool", metricTool,
			"status", strconv.Itoa(status),
			"outcome", outcome,
		))
		deps.Metrics.Observe("mcp_tool_duration_ms", elapsed, observability.Labels("tool", metricTool))
	}
	// Only record durable per-key invocations after API-key authentication succeeds
	// so unauthenticated/revoked keys stop counting and cannot forge tenant metrics.
	if deps.Ops == nil || principal.CredentialType != "api_key" || principal.CredentialID == "" {
		return
	}
	path := c.FullPath()
	if path == "" {
		path = c.Request.URL.Path
	}
	recordCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), principal.TenantID), 2*time.Second)
	defer cancel()
	_ = deps.Ops.RecordMCPInvocation(recordCtx, ops.MCPToolInvocationInput{
		TenantID:   principal.TenantID,
		APIKeyID:   principal.CredentialID,
		ActorID:    principal.SubjectID,
		ToolName:   tool,
		ClientName: client,
		Method:     c.Request.Method,
		Path:       path,
		StatusCode: status,
		Outcome:    outcome,
		ErrorCode:  errorCode,
		DurationMS: elapsed.Milliseconds(),
		RequestID:  requestID,
		CreatedAt:  time.Now(),
	})
}

func sanitizeHeaderValue(value string, maxRunes int) string {
	trimmed := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(value))
	if maxRunes <= 0 {
		return trimmed
	}
	runes := []rune(trimmed)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return trimmed
}

// runWithTenantTx binds the authenticated tenant ID onto the request context.
// PostgreSQL tenant RLS is enforced per database operation via short operation
// transactions and explicit tenantdb.InTx blocks so requests never pin a pooled
// DB connection across handler work or slow clients.
func runWithTenantTx(c *gin.Context, _ *gorm.DB, tenantID string) {
	ctx := tenantdb.WithTenant(c.Request.Context(), tenantID)
	c.Request = c.Request.WithContext(ctx)
	c.Next()
}

// withRequestMetadata copies the request correlation and client origin onto the
// principal so every audit row written below the HTTP layer carries them.
func withRequestMetadata(c *gin.Context, principal authz.Principal, requestID string) authz.Principal {
	principal.RequestID = requestID
	principal.IPAddress = clientIP(c)
	principal.UserAgent = c.Request.UserAgent()
	return principal
}

func resolveCredential(c *gin.Context, identities *identity.Service, raw string) (authz.Principal, error) {
	if strings.HasPrefix(raw, "rk_") {
		return identities.AuthenticateAPIKey(c.Request.Context(), raw)
	}
	return identities.Authenticate(c.Request.Context(), raw)
}

func bearerToken(c *gin.Context) string {
	header := strings.TrimSpace(c.GetHeader("Authorization"))
	if header == "" {
		return ""
	}
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// RegisterM4Routes wires authentication, API keys, tenant membership and audit
// query. The OIDC callback is deliberately unauthenticated: it establishes the

func requireOperator(deps MiddlewareDeps) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := deps.Authorization.RequireTenantOperator(c.Request.Context(), accessContext(c).Principal); err != nil {
			writeError(c, err)
			return
		}
		c.Next()
	}
}

func requireSessionCredential(c *gin.Context) bool {
	if accessContext(c).Principal.CredentialType == "api_key" {
		writeError(c, apperror.ErrForbidden)
		return false
	}
	return true
}

func setSessionCookie(c *gin.Context, cfg config.Config, token string, expiresAt time.Time) {
	maxAge := int(time.Until(expiresAt).Seconds())
	if maxAge <= 0 {
		maxAge = 1
	}
	http.SetCookie(c.Writer, &http.Cookie{
		Name: cfg.Auth.CookieName, Value: token, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: cfg.Auth.CookieSecure, SameSite: http.SameSiteLaxMode,
	})
}

func setOIDCCookie(c *gin.Context, cfg config.Config, name, value string) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: name, Value: value, Path: "/api/v1/auth", MaxAge: oidcCookieTTL,
		HttpOnly: true, Secure: cfg.Auth.CookieSecure, SameSite: http.SameSiteLaxMode,
	})
}

func clearCookie(c *gin.Context, cfg config.Config, name string) {
	path := "/"
	if name == oidcStateCookie || name == oidcNonceCookie || name == oidcVerifierCookie {
		path = "/api/v1/auth"
	}
	http.SetCookie(c.Writer, &http.Cookie{
		Name: name, Value: "", Path: path, MaxAge: -1,
		HttpOnly: true, Secure: cfg.Auth.CookieSecure, SameSite: http.SameSiteLaxMode,
	})
}

func redirectAuthError(c *gin.Context, cfg config.Config, code string) {
	c.Redirect(http.StatusFound, strings.TrimRight(cfg.WebPublicURL, "/")+"/login?error="+code)
}
