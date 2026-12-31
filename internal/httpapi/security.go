package httpapi

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/config"
)

// clientIP returns the client address resolved through the configured trusted
// proxy chain. A trusted proxy that forwards a malformed value is ignored in
// favour of the TCP peer, so audit rows always carry a parseable address.
func clientIP(c *gin.Context) string {
	if ip := net.ParseIP(c.ClientIP()); ip != nil {
		return ip.String()
	}
	return c.RemoteIP()
}

// securityHeadersMiddleware applies baseline browser hardening headers to every
// HTTP response.
func securityHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		c.Header("X-Frame-Options", "DENY")
		c.Next()
	}
}

// csrfProtection rejects cookie-authenticated unsafe requests that a browser
// attributes to another origin. SameSite=Lax stops cross-site form posts from
// carrying the session cookie, but a sibling origin on the same site still
// does, so the source is checked explicitly. Bearer and API-key requests are
// not CSRF-able because browsers never attach those credentials automatically.
func csrfProtection(cfg config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		if isSafeMethod(c.Request.Method) || !(hasSessionCookie(c, cfg) || hasMFAChallengeCookie(c)) || requestOriginAllowed(c, cfg) {
			c.Next()
			return
		}
		writeError(c, apperror.ErrForbidden)
	}
}

func isSafeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	default:
		return false
	}
}

func hasSessionCookie(c *gin.Context, cfg config.Config) bool {
	name := strings.TrimSpace(cfg.Auth.CookieName)
	if name == "" {
		return false
	}
	value, err := c.Cookie(name)
	return err == nil && value != ""
}

func hasMFAChallengeCookie(c *gin.Context) bool {
	value, err := c.Cookie(mfaChallengeCookie)
	return err == nil && strings.TrimSpace(value) != ""
}

// requestOriginAllowed compares the Origin header, falling back to Referer,
// with the request host and the configured browser-facing origins. Requests
// carrying neither header are allowed: non-browser clients do not send them,
// and a cross-site browser write would not carry the cookie in the first place.
func requestOriginAllowed(c *gin.Context, cfg config.Config) bool {
	reqScheme := effectiveRequestScheme(c, cfg)
	if origin := strings.TrimSpace(c.GetHeader("Origin")); origin != "" {
		if strings.EqualFold(origin, "null") {
			return false
		}
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Host == "" || parsed.User != nil || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
			return false
		}
		return hostAllowed(parsed.Scheme, parsed.Host, reqScheme, c.Request.Host, cfg)
	}
	referer := strings.TrimSpace(c.GetHeader("Referer"))
	if referer == "" {
		return true
	}
	parsed, err := url.Parse(referer)
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return false
	}
	return hostAllowed(parsed.Scheme, parsed.Host, reqScheme, c.Request.Host, cfg)
}

func firstForwardedProto(header string) string {
	first, _, _ := strings.Cut(header, ",")
	proto := strings.ToLower(strings.TrimSpace(first))
	if proto == "http" || proto == "https" {
		return proto
	}
	return ""
}

func effectiveRequestScheme(c *gin.Context, cfg config.Config) string {
	if cfg.Auth.CookieSecure {
		return "https"
	}
	if c != nil && c.Request != nil {
		if c.Request.TLS != nil {
			return "https"
		}
		if len(cfg.TrustedProxies) > 0 {
			if proto := firstForwardedProto(c.GetHeader("X-Forwarded-Proto")); proto != "" {
				return proto
			}
		}
	}
	return ""
}

func hostAllowed(originScheme, originHost, requestScheme, requestHost string, cfg config.Config) bool {
	scheme := strings.ToLower(strings.TrimSpace(originScheme))
	if scheme != "http" && scheme != "https" {
		return false
	}
	if strings.EqualFold(originHost, requestHost) {
		if requestScheme != "" && !strings.EqualFold(scheme, requestScheme) {
			return false
		}
		return true
	}
	if web := strings.TrimSpace(cfg.WebPublicURL); web != "" {
		if parsed, err := url.Parse(web); err == nil && parsed.Host != "" && strings.EqualFold(originHost, parsed.Host) {
			if parsed.Scheme != "" && !strings.EqualFold(scheme, parsed.Scheme) {
				return false
			}
			return true
		}
	}
	return devOriginAllowed(originHost, requestHost, cfg)
}

func normalizeOriginURL(u *url.URL) (string, bool) {
	if u == nil {
		return "", false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return "", false
	}
	port := strings.TrimSpace(u.Port())
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port), true
	}
	if strings.Contains(host, ":") {
		return scheme + "://[" + host + "]", true
	}
	return scheme + "://" + host, true
}

func corsOriginAllowed(origin, requestHost string, cfg config.Config) bool {
	parsed, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || parsed.Host == "" || parsed.User != nil || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	originNorm, ok := normalizeOriginURL(parsed)
	if !ok {
		return false
	}
	if web := strings.TrimSpace(cfg.WebPublicURL); web != "" {
		if webURL, err := url.Parse(web); err == nil {
			if webNorm, ok := normalizeOriginURL(webURL); ok && originNorm == webNorm {
				return true
			}
		}
	}
	return devOriginAllowed(parsed.Host, requestHost, cfg)
}

func devOriginAllowed(originHost, requestHost string, cfg config.Config) bool {
	if cfg.AppEnv != "development" && cfg.AppEnv != "test" {
		return false
	}
	if strings.EqualFold(originHost, "localhost:5173") || strings.EqualFold(originHost, "127.0.0.1:5173") {
		return true
	}
	origName, origPort := splitHost(originHost)
	reqName, _ := splitHost(requestHost)
	// Allow LAN/dev web access on the same host (e.g. http://192.168.6.45:5173 -> 192.168.6.45:8082)
	// without opening CORS or CSRF to third-party origins.
	return origName != "" && reqName != "" && origPort == devWebPort(cfg) && strings.EqualFold(origName, reqName)
}

func splitHost(hostport string) (host, port string) {
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		return h, p
	}
	return strings.Trim(hostport, "[]"), ""
}

func devWebPort(cfg config.Config) string {
	if web := strings.TrimSpace(cfg.WebPublicURL); web != "" {
		if parsed, err := url.Parse(web); err == nil && parsed.Port() != "" {
			return parsed.Port()
		}
	}
	return "5173"
}
