package httpapi

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
)

// A spoofed X-Forwarded-For from an untrusted peer must not become the
// principal's audit IP. Gin trusts every proxy unless the router configures a
// trusted chain, so this is the routing-level half of the A5 guarantee.
func TestSpoofedForwardedForDoesNotChangeAuditIP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := NewRouter(config.Config{AppEnv: "test"})
	var auditIP string
	router.POST("/audit-ip", func(c *gin.Context) {
		auditIP = withRequestMetadata(c, authz.Principal{}, "").IPAddress
		c.Status(http.StatusNoContent)
	})

	request := httptest.NewRequest(http.MethodPost, "/audit-ip", nil)
	request.RemoteAddr = "192.0.2.10:3456"
	request.Header.Set("X-Forwarded-For", "203.0.113.7")
	router.ServeHTTP(httptest.NewRecorder(), request)

	if auditIP != "192.0.2.10" {
		t.Fatalf("spoofed forwarded header changed the audit IP: got %q, want the TCP peer 192.0.2.10", auditIP)
	}
}

// Trusted proxy entries are the only peers whose forwarded headers are read.
// A trusted peer contributes its client address; an untrusted peer cannot.
func TestTrustedProxyChainResolvesForwardedClient(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := NewRouter(config.Config{AppEnv: "test", TrustedProxies: []string{"192.0.2.0/24"}})
	var auditIP string
	router.GET("/audit-ip", func(c *gin.Context) {
		auditIP = withRequestMetadata(c, authz.Principal{}, "").IPAddress
		c.Status(http.StatusNoContent)
	})

	cases := []struct {
		name       string
		remoteAddr string
		forwarded  string
		want       string
	}{
		{"trusted peer contributes the client", "192.0.2.10:3456", "203.0.113.7", "203.0.113.7"},
		{"trusted chain drops its own hop", "192.0.2.10:3456", "203.0.113.7, 192.0.2.20", "203.0.113.7"},
		{"untrusted peer is the client", "198.51.100.9:3456", "203.0.113.7", "198.51.100.9"},
		{"malformed value falls back to the peer", "192.0.2.10:3456", "not-an-ip", "192.0.2.10"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/audit-ip", nil)
			request.RemoteAddr = testCase.remoteAddr
			request.Header.Set("X-Forwarded-For", testCase.forwarded)
			router.ServeHTTP(httptest.NewRecorder(), request)
			if auditIP != testCase.want {
				t.Fatalf("audit IP = %q, want %q", auditIP, testCase.want)
			}
		})
	}
}

func TestCookieSessionAllowsCrossSiteRead(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := config.Config{AppEnv: "test"}
	cfg.Auth.CookieName = "rag_session"
	router := NewRouter(cfg)
	router.GET("/read", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	request := httptest.NewRequest(http.MethodGet, "http://api.example.com/read", nil)
	request.Host = "api.example.com"
	request.AddCookie(&http.Cookie{Name: cfg.Auth.CookieName, Value: "session-token"})
	request.Header.Set("Origin", "https://evil.example")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusNoContent {
		t.Fatalf("safe methods must not be blocked by CSRF protection, got %d", recorder.Code)
	}
}

// A session cookie must not authenticate a cross-site state-changing request.
// SameSite=Lax covers cross-site form posts, but same-site sibling origins still
// send the cookie, so the router checks Origin/Referer as well.
func TestCookieSessionRejectsCrossSiteWrite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := config.Config{AppEnv: "test", WebPublicURL: "http://localhost:5173"}
	cfg.Auth.CookieName = "rag_session"
	router := NewRouter(cfg)
	router.POST("/write", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	cases := []struct {
		name    string
		cookie  bool
		origin  string
		referer string
		want    int
	}{
		{"cross-site origin", true, "https://evil.example", "", http.StatusForbidden},
		{"cross-site referer", true, "", "https://evil.example/write", http.StatusForbidden},
		{"opaque origin", true, "null", "", http.StatusForbidden},
		{"same-origin", true, "https://api.example.com", "", http.StatusNoContent},
		{"configured web origin", true, "http://localhost:5173", "", http.StatusNoContent},
		{"same-host lan web port", true, "http://192.168.6.45:5173", "", http.StatusNoContent},
		{"api client without cookie", false, "https://evil.example", "", http.StatusNoContent},
		{"non-browser cookie client", true, "", "", http.StatusNoContent},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "http://api.example.com/write", nil)
			request.Host = "api.example.com"
			if testCase.name == "same-host lan web port" {
				request.Host = "192.168.6.45:8082"
			}
			if testCase.cookie {
				request.AddCookie(&http.Cookie{Name: cfg.Auth.CookieName, Value: "session-token"})
			}
			if testCase.origin != "" {
				request.Header.Set("Origin", testCase.origin)
			}
			if testCase.referer != "" {
				request.Header.Set("Referer", testCase.referer)
			}
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			if recorder.Code != testCase.want {
				t.Fatalf("expected %d, got %d: %s", testCase.want, recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestCSRFSchemeEnforcementAndGlobalSecurityHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := config.Config{
		AppEnv:         "production",
		WebPublicURL:   "https://app.example.com",
		TrustedProxies: []string{"192.0.2.0/24"},
	}
	cfg.Auth.CookieName = "rag_session"
	cfg.Auth.CookieSecure = true

	router := NewRouter(cfg)
	router.POST("/write", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	// Baseline security headers are set globally on responses.
	healthRec := httptest.NewRecorder()
	router.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if got := healthRec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := healthRec.Header().Get("Referrer-Policy"); got != "strict-origin-when-cross-origin" {
		t.Fatalf("Referrer-Policy = %q, want strict-origin-when-cross-origin", got)
	}
	if got := healthRec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options = %q, want DENY", got)
	}

	cases := []struct {
		name   string
		origin string
		tls    bool
		want   int
	}{
		{"http downgrade against https WebPublicURL", "http://app.example.com", false, http.StatusForbidden},
		{"matching https WebPublicURL", "https://app.example.com", false, http.StatusNoContent},
		{"http downgrade against secure same host", "http://api.example.com", true, http.StatusForbidden},
		{"matching https same host", "https://api.example.com", true, http.StatusNoContent},
		{"non-http scheme rejected", "ftp://app.example.com", false, http.StatusForbidden},
		{"javascript scheme rejected", "javascript://api.example.com", false, http.StatusForbidden},
		{"origin with userinfo rejected", "https://evil@app.example.com", false, http.StatusForbidden},
		{"origin with path rejected", "https://app.example.com/evil", false, http.StatusForbidden},
		{"origin with query rejected", "https://app.example.com?x=1", false, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "https://api.example.com/write", nil)
			req.Host = "api.example.com"
			if tc.tls {
				req.TLS = &tls.ConnectionState{}
			}
			req.AddCookie(&http.Cookie{Name: cfg.Auth.CookieName, Value: "session-token"})
			req.Header.Set("Origin", tc.origin)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("Origin=%q got status %d, want %d: %s", tc.origin, rec.Code, tc.want, rec.Body.String())
			}
		})
	}

	// Sanitize filenames used in Content-Disposition export headers.
	if got := sanitizeFilename("audit\";\r\nX-Injected:1/../evil.csv"); got != "audit____X-Injected_1_.._evil.csv" {
		t.Fatalf("sanitizeFilename produced unexpected value %q", got)
	}

	// Multi-hop X-Forwarded-Proto header uses the client-facing first hop.
	if got := firstForwardedProto("https, http"); got != "https" {
		t.Fatalf("firstForwardedProto(https, http) = %q, want https", got)
	}
	if got := firstForwardedProto("ftp, https"); got != "" {
		t.Fatalf("firstForwardedProto(ftp, https) = %q, want empty", got)
	}
}

func TestMFAChallengeCookieRejectsCrossOriginWrite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := config.Config{
		AppEnv:       "production",
		WebPublicURL: "https://app.example.com",
	}
	cfg.Auth.CookieName = "rag_session"
	cfg.Auth.CookieSecure = true

	router := NewRouter(cfg)
	router.POST("/api/v1/auth/mfa/verify", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	cases := []struct {
		name    string
		origin  string
		referer string
		want    int
	}{
		{"sibling origin rejected", "https://sibling.example.com", "", http.StatusForbidden},
		{"cross-site origin rejected", "https://evil.example", "", http.StatusForbidden},
		{"cross-site referer rejected", "", "https://evil.example/login", http.StatusForbidden},
		{"opaque origin rejected", "null", "", http.StatusForbidden},
		{"http scheme downgrade rejected", "http://app.example.com", "", http.StatusForbidden},
		{"same-origin allowed", "https://api.example.com", "", http.StatusNoContent},
		{"configured web origin allowed", "https://app.example.com", "", http.StatusNoContent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "https://api.example.com/api/v1/auth/mfa/verify", nil)
			req.Host = "api.example.com"
			req.TLS = &tls.ConnectionState{}
			req.AddCookie(&http.Cookie{Name: mfaChallengeCookie, Value: "challenge-jwt"})
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.referer != "" {
				req.Header.Set("Referer", tc.referer)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("Origin=%q Referer=%q got %d, want %d: %s", tc.origin, tc.referer, rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}
