package httpapi

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
)

func TestNestedProtectedGroupInheritsAuthentication(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := config.Config{AppEnv: "test", Auth: config.AuthConfig{DevAuthEnabled: false}}
	router := gin.New()
	api := router.Group("/api/v1")
	protected := api.Group("")
	protected.Use(authenticationMiddleware(cfg, MiddlewareDeps{}))
	nested := protected.Group("/new-surface")
	nested.GET("/items", func(c *gin.Context) { c.Status(http.StatusOK) })

	request := httptest.NewRequest(http.MethodGet, "/api/v1/new-surface/items", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("new protected subgroup status = %d, want 401", recorder.Code)
	}
}

func TestRegisterRoutesMountsAuthenticationOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := config.Config{AppEnv: "test", Auth: config.AuthConfig{DevAuthEnabled: false}}
	router := NewRouterWithReadiness(cfg, slog.Default(), observability.New(), nil)
	RegisterRoutes(router, cfg, RouteDeps{}, slog.Default())

	request := httptest.NewRequest(http.MethodGet, "/api/v1/knowledge-bases", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("protected route status = %d, want 401", recorder.Code)
	}
}

func TestAllowedWhilePasswordChangeRequiredAndMFASetupRequired(t *testing.T) {
	gin.SetMode(gin.TestMode)

	checkRoute := func(fn func(*gin.Context) bool, method, routePath string) bool {
		t.Helper()
		var got bool
		r := gin.New()
		r.Handle(method, routePath, func(c *gin.Context) {
			got = fn(c)
			c.Status(http.StatusOK)
		})
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, routePath, nil))
		return got
	}

	pwCases := []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodGet, "/api/v1/me", true},
		{http.MethodPost, "/api/v1/auth/local/change-password", true},
		{http.MethodPost, "/api/v1/auth/logout", true},
		{http.MethodGet, "/api/v1/auth/logout", false},
		{http.MethodGet, "/api/v1/auth/mfa/status", false},
		{http.MethodPost, "/api/v1/auth/mfa/setup", false},
		{http.MethodGet, "/api/v1/tenant/members", false},
	}
	for _, tc := range pwCases {
		if got := checkRoute(allowedWhilePasswordChangeRequired, tc.method, tc.path); got != tc.want {
			t.Fatalf("allowedWhilePasswordChangeRequired(%s %s) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}

	mfaCases := []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodGet, "/api/v1/me", true},
		{http.MethodPost, "/api/v1/auth/logout", true},
		{http.MethodGet, "/api/v1/auth/mfa/status", true},
		{http.MethodPost, "/api/v1/auth/mfa/setup", true},
		{http.MethodPost, "/api/v1/auth/mfa/confirm", true},
		{http.MethodPost, "/api/v1/auth/local/change-password", false},
		{http.MethodPost, "/api/v1/auth/mfa/disable", false},
		{http.MethodPost, "/api/v1/auth/mfa/recovery-codes/regenerate", false},
		{http.MethodGet, "/api/v1/tenant/members", false},
	}
	for _, tc := range mfaCases {
		if got := checkRoute(allowedWhileMFASetupRequired, tc.method, tc.path); got != tc.want {
			t.Fatalf("allowedWhileMFASetupRequired(%s %s) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}
