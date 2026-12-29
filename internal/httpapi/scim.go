package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

const (
	scimContentType  = "application/scim+json; charset=utf-8"
	scimPrincipalKey = "scim_principal"
)

// RegisterSCIMRoutes wires both the tenant-admin SCIM token management surface
// (session-authenticated) and the RFC 7643/7644 SCIM 2.0 provisioning surface
// (dedicated tenant-scoped SCIM bearer token authentication).
func RegisterSCIMRoutes(api, protected *gin.RouterGroup, cfg config.Config, deps AuthDeps, mw MiddlewareDeps, logger *slog.Logger) {
	tokens := protected.Group("/scim/tokens")
	tokens.GET("", func(c *gin.Context) {
		if !requireSessionCredential(c) {
			return
		}
		rows, err := deps.Identity.ListSCIMTokens(c.Request.Context(), accessContext(c).Principal)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.SCIMTokenList{Items: views.SCIMTokens(rows)})
	})
	tokens.POST("", func(c *gin.Context) {
		if !requireSessionCredential(c) {
			return
		}
		var input httpapi.SCIMTokenCreateRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		view, token, err := deps.Identity.CreateSCIMToken(c.Request.Context(), accessContext(c).Principal, views.CreateSCIMTokenInput(input))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusCreated, httpapi.SCIMTokenCreateResponse{
			SCIMToken: views.SCIMToken(view),
			Token:     token,
		})
	})
	tokens.DELETE("/:id", func(c *gin.Context) {
		if !requireSessionCredential(c) {
			return
		}
		if err := deps.Identity.RevokeSCIMToken(c.Request.Context(), accessContext(c).Principal, c.Param("id")); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	scim := api.Group("/scim/v2")
	scim.Use(scimAuthMiddleware(mw, logger))

	scim.GET("/ServiceProviderConfig", func(c *gin.Context) {
		base := scimBaseURL(c, cfg)
		writeSCIMJSON(c, http.StatusOK, httpapi.SCIMServiceProviderConfig{
			Schemas:        []string{identity.SCIMSchemaServiceProviderConf},
			Patch:          httpapi.SCIMFeatureSupport{Supported: true},
			Bulk:           httpapi.SCIMBulkSupport{Supported: false, MaxOperations: 0, MaxPayloadSize: 0},
			Filter:         httpapi.SCIMFilterSupport{Supported: true, MaxResults: 200},
			ChangePassword: httpapi.SCIMFeatureSupport{Supported: false},
			Sort:           httpapi.SCIMFeatureSupport{Supported: false},
			ETag:           httpapi.SCIMFeatureSupport{Supported: false},
			AuthenticationSchemes: []httpapi.SCIMAuthScheme{
				{
					Type:        "oauthbearertoken",
					Name:        "OAuth Bearer Token",
					Description: "Tenant-scoped SCIM 2.0 bearer token issued by a tenant owner or admin",
					Primary:     true,
				},
			},
			Meta: httpapi.SCIMMeta{
				ResourceType: "ServiceProviderConfig",
				Location:     base + "/ServiceProviderConfig",
			},
		})
	})

	scim.GET("/ResourceTypes", func(c *gin.Context) {
		base := scimBaseURL(c, cfg)
		resources := []httpapi.SCIMResourceType{
			{
				Schemas:     []string{identity.SCIMSchemaResourceType},
				ID:          "User",
				Name:        "User",
				Endpoint:    "/Users",
				Description: "Tenant SCIM user account",
				Schema:      identity.SCIMSchemaUser,
				Meta:        httpapi.SCIMMeta{ResourceType: "ResourceType", Location: base + "/ResourceTypes/User"},
			},
			{
				Schemas:     []string{identity.SCIMSchemaResourceType},
				ID:          "Group",
				Name:        "Group",
				Endpoint:    "/Groups",
				Description: "Tenant SCIM group mapped to platform tenant roles",
				Schema:      identity.SCIMSchemaGroup,
				Meta:        httpapi.SCIMMeta{ResourceType: "ResourceType", Location: base + "/ResourceTypes/Group"},
			},
		}
		writeSCIMJSON(c, http.StatusOK, httpapi.SCIMResourceTypeListResponse{
			Schemas:      []string{identity.SCIMSchemaListResponse},
			TotalResults: len(resources),
			StartIndex:   1,
			ItemsPerPage: len(resources),
			Resources:    resources,
		})
	})

	scim.GET("/Schemas", func(c *gin.Context) {
		base := scimBaseURL(c, cfg)
		resources := []httpapi.SCIMSchemaDefinition{
			{
				Schemas:     []string{identity.SCIMSchemaSchema},
				ID:          identity.SCIMSchemaUser,
				Name:        "User",
				Description: "Core SCIM 2.0 User schema",
				Attributes: []httpapi.SCIMSchemaAttribute{
					{Name: "userName", Type: "string", MultiValued: false, Required: true, CaseExact: false, Mutability: "readWrite", Returned: "default", Uniqueness: "server"},
					{Name: "displayName", Type: "string", MultiValued: false, Required: false, CaseExact: false, Mutability: "readWrite", Returned: "default", Uniqueness: "none"},
					{Name: "active", Type: "boolean", MultiValued: false, Required: false, Mutability: "readWrite", Returned: "default", Uniqueness: "none"},
					{Name: "emails", Type: "complex", MultiValued: true, Required: false, Mutability: "readWrite", Returned: "default", Uniqueness: "none"},
					{Name: "groups", Type: "complex", MultiValued: true, Required: false, Mutability: "readOnly", Returned: "default", Uniqueness: "none"},
				},
				Meta: httpapi.SCIMMeta{ResourceType: "Schema", Location: base + "/Schemas/" + identity.SCIMSchemaUser},
			},
			{
				Schemas:     []string{identity.SCIMSchemaSchema},
				ID:          identity.SCIMSchemaGroup,
				Name:        "Group",
				Description: "Core SCIM 2.0 Group schema",
				Attributes: []httpapi.SCIMSchemaAttribute{
					{Name: "displayName", Type: "string", MultiValued: false, Required: true, CaseExact: false, Mutability: "readWrite", Returned: "default", Uniqueness: "server"},
					{Name: "members", Type: "complex", MultiValued: true, Required: false, Mutability: "readWrite", Returned: "default", Uniqueness: "none"},
				},
				Meta: httpapi.SCIMMeta{ResourceType: "Schema", Location: base + "/Schemas/" + identity.SCIMSchemaGroup},
			},
		}
		writeSCIMJSON(c, http.StatusOK, httpapi.SCIMSchemaListResponse{
			Schemas:      []string{identity.SCIMSchemaListResponse},
			TotalResults: len(resources),
			StartIndex:   1,
			ItemsPerPage: len(resources),
			Resources:    resources,
		})
	})

	scim.GET("/Users", func(c *gin.Context) {
		startIndex, count, countProvided, err := parseSCIMPageQuery(c)
		if err != nil {
			writeSCIMError(c, err)
			return
		}
		list, err := deps.Identity.ListSCIMUsers(c.Request.Context(), scimPrincipal(c), c.Query("filter"), startIndex, count, countProvided)
		if err != nil {
			writeSCIMError(c, err)
			return
		}
		writeSCIMJSON(c, http.StatusOK, views.SCIMUserList(list, scimBaseURL(c, cfg)))
	})

	scim.POST("/Users", func(c *gin.Context) {
		var req httpapi.SCIMUserWriteRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			writeSCIMError(c, err)
			return
		}
		created, err := deps.Identity.CreateSCIMUser(c.Request.Context(), scimPrincipal(c), views.SCIMUserInput(req))
		if err != nil {
			writeSCIMError(c, err)
			return
		}
		payload := views.SCIMUser(created, scimBaseURL(c, cfg))
		c.Header("Location", payload.Meta.Location)
		writeSCIMJSON(c, http.StatusCreated, payload)
	})

	scim.GET("/Users/:id", func(c *gin.Context) {
		user, err := deps.Identity.GetSCIMUser(c.Request.Context(), scimPrincipal(c), c.Param("id"))
		if err != nil {
			writeSCIMError(c, err)
			return
		}
		writeSCIMJSON(c, http.StatusOK, views.SCIMUser(user, scimBaseURL(c, cfg)))
	})

	scim.PUT("/Users/:id", func(c *gin.Context) {
		var req httpapi.SCIMUserWriteRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			writeSCIMError(c, err)
			return
		}
		updated, err := deps.Identity.ReplaceSCIMUser(c.Request.Context(), scimPrincipal(c), c.Param("id"), views.SCIMUserInput(req))
		if err != nil {
			writeSCIMError(c, err)
			return
		}
		writeSCIMJSON(c, http.StatusOK, views.SCIMUser(updated, scimBaseURL(c, cfg)))
	})

	scim.PATCH("/Users/:id", func(c *gin.Context) {
		var req httpapi.SCIMPatchRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			writeSCIMError(c, err)
			return
		}
		if err := validateSCIMPatchSchemas(req.Schemas); err != nil {
			writeSCIMError(c, err)
			return
		}
		updated, err := deps.Identity.PatchSCIMUser(c.Request.Context(), scimPrincipal(c), c.Param("id"), views.SCIMPatchOps(req))
		if err != nil {
			writeSCIMError(c, err)
			return
		}
		writeSCIMJSON(c, http.StatusOK, views.SCIMUser(updated, scimBaseURL(c, cfg)))
	})

	scim.DELETE("/Users/:id", func(c *gin.Context) {
		if err := deps.Identity.DeleteSCIMUser(c.Request.Context(), scimPrincipal(c), c.Param("id")); err != nil {
			writeSCIMError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	scim.GET("/Groups", func(c *gin.Context) {
		startIndex, count, countProvided, err := parseSCIMPageQuery(c)
		if err != nil {
			writeSCIMError(c, err)
			return
		}
		list, err := deps.Identity.ListSCIMGroups(c.Request.Context(), scimPrincipal(c), c.Query("filter"), startIndex, count, countProvided)
		if err != nil {
			writeSCIMError(c, err)
			return
		}
		writeSCIMJSON(c, http.StatusOK, views.SCIMGroupList(list, scimBaseURL(c, cfg)))
	})

	scim.POST("/Groups", func(c *gin.Context) {
		var req httpapi.SCIMGroupWriteRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			writeSCIMError(c, err)
			return
		}
		created, err := deps.Identity.CreateSCIMGroup(c.Request.Context(), scimPrincipal(c), views.SCIMGroupInput(req))
		if err != nil {
			writeSCIMError(c, err)
			return
		}
		payload := views.SCIMGroup(created, scimBaseURL(c, cfg))
		c.Header("Location", payload.Meta.Location)
		writeSCIMJSON(c, http.StatusCreated, payload)
	})

	scim.GET("/Groups/:id", func(c *gin.Context) {
		group, err := deps.Identity.GetSCIMGroup(c.Request.Context(), scimPrincipal(c), c.Param("id"))
		if err != nil {
			writeSCIMError(c, err)
			return
		}
		writeSCIMJSON(c, http.StatusOK, views.SCIMGroup(group, scimBaseURL(c, cfg)))
	})

	scim.PUT("/Groups/:id", func(c *gin.Context) {
		var req httpapi.SCIMGroupWriteRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			writeSCIMError(c, err)
			return
		}
		updated, err := deps.Identity.ReplaceSCIMGroup(c.Request.Context(), scimPrincipal(c), c.Param("id"), views.SCIMGroupInput(req))
		if err != nil {
			writeSCIMError(c, err)
			return
		}
		writeSCIMJSON(c, http.StatusOK, views.SCIMGroup(updated, scimBaseURL(c, cfg)))
	})

	scim.PATCH("/Groups/:id", func(c *gin.Context) {
		var req httpapi.SCIMPatchRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			writeSCIMError(c, err)
			return
		}
		if err := validateSCIMPatchSchemas(req.Schemas); err != nil {
			writeSCIMError(c, err)
			return
		}
		updated, err := deps.Identity.PatchSCIMGroup(c.Request.Context(), scimPrincipal(c), c.Param("id"), views.SCIMPatchOps(req))
		if err != nil {
			writeSCIMError(c, err)
			return
		}
		writeSCIMJSON(c, http.StatusOK, views.SCIMGroup(updated, scimBaseURL(c, cfg)))
	})

	scim.DELETE("/Groups/:id", func(c *gin.Context) {
		if err := deps.Identity.DeleteSCIMGroup(c.Request.Context(), scimPrincipal(c), c.Param("id")); err != nil {
			writeSCIMError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})
}

func scimAuthMiddleware(mw MiddlewareDeps, logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		if mw.Identity == nil || !mw.Identity.SCIMEnabled() {
			writeSCIMError(c, &identity.SCIMError{
				Status: http.StatusNotFound,
				Detail: "SCIM provisioning is not enabled",
			})
			return
		}
		raw := bearerToken(c)
		if raw == "" {
			writeSCIMError(c, apperror.ErrUnauthenticated)
			return
		}
		principal, err := mw.Identity.AuthenticateSCIMToken(c.Request.Context(), raw)
		if err != nil {
			if logger != nil {
				logger.Warn("scim_auth_failed", "path", c.Request.URL.Path, "error", err)
			}
			writeSCIMError(c, err)
			return
		}
		requestID := strings.TrimSpace(c.GetHeader("X-Request-ID"))
		principal.RequestID = requestID
		principal.IPAddress = clientIP(c)
		principal.UserAgent = c.Request.UserAgent()
		if mw.Limiter != nil && !mw.Limiter.Allow(principal.TenantID) {
			seconds := int(math.Ceil(mw.Limiter.RetryAfter().Seconds()))
			if seconds <= 0 {
				seconds = 60
			}
			c.Header("Retry-After", strconv.Itoa(seconds))
			writeSCIMError(c, apperror.ErrRateLimited)
			return
		}
		c.Set(scimPrincipalKey, principal)
		c.Set(accessContextKey, authz.AccessContext{
			Principal: authz.Principal{
				SubjectID:      principal.ActorID,
				TenantID:       principal.TenantID,
				CredentialType: "scim_token",
				CredentialID:   principal.TokenID,
				RequestID:      principal.RequestID,
				IPAddress:      principal.IPAddress,
				UserAgent:      principal.UserAgent,
			},
			RequestID: requestID,
		})
		c.Request = c.Request.WithContext(tenantdb.WithTenant(c.Request.Context(), principal.TenantID))
		c.Next()
	}
}

func scimPrincipal(c *gin.Context) identity.SCIMPrincipal {
	value, exists := c.Get(scimPrincipalKey)
	if !exists {
		return identity.SCIMPrincipal{}
	}
	return value.(identity.SCIMPrincipal)
}

func scimBaseURL(c *gin.Context, cfg config.Config) string {
	host := strings.TrimSpace(c.Request.Host)
	if host == "" {
		return "/api/v1/scim/v2"
	}
	scheme := "http"
	if c.Request.TLS != nil || (len(cfg.TrustedProxies) > 0 && strings.EqualFold(strings.TrimSpace(c.GetHeader("X-Forwarded-Proto")), "https")) {
		scheme = "https"
	}
	return scheme + "://" + host + "/api/v1/scim/v2"
}

func parseSCIMPageQuery(c *gin.Context) (startIndex, count int, countProvided bool, err error) {
	startIndex = 1
	if raw := strings.TrimSpace(c.Query("startIndex")); raw != "" {
		parsed, parseErr := strconv.Atoi(raw)
		if parseErr != nil {
			return 0, 0, false, &identity.SCIMError{
				Status:   http.StatusBadRequest,
				SCIMType: "invalidValue",
				Detail:   "startIndex must be an integer",
			}
		}
		startIndex = parsed
	}
	if raw := strings.TrimSpace(c.Query("count")); raw != "" {
		parsed, parseErr := strconv.Atoi(raw)
		if parseErr != nil {
			return 0, 0, false, &identity.SCIMError{
				Status:   http.StatusBadRequest,
				SCIMType: "invalidValue",
				Detail:   "count must be an integer",
			}
		}
		count = parsed
		countProvided = true
	}
	return startIndex, count, countProvided, nil
}

func validateSCIMPatchSchemas(schemas []string) error {
	if len(schemas) == 0 {
		return nil
	}
	for _, schema := range schemas {
		if strings.EqualFold(strings.TrimSpace(schema), identity.SCIMSchemaPatchOp) {
			return nil
		}
	}
	return &identity.SCIMError{
		Status:   http.StatusBadRequest,
		SCIMType: "invalidSyntax",
		Detail:   "schemas must include " + identity.SCIMSchemaPatchOp,
	}
}

func writeSCIMJSON(c *gin.Context, status int, payload any) {
	c.Header("Content-Type", scimContentType)
	c.Status(status)
	_ = json.NewEncoder(c.Writer).Encode(payload)
}

func writeSCIMError(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	scimType := ""
	detail := "internal server error"
	var scimErr *identity.SCIMError
	var syntaxError *json.SyntaxError
	var typeError *json.UnmarshalTypeError
	var maxBytesError *http.MaxBytesError
	var validation *apperror.ValidationError
	var fieldErrors validator.ValidationErrors
	switch {
	case errors.As(err, &scimErr):
		status = scimErr.Status
		scimType = scimErr.SCIMType
		detail = scimErr.Detail
	case errors.As(err, &maxBytesError):
		status = http.StatusRequestEntityTooLarge
		scimType = "tooMany"
		detail = "request payload exceeds limit"
	case errors.Is(err, apperror.ErrUnauthenticated):
		status = http.StatusUnauthorized
		detail = "authentication required"
	case errors.Is(err, apperror.ErrForbidden):
		status = http.StatusForbidden
		detail = "forbidden"
	case errors.Is(err, apperror.ErrNotFound):
		status = http.StatusNotFound
		detail = "resource not found"
	case errors.Is(err, apperror.ErrConflict):
		status = http.StatusConflict
		scimType = "uniqueness"
		detail = "resource conflict"
	case errors.Is(err, apperror.ErrRateLimited):
		status = http.StatusTooManyRequests
		detail = "rate limit exceeded"
	case errors.As(err, &validation):
		status = http.StatusBadRequest
		scimType = "invalidValue"
		detail = validation.Error()
	case errors.As(err, &fieldErrors):
		status = http.StatusBadRequest
		scimType = "invalidValue"
		detail = "request validation failed"
	case errors.As(err, &syntaxError), errors.As(err, &typeError), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		status = http.StatusBadRequest
		scimType = "invalidSyntax"
		detail = "invalid JSON payload"
	}
	c.Set(errorCodeCtxKey, strconv.Itoa(status))
	c.Abort()
	writeSCIMJSON(c, status, httpapi.SCIMErrorResponse{
		Schemas:  []string{identity.SCIMSchemaError},
		Status:   strconv.Itoa(status),
		SCIMType: scimType,
		Detail:   detail,
	})
}
