package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/ops"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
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
				writeAuthError(c, err)
				return
			}
			principal = withRequestMetadata(c, principal, requestID)
			resolvedPrincipal = principal
			if deps.Limiter != nil && !deps.Limiter.Allow(principal.TenantID) {
				writeAuthRateLimited(c, deps.Limiter.RetryAfter())
				return
			}
			if deps.Limiter != nil && principal.CredentialType == "api_key" && principal.APIKeyRateLimitPerMinute > 0 {
				if allowed, retryAfter := deps.Limiter.AllowWithLimit("apikey:"+principal.CredentialID, principal.APIKeyRateLimitPerMinute); !allowed {
					writeAuthRateLimited(c, retryAfter)
					return
				}
			}
			if principal.CredentialType == "api_key" {
				if mcpTool != "" && mcptools.IsWriteTool(mcpTool) {
					if !mcptools.AllowsWriteTool(principal.APIKeyAllowedMCPTools, principal.Capabilities, principal.CredentialType, cfg.MCP.WriteToolsEnabled, mcpTool) {
						if deps.Authorization != nil {
							auditCtx, cancel := context.WithTimeout(tenantdb.WithTenant(c.Request.Context(), principal.TenantID), 2*time.Second)
							_ = deps.Authorization.RecordMCPToolDenied(auditCtx, principal, mcpTool, routePathForAudit(c))
							cancel()
						}
						writeAuthError(c, newMCPToolDeniedError(mcpTool))
						return
					}
				}
				if len(principal.APIKeyAllowedMCPTools) > 0 {
					if deniedTool, denied := checkAPIKeyMCPToolAllowlist(c, cfg, principal, mcpTool); denied {
						if deps.Authorization != nil {
							auditCtx, cancel := context.WithTimeout(tenantdb.WithTenant(c.Request.Context(), principal.TenantID), 2*time.Second)
							_ = deps.Authorization.RecordMCPToolDenied(auditCtx, principal, deniedTool, routePathForAudit(c))
							cancel()
						}
						writeAuthError(c, newMCPToolDeniedError(deniedTool))
						return
					}
				}
			}
			if principal.MustChangePassword {
				if !allowedWhilePasswordChangeRequired(c) {
					writeAuthError(c, apperror.ErrPasswordChangeRequired)
					return
				}
			} else if principal.MFASetupRequired {
				if !allowedWhileMFASetupRequired(c) {
					writeAuthError(c, apperror.ErrMFASetupRequired)
					return
				}
			}
			c.Set(accessContextKey, authz.AccessContext{Principal: principal, RequestID: requestID})
			runWithTenantTx(c, principal.TenantID)
			return
		}
		if !cfg.Auth.DevAuthEnabled || (cfg.AppEnv != "development" && cfg.AppEnv != "test") {
			writeAuthError(c, apperror.ErrUnauthenticated)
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
			writeAuthError(c, err)
			return
		}
		principal.CredentialType = "dev"
		principal = withRequestMetadata(c, principal, requestID)
		resolvedPrincipal = principal
		if deps.Limiter != nil && !deps.Limiter.Allow(principal.TenantID) {
			writeAuthRateLimited(c, deps.Limiter.RetryAfter())
			return
		}
		c.Set(accessContextKey, authz.AccessContext{Principal: principal, RequestID: requestID, DevIdentity: true})
		runWithTenantTx(c, principal.TenantID)
	}
}

func writeAuthError(c *gin.Context, err error) {
	if isOpenAIRoute(c) {
		writeOpenAIError(c, err)
		return
	}
	writeError(c, err)
}

func writeAuthRateLimited(c *gin.Context, retryAfter time.Duration) {
	if isOpenAIRoute(c) {
		seconds := int(retryAfter.Seconds())
		if seconds <= 0 {
			seconds = 60
		}
		c.Header("Retry-After", strconv.Itoa(seconds))
		writeOpenAIError(c, apperror.ErrRateLimited)
		return
	}
	writeRateLimited(c, retryAfter)
}

func isOpenAIRoute(c *gin.Context) bool {
	return c != nil && c.Request != nil && c.Request.URL != nil && strings.HasPrefix(c.Request.URL.Path, "/v1/")
}

func allowedWhilePasswordChangeRequired(c *gin.Context) bool {
	fullPath := c.FullPath()
	if c.Request.Method == http.MethodGet && fullPath == "/api/v1/me" {
		return true
	}
	if c.Request.Method == http.MethodPost && (fullPath == "/api/v1/auth/local/change-password" || fullPath == "/api/v1/auth/logout") {
		return true
	}
	return false
}

func allowedWhileMFASetupRequired(c *gin.Context) bool {
	fullPath := c.FullPath()
	switch {
	case c.Request.Method == http.MethodGet && (fullPath == "/api/v1/me" || fullPath == "/api/v1/auth/mfa/status"):
		return true
	case c.Request.Method == http.MethodPost && (fullPath == "/api/v1/auth/logout" || fullPath == "/api/v1/auth/mfa/setup" || fullPath == "/api/v1/auth/mfa/confirm"):
		return true
	default:
		return false
	}
}

func mcpMetricToolLabel(tool string) string {
	if mcptools.IsKnownTelemetryLabel(tool) {
		return tool
	}
	return "other"
}

var mcpRouteRequiredTools = map[string][]string{
	"GET /api/v1/knowledge-bases":                            {mcptools.ListKnowledgeBases},
	"GET /api/v1/knowledge-bases/:id":                        {mcptools.ListKnowledgeBases},
	"GET /api/v1/knowledge-bases/:id/documents":              {mcptools.ListDocuments},
	"POST /api/v1/knowledge-bases/:id/documents":             {mcptools.UploadDocument},
	"GET /api/v1/knowledge-bases/:id/folders":                {mcptools.ListFolders},
	"POST /api/v1/knowledge-bases/:id/folders":               {mcptools.CreateFolder},
	"GET /api/v1/knowledge-bases/:id/tags":                   {mcptools.ListTags},
	"POST /api/v1/knowledge-bases/:id/tags":                  {mcptools.CreateTag},
	"POST /api/v1/knowledge-bases/:id/documents/batch":       {mcptools.MoveDocuments, mcptools.TagDocuments, mcptools.UntagDocuments},
	"POST /api/v1/folders/:folderID/acl":                     {mcptools.SetFolderACL},
	"DELETE /api/v1/folders/:folderID/acl/:userID":           {mcptools.SetFolderACL},
	"GET /api/v1/documents/:id":                              {mcptools.GetDocument},
	"GET /api/v1/documents/:id/content":                      {mcptools.GetDocumentContent},
	"GET /api/v1/documents/:id/preview":                      {mcptools.GetDocumentContent},
	"GET /api/v1/documents/:id/status":                       {mcptools.GetDocumentStatus},
	"POST /api/v1/search":                                    {mcptools.Search, mcptools.SearchFederated},
	"GET /api/v1/chunks/:chunkID":                            {mcptools.GetCitation},
	"GET /api/v1/knowledge-bases/:id/tables":                 {mcptools.ListTables, mcptools.TableSchema},
	"POST /api/v1/knowledge-bases/:id/tables/ask/sql":        {mcptools.TableQuery},
	"POST /api/v1/knowledge-bases/:id/tables/ask":            {mcptools.TableQuery},
	"POST /api/v1/knowledge-bases/:id/tables/query":          {mcptools.TableQuery},
	"POST /api/v1/knowledge-bases/:id/tables/sql":            {mcptools.TableQuery},
	"POST /api/v1/sessions":                                  {mcptools.Ask},
	"GET /api/v1/sessions":                                   {mcptools.Ask},
	"GET /api/v1/sessions/:id/messages":                      {mcptools.Ask},
	"POST /api/v1/sessions/:id/messages":                     {mcptools.Ask},
	"POST /api/v1/sessions/:id/messages/:messageId/feedback": {mcptools.Ask},
	"GET /api/v1/requests/:requestID/events":                 {mcptools.Ask},
	"POST /api/v1/requests/:requestId/cancel":                {mcptools.Ask},
	"GET /v1/models":                                         {mcptools.ListKnowledgeBases},
	"POST /v1/chat/completions":                              {mcptools.Ask},
}

func checkAPIKeyMCPToolAllowlist(c *gin.Context, cfg config.Config, principal authz.Principal, headerTool string) (string, bool) {
	allowlist := principal.APIKeyAllowedMCPTools
	if headerTool != "" && mcptools.IsKnownTool(headerTool) {
		if mcptools.IsWriteTool(headerTool) {
			if !mcptools.AllowsWriteTool(allowlist, principal.Capabilities, principal.CredentialType, cfg.MCP.WriteToolsEnabled, headerTool) {
				return headerTool, true
			}
		} else if !mcptools.AllowsTool(allowlist, headerTool) {
			return headerTool, true
		}
	}
	fullPath := c.FullPath()
	if c.Request.Method == http.MethodGet && fullPath == "/api/v1/me" {
		return "", false
	}
	required, mapped := mcpRouteRequiredTools[c.Request.Method+" "+fullPath]
	if !mapped {
		return "route:" + c.Request.Method + ":" + routePathForAudit(c), true
	}
	for _, candidate := range required {
		if mcptools.IsWriteTool(candidate) {
			if mcptools.AllowsWriteTool(allowlist, principal.Capabilities, principal.CredentialType, cfg.MCP.WriteToolsEnabled, candidate) {
				return "", false
			}
			continue
		}
		if mcptools.AllowsTool(allowlist, candidate) {
			return "", false
		}
	}
	return required[0], true
}

func routePathForAudit(c *gin.Context) string {
	if fullPath := c.FullPath(); fullPath != "" {
		return fullPath
	}
	return c.Request.URL.Path
}

func newMCPToolDeniedError(tool string) error {
	return fmt.Errorf("%w: mcp tool %q is not allowed by this API key", apperror.ErrForbidden, tool)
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
		if r < 0x20 || r > 0x7e {
			return -1
		}
		return r
	}, strings.TrimSpace(value))
	if maxRunes <= 0 {
		return trimmed
	}
	if len(trimmed) > maxRunes {
		return trimmed[:maxRunes]
	}
	return trimmed
}

// runWithTenantTx binds the authenticated tenant ID onto the request context.
// PostgreSQL tenant RLS is enforced per database operation via short operation
// transactions and explicit tenantdb.InTx blocks so requests never pin a pooled
// DB connection across handler work or slow clients.
func runWithTenantTx(c *gin.Context, tenantID string) {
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
		if deps.Authorization == nil {
			writeError(c, apperror.ErrForbidden)
			return
		}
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
	c.Redirect(http.StatusFound, strings.TrimRight(cfg.WebPublicURL, "/")+"/login?error="+url.QueryEscape(code))
}
