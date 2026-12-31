package httpapi

import (
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

const (
	oidcNextCookie         = "rag_oidc_next"
	mfaChallengeCookie     = "rag_mfa_challenge"
	mfaChallengeCookiePath = "/api/v1/auth/mfa"
)

func RegisterAuthRoutes(router *gin.Engine, cfg config.Config, deps AuthDeps, mw MiddlewareDeps, logger *slog.Logger) {
	api := router.Group("/api/v1")
	protected := api.Group("")
	protected.Use(authenticationMiddleware(cfg, mw))
	registerAuthRoutes(api, protected, cfg, deps, mw, logger)
}

func registerAuthRoutes(api, protected *gin.RouterGroup, cfg config.Config, deps AuthDeps, mw MiddlewareDeps, logger *slog.Logger) {
	protected.GET("/me", func(c *gin.Context) {
		access := accessContext(c)
		scope, err := deps.Authorization.BuildScope(c.Request.Context(), access.Principal, authz.QueryTarget{})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.MeWithMCP(access.Principal, scope, access.DevIdentity, httpapi.MCPFeatures{
			RemoteEnabled:       cfg.MCP.RemoteEnabled,
			RemoteStateless:     cfg.MCP.RemoteStateless,
			WriteToolsEnabled:   cfg.MCP.WriteToolsEnabled,
			WriteMaxUploadBytes: cfg.MCP.WriteMaxUploadBytes,
		}))
	})
	protected.GET("/audit/authorization", func(c *gin.Context) {
		if !requireSessionCredential(c) {
			return
		}
		page, err := deps.Authorization.QueryAuditPage(c.Request.Context(), accessContext(c).Principal, parseAuditQuery(c))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.AuditEventList{
			Items: views.AuditEvents(page.Items), Total: page.Total, Limit: page.Limit, Offset: page.Offset,
		})
	})

	localLoginLimit := cfg.Auth.LocalAdmin.RateLimitPerMinute
	if localLoginLimit <= 0 {
		localLoginLimit = 5
	}
	const defaultAuthEndpointRateLimit = 30
	authEndpointLimit := defaultAuthEndpointRateLimit
	if cfg.Limits.RateLimitPerMinute > 0 && cfg.Limits.RateLimitPerMinute < authEndpointLimit {
		authEndpointLimit = cfg.Limits.RateLimitPerMinute
	}
	localAuthLimiter := mw.Limiter
	if localAuthLimiter == nil {
		localAuthLimiter = ratelimit.New(localLoginLimit)
	}

	auth := api.Group("/auth")
	auth.GET("/config", func(c *gin.Context) {
		c.JSON(http.StatusOK, views.AuthConfig(
			deps.Identity.OIDCEnabled(),
			deps.Identity.OIDCIssuer(),
			deps.Identity.LDAPEnabled(),
			deps.Identity.SCIMEnabled(),
			deps.Identity.LocalAdminEnabled(),
			cfg.Auth.DevAuthEnabled && (cfg.AppEnv == "development" || cfg.AppEnv == "test"),
			cfg.Auth.CookieName,
			cfg.Auth.SessionTTLSeconds,
		))
	})
	auth.GET("/oidc/login", func(c *gin.Context) {
		if !deps.Identity.OIDCEnabled() {
			writeError(c, apperror.ErrNotFound)
			return
		}
		ip := clientIP(c)
		if allowed, retryAfter := localAuthLimiter.AllowWithLimit("oidc_login:ip:"+ip, authEndpointLimit); !allowed {
			logger.Warn("oidc_login_rate_limited", "ip", ip)
			writeRateLimited(c, retryAfter)
			return
		}
		authorizationURL, state, nonce, verifier, err := deps.Identity.BeginOIDC(c.Request.Context())
		if err != nil {
			writeError(c, err)
			return
		}
		setOIDCCookie(c, cfg, oidcStateCookie, state)
		setOIDCCookie(c, cfg, oidcNonceCookie, nonce)
		setOIDCCookie(c, cfg, oidcVerifierCookie, verifier)
		if nextPath := sanitizeNextPath(c.Query("next")); nextPath != "" {
			setOIDCCookie(c, cfg, oidcNextCookie, nextPath)
		}
		c.Redirect(http.StatusFound, authorizationURL)
	})
	auth.GET("/callback", func(c *gin.Context) {
		ip := clientIP(c)
		if allowed, retryAfter := localAuthLimiter.AllowWithLimit("oidc_callback:ip:"+ip, authEndpointLimit); !allowed {
			logger.Warn("oidc_callback_rate_limited", "ip", ip)
			writeRateLimited(c, retryAfter)
			return
		}
		stateCookie, _ := c.Cookie(oidcStateCookie)
		nonce, _ := c.Cookie(oidcNonceCookie)
		verifier, _ := c.Cookie(oidcVerifierCookie)
		nextCookie, nextCookieErr := c.Cookie(oidcNextCookie)
		clearCookie(c, cfg, oidcStateCookie)
		clearCookie(c, cfg, oidcNonceCookie)
		clearCookie(c, cfg, oidcVerifierCookie)
		if nextCookieErr == nil && nextCookie != "" {
			clearOIDCNextCookie(c, cfg)
		}
		if strings.TrimSpace(stateCookie) == "" || strings.TrimSpace(nonce) == "" || strings.TrimSpace(verifier) == "" || c.Query("state") != stateCookie {
			redirectAuthError(c, cfg, "state_mismatch")
			return
		}
		if providerError := c.Query("error"); providerError != "" {
			redirectAuthError(c, cfg, providerError)
			return
		}
		result, err := deps.Identity.CompleteOIDC(c.Request.Context(), c.Query("code"), verifier, nonce, c.Request.UserAgent(), ip)
		if err != nil {
			logger.Warn("oidc_callback_failed", "error", err)
			redirectAuthError(c, cfg, "oidc_callback_failed")
			return
		}
		nextPath := sanitizeNextPath(c.Query("next"))
		if nextPath == "" {
			nextPath = sanitizeNextPath(nextCookie)
		}
		if result.MFARequired {
			c.Header("Cache-Control", "no-store")
			setMFAChallengeCookie(c, cfg, result.MFAChallengeToken, result.MFAChallengeExpiresAt)
			redirectURL := strings.TrimRight(cfg.WebPublicURL, "/") + "/login?mfa=required"
			if nextPath != "" {
				redirectURL += "&next=" + url.QueryEscape(nextPath)
			}
			c.Redirect(http.StatusFound, redirectURL)
			return
		}
		setSessionCookie(c, cfg, result.Token, result.ExpiresAt)
		redirectTarget := strings.TrimRight(cfg.WebPublicURL, "/") + "/"
		if nextPath != "" {
			redirectTarget = strings.TrimRight(cfg.WebPublicURL, "/") + nextPath
		}
		c.Redirect(http.StatusFound, redirectTarget)
	})
	auth.POST("/ldap/login", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if !deps.Identity.LDAPEnabled() {
			writeError(c, apperror.ErrNotFound)
			return
		}
		var input httpapi.LDAPLoginRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		ip := clientIP(c)
		usernameKey := strings.ToLower(strings.TrimSpace(input.Username))
		if allowed, retryAfter := localAuthLimiter.AllowWithLimit("ldap_login:ip:"+ip, localLoginLimit); !allowed {
			logger.Warn("ldap_login_rate_limited", "scope", "ip", "ip", ip)
			writeRateLimited(c, retryAfter)
			return
		}
		if len(usernameKey) > 255 {
			writeError(c, apperror.ErrUnauthenticated)
			return
		}
		if usernameKey != "" {
			if allowed, retryAfter := localAuthLimiter.AllowWithLimit("ldap_login:username:"+usernameKey, localLoginLimit); !allowed {
				logger.Warn("ldap_login_rate_limited", "scope", "username", "ip", ip)
				writeRateLimited(c, retryAfter)
				return
			}
		}
		result, err := deps.Identity.LoginLDAP(c.Request.Context(), input.Username, input.Password, c.Request.UserAgent(), ip)
		if err != nil {
			logger.Warn("ldap_login_failed", "ip", ip, "error", err)
			writeError(c, err)
			return
		}
		if !result.MFARequired {
			setSessionCookie(c, cfg, result.Token, result.ExpiresAt)
		}
		c.JSON(http.StatusOK, views.DevLogin(result))
	})
	auth.POST("/local/login", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if !deps.Identity.LocalAdminEnabled() {
			writeError(c, apperror.ErrNotFound)
			return
		}
		var input httpapi.LocalLoginRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		ip := clientIP(c)
		emailKey := strings.ToLower(strings.TrimSpace(input.Email))
		if allowed, retryAfter := localAuthLimiter.AllowWithLimit("local_login:ip:"+ip, localLoginLimit); !allowed {
			logger.Warn("local_admin_login_rate_limited", "scope", "ip", "ip", ip)
			writeRateLimited(c, retryAfter)
			return
		}
		if len(emailKey) > 255 {
			writeError(c, apperror.ErrUnauthenticated)
			return
		}
		if emailKey != "" {
			if allowed, retryAfter := localAuthLimiter.AllowWithLimit("local_login:email:"+emailKey, localLoginLimit); !allowed {
				logger.Warn("local_admin_login_rate_limited", "scope", "email", "ip", ip)
				writeRateLimited(c, retryAfter)
				return
			}
		}
		result, err := deps.Identity.LoginLocal(c.Request.Context(), input.Email, input.Password, input.TenantID, c.Request.UserAgent(), ip)
		if err != nil {
			logger.Warn("local_admin_login_failed", "ip", ip, "error", err)
			writeError(c, err)
			return
		}
		if !result.MFARequired {
			setSessionCookie(c, cfg, result.Token, result.ExpiresAt)
		}
		c.JSON(http.StatusOK, views.DevLogin(result))
	})
	auth.POST("/local/change-password",
		func(c *gin.Context) {
			c.Header("Cache-Control", "no-store")
			if !deps.Identity.LocalAdminEnabled() {
				writeError(c, apperror.ErrNotFound)
				return
			}
			c.Next()
		},
		authenticationMiddleware(cfg, mw),
		func(c *gin.Context) {
			if !requireSessionCredential(c) {
				return
			}
			access := accessContext(c)
			if access.DevIdentity {
				writeError(c, apperror.ErrForbidden)
				return
			}
			if allowed, retryAfter := localAuthLimiter.AllowWithLimit("local_pwchange:user:"+access.Principal.SubjectID, localLoginLimit); !allowed {
				writeRateLimited(c, retryAfter)
				return
			}
			var input httpapi.LocalPasswordChangeRequest
			if err := c.ShouldBindJSON(&input); err != nil {
				writeError(c, err)
				return
			}
			result, err := deps.Identity.ChangeLocalPassword(c.Request.Context(), access.Principal, input.CurrentPassword, input.NewPassword, c.Request.UserAgent(), clientIP(c))
			if err != nil {
				writeError(c, err)
				return
			}
			setSessionCookie(c, cfg, result.Token, result.ExpiresAt)
			c.JSON(http.StatusOK, views.DevLogin(result))
		},
	)
	auth.POST("/dev-login", func(c *gin.Context) {
		if !cfg.Auth.DevAuthEnabled || (cfg.AppEnv != "development" && cfg.AppEnv != "test") {
			writeError(c, apperror.ErrNotFound)
			return
		}
		var input httpapi.DevLoginRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		if strings.TrimSpace(input.UserID) == "" {
			input.UserID = identity.DefaultDevUserID
		}
		if strings.TrimSpace(input.TenantID) == "" {
			input.TenantID = identity.DefaultDevTenantID
		}
		result, err := deps.Identity.LoginDevelopment(c.Request.Context(), input.UserID, input.TenantID, c.Request.UserAgent(), clientIP(c))
		if err != nil {
			writeError(c, err)
			return
		}
		setSessionCookie(c, cfg, result.Token, result.ExpiresAt)
		c.JSON(http.StatusOK, views.DevLogin(result))
	})
	auth.POST("/refresh", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		ip := clientIP(c)
		if allowed, retryAfter := localAuthLimiter.AllowWithLimit("auth_refresh:ip:"+ip, authEndpointLimit); !allowed {
			logger.Warn("auth_refresh_rate_limited", "ip", ip)
			writeRateLimited(c, retryAfter)
			return
		}
		raw := bearerToken(c)
		if raw == "" {
			raw, _ = c.Cookie(cfg.Auth.CookieName)
		}
		token, expiresAt, err := deps.Identity.Refresh(c.Request.Context(), raw)
		if err != nil {
			writeError(c, err)
			return
		}
		setSessionCookie(c, cfg, token, expiresAt)
		c.JSON(http.StatusOK, httpapi.RefreshResponse{Token: token, ExpiresAt: expiresAt})
	})
	auth.POST("/logout", func(c *gin.Context) {
		raw := bearerToken(c)
		if raw == "" {
			raw, _ = c.Cookie(cfg.Auth.CookieName)
		}
		if raw != "" {
			_ = deps.Identity.RevokeSession(c.Request.Context(), raw)
		}
		clearCookie(c, cfg, cfg.Auth.CookieName)
		c.Status(http.StatusNoContent)
	})
	auth.POST("/mfa/verify", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if deps.Identity == nil {
			writeError(c, apperror.ErrUnauthenticated)
			return
		}
		var input struct {
			ChallengeToken string `json:"challengeToken"`
			Code           string `json:"code" binding:"required"`
		}
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		challengeToken := strings.TrimSpace(input.ChallengeToken)
		usedCookie := false
		if challengeToken == "" {
			if cookieVal, err := c.Cookie(mfaChallengeCookie); err == nil {
				challengeToken = strings.TrimSpace(cookieVal)
				usedCookie = challengeToken != ""
			}
		}
		if challengeToken == "" {
			writeError(c, apperror.Invalidf("challengeToken is required"))
			return
		}
		ip := clientIP(c)
		if allowed, retryAfter := localAuthLimiter.AllowWithLimit("mfa_verify:ip:"+ip, localLoginLimit); !allowed {
			logger.Warn("mfa_verify_rate_limited", "scope", "ip", "ip", ip)
			writeRateLimited(c, retryAfter)
			return
		}
		if subject := deps.Identity.ChallengeSubject(challengeToken); subject != "" {
			if allowed, retryAfter := localAuthLimiter.AllowWithLimit("mfa_verify:subject:"+subject, localLoginLimit); !allowed {
				logger.Warn("mfa_verify_rate_limited", "scope", "subject", "ip", ip)
				writeRateLimited(c, retryAfter)
				return
			}
		}
		result, err := deps.Identity.VerifyMFAChallenge(c.Request.Context(), challengeToken, input.Code, c.Request.UserAgent(), ip)
		if err != nil {
			if usedCookie && deps.Identity.IsMFAChallengeTerminal(c.Request.Context(), challengeToken) {
				clearMFAChallengeCookie(c, cfg)
			}
			logger.Warn("mfa_verify_failed", "ip", ip, "error", err)
			writeError(c, err)
			return
		}
		clearMFAChallengeCookie(c, cfg)
		setSessionCookie(c, cfg, result.Token, result.ExpiresAt)
		c.JSON(http.StatusOK, views.DevLogin(result))
	})

	protectedMFA := protected.Group("/auth/mfa")
	protectedMFA.GET("/status", func(c *gin.Context) {
		if !requireSessionCredential(c) {
			return
		}
		status, err := deps.Identity.GetMFAStatus(c.Request.Context(), accessContext(c).Principal)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.MFAStatus(status))
	})
	protectedMFA.POST("/setup", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if !requireSessionCredential(c) {
			return
		}
		access := accessContext(c)
		if access.DevIdentity {
			writeError(c, apperror.ErrForbidden)
			return
		}
		if allowed, retryAfter := localAuthLimiter.AllowWithLimit("mfa_setup:user:"+access.Principal.SubjectID, localLoginLimit); !allowed {
			writeRateLimited(c, retryAfter)
			return
		}
		setup, err := deps.Identity.BeginMFASetup(c.Request.Context(), access.Principal)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.MFASetup(setup))
	})
	protectedMFA.POST("/confirm", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if !requireSessionCredential(c) {
			return
		}
		access := accessContext(c)
		if access.DevIdentity {
			writeError(c, apperror.ErrForbidden)
			return
		}
		if allowed, retryAfter := localAuthLimiter.AllowWithLimit("mfa_confirm:user:"+access.Principal.SubjectID, localLoginLimit); !allowed {
			writeRateLimited(c, retryAfter)
			return
		}
		var input httpapi.MFAConfirmRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		confirmed, err := deps.Identity.ConfirmMFASetup(c.Request.Context(), access.Principal, input.Code)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.MFAConfirm(confirmed))
	})
	protectedMFA.POST("/disable", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if !requireSessionCredential(c) {
			return
		}
		access := accessContext(c)
		if access.DevIdentity {
			writeError(c, apperror.ErrForbidden)
			return
		}
		if allowed, retryAfter := localAuthLimiter.AllowWithLimit("mfa_disable:user:"+access.Principal.SubjectID, localLoginLimit); !allowed {
			writeRateLimited(c, retryAfter)
			return
		}
		var input httpapi.MFADisableRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		status, err := deps.Identity.DisableMFA(c.Request.Context(), access.Principal, input.Code, input.CurrentPassword)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.MFAStatus(status))
	})
	protectedMFA.POST("/recovery-codes/regenerate", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if !requireSessionCredential(c) {
			return
		}
		access := accessContext(c)
		if access.DevIdentity {
			writeError(c, apperror.ErrForbidden)
			return
		}
		if allowed, retryAfter := localAuthLimiter.AllowWithLimit("mfa_regen:user:"+access.Principal.SubjectID, localLoginLimit); !allowed {
			writeRateLimited(c, retryAfter)
			return
		}
		var input httpapi.MFARecoveryCodesRegenerateRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		codes, err := deps.Identity.RegenerateMFARecoveryCodes(c.Request.Context(), access.Principal, input.Code)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.MFARecoveryCodes(codes))
	})

	apiKeys := protected.Group("/api-keys")
	apiKeys.GET("", func(c *gin.Context) {
		if !requireSessionCredential(c) {
			return
		}
		rows, err := deps.Identity.ListAPIKeys(c.Request.Context(), accessContext(c).Principal)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.APIKeyList{Items: views.APIKeys(rows)})
	})
	apiKeys.POST("", func(c *gin.Context) {
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.APIKeyCreateRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		view, token, err := deps.Identity.CreateAPIKey(c.Request.Context(), accessContext(c).Principal, views.CreateAPIKeyInput(input))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusCreated, httpapi.APIKeyCreateResponse{APIKey: views.APIKey(view), Token: token})
	})
	apiKeys.DELETE("/:id", func(c *gin.Context) {
		if !requireSessionCredential(c) {
			return
		}
		if err := deps.Identity.RevokeAPIKey(c.Request.Context(), accessContext(c).Principal, c.Param("id")); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	tenantMembers := protected.Group("/tenant/members")
	tenantMembers.GET("", func(c *gin.Context) {
		if !requireSessionCredential(c) {
			return
		}
		rows, err := deps.Authorization.ListTenantMembers(c.Request.Context(), accessContext(c).Principal)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.TenantMemberList{Items: views.TenantMembers(rows)})
	})
	tenantMembers.POST("", func(c *gin.Context) {
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.TenantMemberCreateRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		view, err := deps.Authorization.AddTenantMember(c.Request.Context(), accessContext(c).Principal, input.UserID, input.Role)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusCreated, views.TenantMember(view))
	})
	tenantMembers.PATCH("/:userID", func(c *gin.Context) {
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.TenantMemberUpdateRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		if err := deps.Authorization.UpdateTenantMember(c.Request.Context(), accessContext(c).Principal, c.Param("userID"), input.Role); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})
	tenantMembers.DELETE("/:userID", func(c *gin.Context) {
		if !requireSessionCredential(c) {
			return
		}
		if err := deps.Authorization.RemoveTenantMember(c.Request.Context(), accessContext(c).Principal, c.Param("userID")); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	protected.GET("/audit", func(c *gin.Context) {
		if !requireSessionCredential(c) {
			return
		}
		page, err := deps.Authorization.QueryAuditPage(c.Request.Context(), accessContext(c).Principal, parseAuditQuery(c))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.AuditEventList{
			Items: views.AuditEvents(page.Items), Total: page.Total, Limit: page.Limit, Offset: page.Offset,
		})
	})
}

func parseAuditQuery(c *gin.Context) authz.AuditQuery {
	query := authz.AuditQuery{
		ActorID:      c.Query("actorId"),
		Action:       c.Query("action"),
		ResourceType: c.Query("resourceType"),
		ResourceID:   c.Query("resourceId"),
		Limit:        intQuery(c, "limit"),
		Offset:       intQuery(c, "offset"),
	}
	if raw := strings.TrimSpace(c.Query("allowed")); raw != "" {
		allowed := raw == "true" || raw == "1"
		query.Allowed = &allowed
	}
	return query
}

func mfaChallengeCookieTTL(cfg config.Config, expiresAt *time.Time) int {
	ttl := cfg.Auth.MFA.ChallengeTTLSeconds
	if ttl <= 0 {
		ttl = 300
	}
	if ttl < 60 {
		ttl = 60
	}
	if ttl > 600 {
		ttl = 600
	}
	if expiresAt != nil {
		if remaining := int(time.Until(*expiresAt).Seconds()); remaining > 0 && remaining <= ttl {
			return remaining
		}
	}
	return ttl
}

func setMFAChallengeCookie(c *gin.Context, cfg config.Config, token string, expiresAt *time.Time) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     mfaChallengeCookie,
		Value:    token,
		Path:     mfaChallengeCookiePath,
		MaxAge:   mfaChallengeCookieTTL(cfg, expiresAt),
		HttpOnly: true,
		Secure:   cfg.Auth.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

func clearMFAChallengeCookie(c *gin.Context, cfg config.Config) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     mfaChallengeCookie,
		Value:    "",
		Path:     mfaChallengeCookiePath,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   cfg.Auth.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

func clearOIDCNextCookie(c *gin.Context, cfg config.Config) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     oidcNextCookie,
		Value:    "",
		Path:     "/api/v1/auth",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   cfg.Auth.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

func sanitizeNextPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/\\") {
		return ""
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] == 0x7f || trimmed[i] == '\\' {
			return ""
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" {
		return ""
	}
	lowerPath := strings.ToLower(parsed.Path)
	if lowerPath == "/login" || strings.HasPrefix(lowerPath, "/login/") {
		return ""
	}
	return trimmed
}
