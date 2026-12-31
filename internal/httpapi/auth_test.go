package httpapi

import (
	"net/http"
	"testing"
)

func TestAuthEndpointsSetCacheControlNoStore(t *testing.T) {
	router, _ := newAuthFlowRouter(t)

	endpoints := []struct {
		name string
		path string
		body string
	}{
		{"local login", "/api/v1/auth/local/login", `{"email":"a@b.test","password":"InitPassword#2026!"}`},
		{"ldap login", "/api/v1/auth/ldap/login", `{"username":"alice","password":"secret"}`},
		{"local change password", "/api/v1/auth/local/change-password", `{"currentPassword":"a","newPassword":"b"}`},
		{"refresh", "/api/v1/auth/refresh", `{}`},
		{"mfa disable", "/api/v1/auth/mfa/disable", `{"code":"123456"}`},
	}

	// Obtain a valid session cookie so protected endpoints (e.g. /auth/mfa/disable)
	// actually reach their route handler rather than short-circuiting in auth middleware.
	devLogin := authRequest(t, router, http.MethodPost, "/api/v1/auth/dev-login", `{"userId":"owner-a","tenantId":"tenant-a"}`)
	if devLogin.Code != http.StatusOK {
		t.Fatalf("dev-login = %d: %s", devLogin.Code, devLogin.Body.String())
	}
	var sessionCookie *http.Cookie
	for _, cookie := range devLogin.Result().Cookies() {
		if cookie.Name == "rag_session" && cookie.Value != "" {
			sessionCookie = cookie
			break
		}
	}
	if sessionCookie == nil {
		t.Fatal("expected rag_session cookie from dev-login")
	}

	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			rec := authRequest(t, router, http.MethodPost, ep.path, ep.body, sessionCookie)
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("POST %s status=%d Cache-Control=%q, want no-store", ep.path, rec.Code, got)
			}
		})
	}
}
