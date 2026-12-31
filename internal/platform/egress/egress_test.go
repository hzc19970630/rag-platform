package egress

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
)

func TestPolicyAllowlistWildcardCIDRAndMetadata(t *testing.T) {
	policy, err := NewPolicy(Config{
		Mode:           ModeEnforce,
		Allowlist:      []string{"api.openai.com:443", "*.aliyuncs.com", "10.20.0.0/16"},
		DenyPrivateIPs: false,
		RequireHTTPS:   false,
	})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}

	cases := []struct {
		url     string
		allowed bool
	}{
		{"https://api.openai.com/v1/chat/completions", true},
		{"http://api.openai.com/v1/chat/completions", false}, // port 80 != 443
		{"https://dashscope.aliyuncs.com/compatible-mode/v1", true},
		{"https://aliyuncs.com/v1", false}, // wildcard requires subdomain
		{"https://evil.example.com/v1", false},
		{"http://10.20.5.10:8000/v1", true},
		{"http://169.254.169.254/latest/meta-data/", false},
		{"http://100.100.100.200/latest/meta-data/", false},
	}
	for _, tc := range cases {
		d := policy.ValidateURL(tc.url)
		if d.Allowed != tc.allowed {
			t.Errorf("ValidateURL(%q): got allowed=%v (%s), want %v", tc.url, d.Allowed, d.Reason, tc.allowed)
		}
	}
}

func TestPolicyAuditModeAllowsButFlagsAudited(t *testing.T) {
	policy, err := NewPolicy(Config{
		Mode:      ModeAudit,
		Allowlist: []string{"allowed.example.com"},
	})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	d := policy.ValidateURL("https://blocked.example.com/v1")
	if !d.Allowed || !d.Audited {
		t.Fatalf("expected audit mode to allow with Audited=true, got %+v", d)
	}
}

func TestTenantIntersectOnlyNarrowsNeverWidens(t *testing.T) {
	deploy, err := NewPolicy(Config{
		Mode:         ModeEnforce,
		Allowlist:    []string{"*.aliyuncs.com", "api.openai.com"},
		RequireHTTPS: true,
	})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	narrowed, err := deploy.Intersect(TenantOverride{
		Enabled:      true,
		AllowedHosts: []string{"dashscope.aliyuncs.com", "evil.attacker.com"},
		RequireHTTPS: false, // cannot relax deployment RequireHTTPS
	})
	if err != nil {
		t.Fatalf("Intersect: %v", err)
	}
	if !narrowed.ValidateURL("https://dashscope.aliyuncs.com/v1").Allowed {
		t.Fatalf("expected intersection member to be allowed")
	}
	if narrowed.ValidateURL("https://api.openai.com/v1").Allowed {
		t.Fatalf("expected host outside tenant allowlist to be blocked")
	}
	if narrowed.ValidateURL("https://evil.attacker.com/v1").Allowed {
		t.Fatalf("tenant must never widen deployment allowlist")
	}
	if narrowed.ValidateURL("http://dashscope.aliyuncs.com/v1").Allowed {
		t.Fatalf("tenant must never relax deployment RequireHTTPS")
	}
}

func TestHTTPClientBlocksRedirectAndPrivateIP(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://blocked.example.com/steal", http.StatusFound)
	}))
	defer redirector.Close()

	// Allow loopback target explicitly, block external redirect host.
	policy, err := NewPolicy(Config{
		Mode:      ModeEnforce,
		Allowlist: []string{"127.0.0.1"},
	})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	guard := NewGuard(policy, nil, nil)
	client := guard.HTTPClient(2 * time.Second)

	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("expected allowlisted loopback request to succeed: %v", err)
	}
	resp.Body.Close()

	_, err = client.Get(redirector.URL)
	if !errors.Is(err, apperror.ErrEgressDenied) {
		t.Fatalf("expected redirect to non-allowlisted host to fail with ErrEgressDenied, got %v", err)
	}

	// DenyPrivateIPs blocks 127.0.0.1 even if allowlist is empty.
	strictPolicy, err := NewPolicy(Config{
		Mode:           ModeEnforce,
		DenyPrivateIPs: true,
	})
	if err != nil {
		t.Fatalf("NewPolicy strict: %v", err)
	}
	strictClient := NewGuard(strictPolicy, nil, nil).HTTPClient(2 * time.Second)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, target.URL, nil)
	_, err = strictClient.Do(req)
	if !errors.Is(err, apperror.ErrEgressDenied) {
		t.Fatalf("expected DenyPrivateIPs to block loopback, got %v", err)
	}
}

func TestValidateEntriesAndDefaultGuard(t *testing.T) {
	valid, err := ValidateEntries([]string{"api.openai.com", "API.OPENAI.COM", "*.aliyuncs.com:443", "10.0.0.0/8:8080", "[::1]:8443", "2001:db8::1"})
	if err != nil || len(valid) != 5 {
		t.Fatalf("ValidateEntries valid: %v %v", valid, err)
	}
	for _, bad := range [][]string{
		{"https://api.openai.com"},
		{"bad.*.example.com"},
		{"10.0.0.0/99"},
		{"api.openai.com:99999"},
	} {
		if _, err := ValidateEntries(bad); err == nil {
			t.Fatalf("expected ValidateEntries(%v) to fail", bad)
		}
	}

	policy, err := NewPolicy(Config{Mode: ModeEnforce, Allowlist: []string{"api.openai.com"}, DenyPrivateIPs: true, RequireHTTPS: true})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	if policy.Mode() != ModeEnforce || !policy.DenyPrivateIPs() || !policy.RequireHTTPS() || len(policy.Allowlist()) != 1 {
		t.Fatalf("unexpected policy getters")
	}
	var hooked Decision
	guard := NewGuard(policy, nil, func(_ context.Context, _ string, d Decision) { hooked = d })
	SetDefaultGuard(guard)
	defer SetDefaultGuard(nil)
	if DefaultGuard() != guard || guard.Base() != policy {
		t.Fatalf("default guard mismatch")
	}
	if _, err := guard.ValidateURL(context.Background(), "http://evil.example.com/v1"); !errors.Is(err, apperror.ErrEgressDenied) || hooked.Allowed {
		t.Fatalf("expected ValidateURL denial and hook, got err=%v hooked=%+v", err, hooked)
	}
}

func TestSSRFBlocksCGNATZeroReservedAndFullLinkLocal(t *testing.T) {
	// Metadata policy with DenyPrivateIPs=false still blocks full 169.254.0.0/16.
	metaPolicy, err := NewPolicy(Config{
		Mode:           ModeEnforce,
		DenyPrivateIPs: false,
	})
	if err != nil {
		t.Fatalf("NewPolicy meta: %v", err)
	}
	for _, blocked := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://169.254.170.2/v2/credentials",
		"http://169.254.0.1/",
		"http://[::ffff:169.254.170.2]/v2/credentials",
		"http://[::ffff:169.254.169.254%25lo]/latest/meta-data/",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://[fd00:ec2::254%25eth0]/latest/meta-data/",
		"http://[2001:db8::1%25eth0]/v1",
		"http://100.100.100.200/latest/meta-data/",
	} {
		if d := metaPolicy.ValidateURL(blocked); d.Allowed {
			t.Errorf("expected link-local/metadata/zoned %q to be blocked even with DenyPrivateIPs=false", blocked)
		}
	}

	// Direct helper checks confirm IPv6 zone IDs cannot bypass prefix matching.
	for _, rawAddr := range []string{"fd00:ec2::254%eth0", "::ffff:169.254.169.254%lo", "fe80::1", "fe80::1%eth0"} {
		addr := netip.MustParseAddr(rawAddr)
		if !IsCloudMetadataIP(addr) {
			t.Errorf("IsCloudMetadataIP(%q) = false, want true", rawAddr)
		}
	}
	for _, rawAddr := range []string{"fe80::1%eth0", "::ffff:100.64.0.1%lo", "::ffff:0.1.2.3%eth0"} {
		addr := netip.MustParseAddr(rawAddr)
		if !IsPrivateOrLocalIP(addr) {
			t.Errorf("IsPrivateOrLocalIP(%q) = false, want true", rawAddr)
		}
	}

	// DenyPrivateIPs=true additionally blocks RFC 6598 CGNAT, 0.0.0.0/8, and 240.0.0.0/4.
	strictPolicy, err := NewPolicy(Config{
		Mode:           ModeEnforce,
		DenyPrivateIPs: true,
	})
	if err != nil {
		t.Fatalf("NewPolicy strict: %v", err)
	}
	for _, blocked := range []string{
		"http://100.64.0.1/v1",
		"http://100.127.255.254/v1",
		"http://[::ffff:100.64.0.1]/v1",
		"http://0.0.0.0/v1",
		"http://0.1.2.3/v1",
		"http://[::ffff:0.1.2.3]/v1",
		"http://240.0.0.1/v1",
		"http://255.255.255.255/v1",
		"http://169.254.10.20/v1",
	} {
		if d := strictPolicy.ValidateURL(blocked); d.Allowed {
			t.Errorf("expected non-public IP %q to be blocked by DenyPrivateIPs", blocked)
		}
	}

	// Public IPs remain allowed when no allowlist restricts them.
	if d := strictPolicy.ValidateURL("https://93.184.216.34/v1"); !d.Allowed {
		t.Fatalf("expected public IP to be allowed, got %+v", d)
	}
}

type customRoundTripper struct{}

func (customRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("custom rt")
}

func TestHTTPClientDisablesProxyAndHandlesCustomDefaultTransport(t *testing.T) {
	proxyHits := 0
	trapProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer trapProxy.Close()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	// Set HTTP_PROXY to a trap proxy; guarded client MUST NOT use it.
	t.Setenv("HTTP_PROXY", trapProxy.URL)
	t.Setenv("http_proxy", trapProxy.URL)

	policy, err := NewPolicy(Config{
		Mode:      ModeEnforce,
		Allowlist: []string{"127.0.0.1"},
	})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	client := NewGuard(policy, nil, nil).HTTPClient(2 * time.Second)
	grt, ok := client.Transport.(*guardedRoundTripper)
	if !ok {
		t.Fatalf("unexpected transport type %T", client.Transport)
	}
	tr, ok := grt.base.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("guarded transport must have Proxy == nil, got %+v", tr)
	}
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("direct allowlisted request failed: %v", err)
	}
	resp.Body.Close()
	if proxyHits != 0 || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("request bypassed SSRF transport via HTTP_PROXY: proxyHits=%d status=%d", proxyHits, resp.StatusCode)
	}

	// Non-*http.Transport http.DefaultTransport must not panic.
	orig := http.DefaultTransport
	http.DefaultTransport = customRoundTripper{}
	t.Cleanup(func() { http.DefaultTransport = orig })

	fallbackClient := NewGuard(policy, nil, nil).HTTPClient(2 * time.Second)
	if fallbackClient == nil || fallbackClient.Transport == nil {
		t.Fatal("expected fallback client when DefaultTransport is custom RoundTripper")
	}
	fgrt := fallbackClient.Transport.(*guardedRoundTripper)
	ftr := fgrt.base.(*http.Transport)
	if ftr.Proxy != nil {
		t.Fatal("fallback transport must also have Proxy == nil")
	}
}

func TestSSRFBlocksNAT64AndSupportsDualStackFailover(t *testing.T) {
	strictPolicy, err := NewPolicy(Config{Mode: ModeEnforce, DenyPrivateIPs: true})
	if err != nil {
		t.Fatalf("NewPolicy strict: %v", err)
	}
	for _, blocked := range []string{
		"http://[64:ff9b::169.254.169.254]/latest/meta-data/",
		"http://[64:ff9b::10.0.0.1]/v1",
		"http://[64:ff9b::93.184.216.34]/v1",
		"http://[64:ff9b:1::10.0.0.1]/v1",
	} {
		if d := strictPolicy.ValidateURL(blocked); d.Allowed {
			t.Errorf("expected NAT64 address %q to be blocked by DenyPrivateIPs", blocked)
		}
	}

	// NAT64-wrapped cloud metadata must be blocked even when DenyPrivateIPs is false.
	metaPolicy, err := NewPolicy(Config{Mode: ModeEnforce, DenyPrivateIPs: false})
	if err != nil {
		t.Fatalf("NewPolicy meta: %v", err)
	}
	if d := metaPolicy.ValidateURL("http://[64:ff9b::169.254.169.254]/latest/meta-data/"); d.Allowed {
		t.Fatalf("expected NAT64-wrapped IMDS to be blocked even with DenyPrivateIPs=false")
	}

	// Dual-stack failover: start IPv4-only listener on 127.0.0.1, resolve hostname
	// to [::1, 127.0.0.1] where ::1 refuses connection on that IPv4-only port and
	// 127.0.0.1 succeeds.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp4: %v", err)
	}
	srv := &httptest.Server{
		Listener: ln,
		Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})},
	}
	srv.Start()
	defer srv.Close()

	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	policy, err := NewPolicy(Config{
		Mode:      ModeEnforce,
		Allowlist: []string{"dualstack.example"},
	})
	if err != nil {
		t.Fatalf("NewPolicy dualstack: %v", err)
	}
	guard := NewGuard(policy, nil, nil)
	guard.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{
			netip.MustParseAddr("::1"),
			netip.MustParseAddr("127.0.0.1"),
		}, nil
	}
	client := guard.HTTPClient(2 * time.Second)
	resp, err := client.Get("http://dualstack.example:" + parsed.Port() + "/health")
	if err != nil {
		t.Fatalf("expected dual-stack failover from ::1 to 127.0.0.1 to succeed, got %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// If ANY resolved IP is disallowed (e.g. IMDS mixed with valid IP), must fail closed before dialing.
	client.CloseIdleConnections()
	guard.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{
			netip.MustParseAddr("127.0.0.1"),
			netip.MustParseAddr("169.254.169.254"),
		}, nil
	}
	if _, err := client.Get("http://dualstack.example:" + parsed.Port() + "/health"); !errors.Is(err, apperror.ErrEgressDenied) {
		t.Fatalf("mixed allowed + IMDS DNS response = %v, want ErrEgressDenied", err)
	}

	// Audit mode must notify DecisionHook on DNS-resolved private IP violations.
	auditPolicy, err := NewPolicy(Config{Mode: ModeAudit, DenyPrivateIPs: true})
	if err != nil {
		t.Fatalf("NewPolicy audit: %v", err)
	}
	var auditedDNS bool
	auditGuard := NewGuard(auditPolicy, nil, func(_ context.Context, target string, d Decision) {
		if d.Audited && target == "tcp://dualstack.example:"+parsed.Port() {
			auditedDNS = true
		}
	})
	auditGuard.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	auditResp, err := auditGuard.HTTPClient(2 * time.Second).Get("http://dualstack.example:" + parsed.Port() + "/health")
	if err != nil {
		t.Fatalf("audit mode request failed: %v", err)
	}
	auditResp.Body.Close()
	if !auditedDNS {
		t.Fatal("expected DecisionHook to be notified for audited DNS-resolved private IP")
	}
}

type tenantPolicyKey struct{}

type mapPolicyResolver struct {
	policies map[string]*Policy
}

func (r mapPolicyResolver) Resolve(ctx context.Context) (*Policy, error) {
	if tenant, ok := ctx.Value(tenantPolicyKey{}).(string); ok {
		return r.policies[tenant], nil
	}
	return nil, nil
}

func TestHTTPClientIsolatesKeepAlivePoolAcrossTenantPolicies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}

	permissiveEnforce, _ := NewPolicy(Config{Mode: ModeEnforce, Allowlist: []string{"model.internal", "localhost"}, DenyPrivateIPs: false})
	strictEnforce, _ := NewPolicy(Config{Mode: ModeEnforce, Allowlist: []string{"model.internal", "localhost"}, DenyPrivateIPs: true})
	offPolicy, _ := NewPolicy(Config{Mode: ModeOff})
	auditPolicy, _ := NewPolicy(Config{Mode: ModeAudit, DenyPrivateIPs: true})

	resolver := mapPolicyResolver{policies: map[string]*Policy{
		"tenant-permissive": permissiveEnforce,
		"tenant-strict":     strictEnforce,
		"tenant-off":        offPolicy,
		"tenant-audit":      auditPolicy,
	}}
	guard := NewGuard(strictEnforce, resolver, nil)
	guard.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	client := guard.HTTPClient(2 * time.Second)
	modelURL := "http://model.internal:" + parsed.Port() + "/v1"
	localhostURL := "http://localhost:" + parsed.Port() + "/v1"

	// 1. Permissive and audit tenants open keep-alive connections to model.internal (-> 127.0.0.1);
	//    ModeOff tenant opens a keep-alive connection to localhost (-> 127.0.0.1).
	for _, tc := range []struct {
		tenant string
		url    string
	}{
		{"tenant-permissive", modelURL},
		{"tenant-audit", modelURL},
		{"tenant-off", localhostURL},
	} {
		req, _ := http.NewRequestWithContext(context.WithValue(context.Background(), tenantPolicyKey{}, tc.tenant), http.MethodGet, tc.url, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s request to %s failed: %v", tc.tenant, tc.url, err)
		}
		resp.Body.Close()
	}

	// 2. Strict tenant (DenyPrivateIPs=true) on the SAME shared *http.Client MUST NOT reuse
	//    any idle keep-alive TCP connection from the permissive/audit/off pools!
	for _, target := range []string{modelURL, localhostURL} {
		strictReq, _ := http.NewRequestWithContext(context.WithValue(context.Background(), tenantPolicyKey{}, "tenant-strict"), http.MethodGet, target, nil)
		if resp, err := client.Do(strictReq); !errors.Is(err, apperror.ErrEgressDenied) {
			if resp != nil {
				resp.Body.Close()
			}
			t.Fatalf("strict tenant bypassed DenyPrivateIPs for %s via shared keep-alive pool: err=%v", target, err)
		}
	}

	// 3. Permissive tenant continues to succeed on subsequent requests.
	permReq2, _ := http.NewRequestWithContext(context.WithValue(context.Background(), tenantPolicyKey{}, "tenant-permissive"), http.MethodGet, modelURL, nil)
	resp2, err := client.Do(permReq2)
	if err != nil {
		t.Fatalf("second permissive request failed: %v", err)
	}
	resp2.Body.Close()
}

func TestHTTPClientStripsSensitiveHeadersOnCrossHostRedirectAndSingleHookFire(t *testing.T) {
	var gotAuth, gotXAPIKey, gotAPIKey, gotCookie, gotCustom string
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotXAPIKey = r.Header.Get("X-API-Key")
		gotAPIKey = r.Header.Get("api-key")
		gotCookie = r.Header.Get("Cookie")
		gotCustom = r.Header.Get("X-Trace-ID")
		w.WriteHeader(http.StatusOK)
	}))
	defer dest.Close()

	var sameHostAuth, sameHostAPIKey string
	var origin *httptest.Server
	origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cross":
			http.Redirect(w, r, dest.URL+"/landing", http.StatusFound)
		case "/same":
			http.Redirect(w, r, origin.URL+"/final", http.StatusFound)
		case "/final":
			sameHostAuth = r.Header.Get("Authorization")
			sameHostAPIKey = r.Header.Get("X-API-Key")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer origin.Close()

	policy, err := NewPolicy(Config{
		Mode:      ModeEnforce,
		Allowlist: []string{"127.0.0.1"},
	})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	hookCounts := map[string]int{}
	guard := NewGuard(policy, nil, func(_ context.Context, rawURL string, _ Decision) {
		hookCounts[rawURL]++
	})
	client := guard.HTTPClient(2 * time.Second)

	// Cross-origin (different port) redirect strips Authorization, X-API-Key, api-key, and Cookie.
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, origin.URL+"/cross", nil)
	req.Header.Set("Authorization", "Bearer top-secret")
	req.Header.Set("X-API-Key", "sk-secret-1")
	req.Header.Set("api-key", "sk-secret-2")
	req.Header.Set("Cookie", "sid=secret")
	req.Header.Set("X-Trace-ID", "trace-123")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("cross redirect request failed: %v", err)
	}
	resp.Body.Close()
	if gotAuth != "" || gotXAPIKey != "" || gotAPIKey != "" || gotCookie != "" {
		t.Fatalf("cross-origin redirect leaked sensitive headers: auth=%q x-api-key=%q api-key=%q cookie=%q", gotAuth, gotXAPIKey, gotAPIKey, gotCookie)
	}
	if gotCustom != "trace-123" {
		t.Fatalf("non-sensitive header X-Trace-ID = %q, want trace-123", gotCustom)
	}
	if hookCounts[origin.URL+"/cross"] != 1 || hookCounts[dest.URL+"/landing"] != 1 {
		t.Fatalf("expected decision hook to fire exactly once per hop, got %+v", hookCounts)
	}

	// Same-origin redirect preserves auth headers and also fires hook once per hop.
	sameReq, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, origin.URL+"/same", nil)
	sameReq.Header.Set("Authorization", "Bearer keep-me")
	sameReq.Header.Set("X-API-Key", "sk-keep-me")
	sameResp, err := client.Do(sameReq)
	if err != nil {
		t.Fatalf("same-origin redirect failed: %v", err)
	}
	sameResp.Body.Close()
	if sameHostAuth != "Bearer keep-me" || sameHostAPIKey != "sk-keep-me" {
		t.Fatalf("same-origin redirect stripped headers: auth=%q x-api-key=%q", sameHostAuth, sameHostAPIKey)
	}
	if hookCounts[origin.URL+"/final"] != 1 {
		t.Fatalf("expected decision hook once for same-origin redirect target, got %d", hookCounts[origin.URL+"/final"])
	}
}

func TestSSRFBlocksLocalUseNAT64CloudMetadata(t *testing.T) {
	metaPolicy, err := NewPolicy(Config{Mode: ModeEnforce, DenyPrivateIPs: false})
	if err != nil {
		t.Fatalf("NewPolicy meta: %v", err)
	}
	for _, blocked := range []string{
		"http://[64:ff9b:1::169.254.169.254]/latest/meta-data/",
		"http://[64:ff9b:1::100.100.100.200]/latest/meta-data/",
		"http://[64:ff9b:1:a9fe:a9:fe00::]/latest/meta-data/", // RFC 6052 /48 encoding of 169.254.169.254
		"http://[64:ff9b:1:6464:64:c800::]/latest/meta-data/", // RFC 6052 /48 encoding of 100.100.100.200 (/32 check)
		"http://[fd00:ec2::254%25.]/latest/meta-data/",        // trailing-dot zone-ID must not bypass URL IP check
		"http://[fe80::1%25.]/latest/meta-data/",
	} {
		if d := metaPolicy.ValidateURL(blocked); d.Allowed {
			t.Errorf("expected local-use NAT64 metadata URL %q to be blocked even with DenyPrivateIPs=false", blocked)
		}
	}
	// Non-metadata address under 64:ff9b:1::/48 is not classified as cloud metadata (still blocked under DenyPrivateIPs=true).
	if IsCloudMetadataIP(netip.MustParseAddr("64:ff9b:1::10.0.0.1")) {
		t.Fatal("64:ff9b:1::10.0.0.1 should not be classified as cloud metadata")
	}
}

func TestIntersectPreservesParentAuditDirectIPHookAndIPv6TransitionPrefixes(t *testing.T) {
	// 1. Intersect combining deployment ModeAudit with a tenant override MUST preserve
	//    parentDecision.Audited so baseline audit alerts are never swallowed.
	deployAudit, err := NewPolicy(Config{
		Mode:      ModeAudit,
		Allowlist: []string{"official.example.com"},
	})
	if err != nil {
		t.Fatalf("NewPolicy deployAudit: %v", err)
	}
	narrowed, err := deployAudit.Intersect(TenantOverride{
		Enabled:      true,
		AllowedHosts: []string{"shadow.example.com", "official.example.com"},
	})
	if err != nil {
		t.Fatalf("Intersect: %v", err)
	}
	dURL := narrowed.ValidateURL("https://shadow.example.com/v1")
	if !dURL.Allowed || !dURL.Audited {
		t.Fatalf("expected tenant-allowed host violating deployment audit baseline to stay Allowed=true & Audited=true, got %+v", dURL)
	}
	dIP := narrowed.validateResolvedIP("shadow.example.com", "443", netip.MustParseAddr("93.184.216.34"))
	if !dIP.Allowed || !dIP.Audited {
		t.Fatalf("expected validateResolvedIP to preserve parent Audited=true, got %+v", dIP)
	}
	// Host allowed by BOTH deployment and tenant is allowed without Audited=true.
	dBoth := narrowed.ValidateURL("https://official.example.com/v1")
	if !dBoth.Allowed || dBoth.Audited {
		t.Fatalf("expected host allowed by both parent and tenant not to be flagged Audited, got %+v", dBoth)
	}
	// Host denied by tenant override is blocked even when parent is ModeAudit.
	dDenied := narrowed.ValidateURL("https://blocked.example.com/v1")
	if dDenied.Allowed {
		t.Fatalf("expected host outside tenant override to be blocked, got %+v", dDenied)
	}

	// 2. Direct-IP dials in dialContext emit g.hook on denial and audit.
	strictPolicy, err := NewPolicy(Config{Mode: ModeEnforce, DenyPrivateIPs: true})
	if err != nil {
		t.Fatalf("NewPolicy strict: %v", err)
	}
	var directHookTargets []string
	var directHookDecisions []Decision
	directGuard := NewGuard(strictPolicy, nil, func(_ context.Context, target string, d Decision) {
		directHookTargets = append(directHookTargets, target)
		directHookDecisions = append(directHookDecisions, d)
	})
	directClient := directGuard.HTTPClient(2 * time.Second)
	grt := directClient.Transport.(*guardedRoundTripper)
	tr := grt.strict.(*http.Transport)
	if _, err := tr.DialContext(context.Background(), "tcp", "127.0.0.1:443"); !errors.Is(err, apperror.ErrEgressDenied) {
		t.Fatalf("direct dial to private IP = %v, want ErrEgressDenied", err)
	}
	if len(directHookTargets) != 1 || directHookTargets[0] != "tcp://127.0.0.1:443" || directHookDecisions[0].Allowed {
		t.Fatalf("expected g.hook emitted on denied direct-IP dial, got targets=%v decisions=%+v", directHookTargets, directHookDecisions)
	}

	// 3. IPv6 transition (6to4 2002::/16, Teredo 2001:0000::/32) and RFC 2544 benchmarking
	//    (198.18.0.0/15) prefixes are blocked under DenyPrivateIPs, and 6to4/Teredo-wrapped
	//    cloud metadata is blocked even with DenyPrivateIPs=false.
	for _, blocked := range []string{
		"http://[2002:0a00:0001::1]/v1",
		"http://[2002:c0a8:0101::1]/v1",
		"http://[2001:0000:4136:e378:8000:63bf:3fff:fdd2]/v1",
		"http://198.18.0.1/v1",
		"http://198.19.255.254/v1",
		"http://[::ffff:198.18.1.2]/v1",
	} {
		if d := strictPolicy.ValidateURL(blocked); d.Allowed {
			t.Errorf("expected transition/benchmarking IP %q to be blocked by DenyPrivateIPs", blocked)
		}
	}
	metaPolicy, err := NewPolicy(Config{Mode: ModeEnforce, DenyPrivateIPs: false})
	if err != nil {
		t.Fatalf("NewPolicy meta: %v", err)
	}
	// 6to4 embedding 169.254.169.254 (a9fe:a9fe) and Teredo embedding ~169.254.169.254 (5601:5601).
	for _, wrappedMeta := range []string{
		"http://[2002:a9fe:a9fe::1]/latest/meta-data/",
		"http://[2001:0000:4136:e378:8000:63bf:5601:5601]/latest/meta-data/",
	} {
		if d := metaPolicy.ValidateURL(wrappedMeta); d.Allowed {
			t.Errorf("expected 6to4/Teredo-wrapped cloud metadata %q to be blocked even with DenyPrivateIPs=false", wrappedMeta)
		}
	}
}

func TestPolicyHasAllowlistWalksParentChain(t *testing.T) {
	var nilPolicy *Policy
	if nilPolicy.HasAllowlist() {
		t.Fatal("nil policy must report HasAllowlist()=false")
	}

	noAllowlist, err := NewPolicy(Config{Mode: ModeEnforce, DenyPrivateIPs: true})
	if err != nil {
		t.Fatalf("NewPolicy noAllowlist: %v", err)
	}
	if noAllowlist.HasAllowlist() {
		t.Fatal("policy without allowlist must report HasAllowlist()=false")
	}

	deployAllowlist, err := NewPolicy(Config{
		Mode:      ModeEnforce,
		Allowlist: []string{"api.openai.com"},
	})
	if err != nil {
		t.Fatalf("NewPolicy deployAllowlist: %v", err)
	}
	if !deployAllowlist.HasAllowlist() {
		t.Fatal("deployment policy with allowlist must report HasAllowlist()=true")
	}

	// Tenant override with empty AllowedHosts still inherits the deployment allowlist.
	emptyTenantOverDeploy, err := deployAllowlist.Intersect(TenantOverride{
		Enabled:        true,
		AllowedHosts:   nil,
		DenyPrivateIPs: true,
	})
	if err != nil {
		t.Fatalf("Intersect empty tenant: %v", err)
	}
	if len(emptyTenantOverDeploy.Allowlist()) != 0 {
		t.Fatalf("expected child Allowlist() to be empty, got %v", emptyTenantOverDeploy.Allowlist())
	}
	if !emptyTenantOverDeploy.HasAllowlist() {
		t.Fatal("narrowed policy with parent allowlist must report HasAllowlist()=true")
	}

	// Tenant override with AllowedHosts over empty deployment reports HasAllowlist()=true.
	tenantWithHosts, err := noAllowlist.Intersect(TenantOverride{
		Enabled:      true,
		AllowedHosts: []string{"tenant.example.com"},
	})
	if err != nil {
		t.Fatalf("Intersect tenantWithHosts: %v", err)
	}
	if !tenantWithHosts.HasAllowlist() {
		t.Fatal("tenant policy with AllowedHosts must report HasAllowlist()=true")
	}

	// Tenant override without AllowedHosts over empty deployment reports HasAllowlist()=false.
	bothEmpty, err := noAllowlist.Intersect(TenantOverride{
		Enabled:        true,
		DenyPrivateIPs: true,
	})
	if err != nil {
		t.Fatalf("Intersect bothEmpty: %v", err)
	}
	if bothEmpty.HasAllowlist() {
		t.Fatal("policy with neither child nor parent allowlist must report HasAllowlist()=false")
	}
}

func TestCanonicalIPClassifiersAndValidateIP(t *testing.T) {
	// Zero/invalid address semantics: IsCloudMetadataIP returns false, IsPrivateOrLocalIP fails closed true.
	if IsCloudMetadataIP(netip.Addr{}) {
		t.Fatal("IsCloudMetadataIP(invalid) = true, want false")
	}
	if !IsPrivateOrLocalIP(netip.Addr{}) {
		t.Fatal("IsPrivateOrLocalIP(invalid) = false, want true (fail closed)")
	}

	// Cloud metadata / IPv6 link-local classification across direct, mapped, zoned, and transition encodings.
	metadataAddrs := []string{
		"169.254.169.254",
		"169.254.0.1",
		"fe80::1",
		"fe80::1%eth0",
		"febf:ffff::1",
		"100.100.100.200",
		"fd00:ec2::254",
		"fd00:ec2::254%eth0",
		"::ffff:169.254.169.254",
		"::ffff:100.100.100.200%lo",
		"64:ff9b::169.254.169.254",
		"64:ff9b::100.100.100.200",
		"64:ff9b:1::169.254.169.254",              // RFC 8215 /96
		"64:ff9b:1:a9fe:a9:fe00::",                // RFC 6052 /48 -> 169.254.169.254
		"64:ff9b:1:6464:64:c800::",                // RFC 6052 /48 -> 100.100.100.200 (/32 check)
		"2002:a9fe:a9fe::1",                       // 6to4 -> 169.254.169.254
		"2002:6464:64c8::1",                       // 6to4 -> 100.100.100.200
		"2001:0000:4136:e378:8000:63bf:5601:5601", // Teredo -> ~169.254.169.254
		"2001:0000:4136:e378:8000:63bf:9b9b:9b37", // Teredo -> ~100.100.100.200
	}
	// Construct exact RFC 6052 /64 and /56 local-use NAT64 embeddings of both 169.254.169.254 and 100.100.100.200 (/32).
	nat64Local64 := netip.AddrFrom16([16]byte{0x00, 0x64, 0xff, 0x9b, 0x00, 0x01, 0, 0, 0, 169, 254, 169, 254, 0, 0, 0})
	nat64Local56 := netip.AddrFrom16([16]byte{0x00, 0x64, 0xff, 0x9b, 0x00, 0x01, 0, 169, 0, 254, 169, 254, 0, 0, 0, 0})
	nat64Local64Meta32 := netip.AddrFrom16([16]byte{0x00, 0x64, 0xff, 0x9b, 0x00, 0x01, 0, 0, 0, 100, 100, 100, 200, 0, 0, 0})
	nat64Local56Meta32 := netip.AddrFrom16([16]byte{0x00, 0x64, 0xff, 0x9b, 0x00, 0x01, 0, 100, 0, 100, 100, 200, 0, 0, 0, 0})
	for _, addr := range []netip.Addr{nat64Local64, nat64Local56, nat64Local64Meta32, nat64Local56Meta32} {
		if !IsCloudMetadataIP(addr) {
			t.Errorf("IsCloudMetadataIP(%s) = false, want true", addr)
		}
	}
	for _, raw := range metadataAddrs {
		addr := netip.MustParseAddr(raw)
		if !IsCloudMetadataIP(addr) {
			t.Errorf("IsCloudMetadataIP(%q) = false, want true", raw)
		}
	}
	for _, raw := range []string{"127.0.0.1", "10.0.0.1", "::1", "93.184.216.34", "2001:4860:4860::8888", "64:ff9b:1::10.0.0.1"} {
		if IsCloudMetadataIP(netip.MustParseAddr(raw)) {
			t.Errorf("IsCloudMetadataIP(%q) = true, want false", raw)
		}
	}

	// IsPrivateOrLocalIP covers private, loopback, link-local, multicast, unspecified, CGNAT, benchmarking, reserved, and transition prefixes.
	for _, raw := range []string{
		"10.0.0.1", "172.16.0.1", "192.168.1.1", "fc00::1",
		"127.0.0.1", "::1", "::ffff:127.0.0.1",
		"169.254.1.1", "fe80::1", "224.0.0.1", "ff01::1", "ff02::1", "ff05::1",
		"0.0.0.0", "::", "0.1.2.3",
		"100.64.0.1", "100.127.255.254",
		"198.18.0.1", "198.19.255.254",
		"240.0.0.1", "255.255.255.255",
		"64:ff9b::93.184.216.34", "64:ff9b:1::1", "2002:5db8:d822::1", "2001:0000:4136:e378:8000:63bf:3fff:fdd2",
	} {
		if !IsPrivateOrLocalIP(netip.MustParseAddr(raw)) {
			t.Errorf("IsPrivateOrLocalIP(%q) = false, want true", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "93.184.216.34", "2001:4860:4860::8888", "2606:4700:4700::1111"} {
		if IsPrivateOrLocalIP(netip.MustParseAddr(raw)) {
			t.Errorf("IsPrivateOrLocalIP(%q) = true, want false", raw)
		}
	}

	// ValidateIP: invalid addr, zone ID, metadata, and private/reserved handling.
	for _, allowPrivate := range []bool{false, true} {
		opts := IPCheckOptions{AllowPrivate: allowPrivate}
		if err := ValidateIP(netip.Addr{}, opts); !errors.Is(err, apperror.ErrEgressDenied) || !strings.Contains(err.Error(), "invalid target IP") {
			t.Errorf("ValidateIP(invalid, allowPrivate=%v) = %v, want invalid ErrEgressDenied", allowPrivate, err)
		}
		for _, zoned := range []string{"2001:db8::1%eth0", "::1%lo", "fe80::1%eth0", "fd00:ec2::254%eth0", "::ffff:127.0.0.1%lo"} {
			if err := ValidateIP(netip.MustParseAddr(zoned), opts); !errors.Is(err, apperror.ErrEgressDenied) || !strings.Contains(err.Error(), "zone identifier") {
				t.Errorf("ValidateIP(%q, allowPrivate=%v) = %v, want zone ErrEgressDenied", zoned, allowPrivate, err)
			}
		}
		for _, meta := range []string{
			"169.254.169.254", "fe80::1", "100.100.100.200", "fd00:ec2::254",
			"64:ff9b::169.254.169.254", "64:ff9b:1::169.254.169.254",
			"2002:a9fe:a9fe::1", "2001:0000:4136:e378:8000:63bf:5601:5601",
		} {
			if err := ValidateIP(netip.MustParseAddr(meta), opts); !errors.Is(err, apperror.ErrEgressDenied) || !strings.Contains(err.Error(), "cloud metadata") {
				t.Errorf("ValidateIP(%q, allowPrivate=%v) = %v, want metadata ErrEgressDenied", meta, allowPrivate, err)
			}
		}
		for _, pub := range []string{"93.184.216.34", "2606:4700:4700::1111"} {
			if err := ValidateIP(netip.MustParseAddr(pub), opts); err != nil {
				t.Errorf("ValidateIP(%q, allowPrivate=%v) = %v, want nil", pub, allowPrivate, err)
			}
		}
	}
	for _, priv := range []string{"127.0.0.1", "10.0.0.1", "::1", "100.64.0.1", "198.18.0.1", "64:ff9b::10.0.0.1"} {
		addr := netip.MustParseAddr(priv)
		if err := ValidateIP(addr, IPCheckOptions{AllowPrivate: false}); !errors.Is(err, apperror.ErrEgressDenied) || !strings.Contains(err.Error(), "private or reserved") {
			t.Errorf("ValidateIP(%q, AllowPrivate=false) = %v, want private/reserved ErrEgressDenied", priv, err)
		}
		if err := ValidateIP(addr, IPCheckOptions{AllowPrivate: true}); err != nil {
			t.Errorf("ValidateIP(%q, AllowPrivate=true) = %v, want nil", priv, err)
		}
	}

	// fe80::/10 is blocked by Policy.ValidateURL even with DenyPrivateIPs=false.
	metaPolicy, err := NewPolicy(Config{Mode: ModeEnforce, DenyPrivateIPs: false})
	if err != nil {
		t.Fatalf("NewPolicy meta: %v", err)
	}
	if d := metaPolicy.ValidateURL("http://[fe80::1]/latest"); d.Allowed {
		t.Fatalf("expected http://[fe80::1]/latest to be blocked even with DenyPrivateIPs=false, got %+v", d)
	}
}

func TestNewSafeDialContextLiteralFailClosedAndDualStackFailover(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp4: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split listen addr: %v", err)
	}

	ctx := context.Background()

	// 1. Malformed target fails closed with ErrEgressDenied.
	defaultDial := NewSafeDialContext(DialOptions{AllowPrivate: true})
	if _, err := defaultDial(ctx, "tcp", "missing-port"); !errors.Is(err, apperror.ErrEgressDenied) {
		t.Fatalf("malformed target err = %v, want ErrEgressDenied", err)
	}

	// 2. Literal IP with AllowPrivate=true dials 127.0.0.1 (using default Dialer) and blocks metadata/zone.
	conn, err := defaultDial(ctx, "tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		t.Fatalf("literal loopback with AllowPrivate=true failed: %v", err)
	}
	_ = conn.Close()

	for _, blocked := range []string{
		net.JoinHostPort("169.254.169.254", port),
		net.JoinHostPort("fe80::1", port),
		net.JoinHostPort("2001:db8::1%eth0", port),
		net.JoinHostPort("::1%lo", port),
	} {
		if c, err := defaultDial(ctx, "tcp", blocked); !errors.Is(err, apperror.ErrEgressDenied) {
			if c != nil {
				_ = c.Close()
			}
			t.Fatalf("literal blocked target %q = %v, want ErrEgressDenied", blocked, err)
		}
	}

	// 3. Literal IP with AllowPrivate=false rejects loopback.
	strictDial := NewSafeDialContext(DialOptions{AllowPrivate: false})
	if c, err := strictDial(ctx, "tcp", net.JoinHostPort("127.0.0.1", port)); !errors.Is(err, apperror.ErrEgressDenied) {
		if c != nil {
			_ = c.Close()
		}
		t.Fatalf("literal loopback with AllowPrivate=false = %v, want ErrEgressDenied", err)
	}

	// 4. Dual-record DNS answers fail closed if ANY record is invalid, zoned, metadata, or disallowed private.
	badSets := []struct {
		name         string
		allowPrivate bool
		ips          []netip.Addr
	}{
		{"metadata_first", true, []netip.Addr{netip.MustParseAddr("169.254.169.254"), netip.MustParseAddr("127.0.0.1")}},
		{"metadata_second", true, []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("169.254.169.254")}},
		{"fe80_second", true, []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("fe80::1")}},
		{"zoned_second", true, []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("2001:db8::1%eth0")}},
		{"invalid_second", true, []netip.Addr{netip.MustParseAddr("127.0.0.1"), {}}},
		{"private_second_strict", false, []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("10.0.0.1")}},
	}
	for _, tc := range badSets {
		t.Run(tc.name, func(t *testing.T) {
			dialFn := NewSafeDialContext(DialOptions{
				AllowPrivate: tc.allowPrivate,
				Dialer:       &net.Dialer{Timeout: time.Second},
				LookupIP: func(context.Context, string) ([]netip.Addr, error) {
					return tc.ips, nil
				},
			})
			c, err := dialFn(ctx, "tcp", net.JoinHostPort("dual.example", port))
			if c != nil {
				_ = c.Close()
				t.Fatalf("%s dialed past blocked DNS record", tc.name)
			}
			if !errors.Is(err, apperror.ErrEgressDenied) {
				t.Fatalf("%s err = %v, want ErrEgressDenied", tc.name, err)
			}
		})
	}

	// 5. Lookup failure and empty DNS response return clean errors.
	errDial := NewSafeDialContext(DialOptions{
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return nil, errors.New("dns down")
		},
	})
	if _, err := errDial(ctx, "tcp", net.JoinHostPort("fail.example", port)); err == nil || !strings.Contains(err.Error(), "dns down") {
		t.Fatalf("lookup error = %v, want wrapped dns down", err)
	}
	emptyDial := NewSafeDialContext(DialOptions{
		LookupIP: func(context.Context, string) ([]netip.Addr, error) { return nil, nil },
	})
	if _, err := emptyDial(ctx, "tcp", net.JoinHostPort("empty.example", port)); err == nil || !strings.Contains(err.Error(), "no addresses") {
		t.Fatalf("empty lookup error = %v, want no addresses", err)
	}

	// 6. Dual-stack failover from ::1 (refused on tcp4 listener) to 127.0.0.1 succeeds.
	failoverDial := NewSafeDialContext(DialOptions{
		AllowPrivate: true,
		Dialer:       &net.Dialer{Timeout: time.Second},
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("::1"), netip.MustParseAddr("127.0.0.1")}, nil
		},
	})
	conn, err = failoverDial(ctx, "tcp", net.JoinHostPort("dualstack.example", port))
	if err != nil {
		t.Fatalf("dual-stack failover failed: %v", err)
	}
	_ = conn.Close()

	// 7. Canceled context short-circuits failover loop cleanly.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := failoverDial(canceledCtx, "tcp", net.JoinHostPort("dualstack.example", port)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context err = %v, want context.Canceled", err)
	}
}

func TestGuardHTTPClientDialContextZoneRejectionEnforceAndAudit(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp4: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split listen addr: %v", err)
	}

	ctx := context.Background()

	// 1. Enforce mode: direct-IP and DNS-resolved zoned IPv6 addresses are rejected BEFORE normalizeIP,
	//    firing g.hook with Allowed=false even when the underlying IP is allowlisted.
	enforcePolicy, err := NewPolicy(Config{
		Mode:           ModeEnforce,
		Allowlist:      []string{"127.0.0.1", "zoned.example"},
		DenyPrivateIPs: false,
	})
	if err != nil {
		t.Fatalf("NewPolicy enforce: %v", err)
	}
	var enforceHooks []Decision
	enforceGuard := NewGuard(enforcePolicy, nil, func(_ context.Context, _ string, d Decision) {
		enforceHooks = append(enforceHooks, d)
	})
	enforceGuard.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("::ffff:127.0.0.1%lo")}, nil
	}
	enforceClient := enforceGuard.HTTPClient(2 * time.Second)
	enforceTr := enforceClient.Transport.(*guardedRoundTripper).base.(*http.Transport)

	if c, err := enforceTr.DialContext(ctx, "tcp", net.JoinHostPort("::ffff:127.0.0.1%lo", port)); !errors.Is(err, apperror.ErrEgressDenied) {
		if c != nil {
			_ = c.Close()
		}
		t.Fatalf("enforce direct zoned IP dial = %v, want ErrEgressDenied", err)
	}
	if c, err := enforceTr.DialContext(ctx, "tcp", net.JoinHostPort("zoned.example", port)); !errors.Is(err, apperror.ErrEgressDenied) {
		if c != nil {
			_ = c.Close()
		}
		t.Fatalf("enforce DNS zoned IP dial = %v, want ErrEgressDenied", err)
	}
	if len(enforceHooks) != 2 || enforceHooks[0].Allowed || enforceHooks[1].Allowed {
		t.Fatalf("expected 2 denied hook calls in enforce mode, got %+v", enforceHooks)
	}

	// 2. Audit mode: direct-IP and DNS-resolved zoned IPv6 addresses fire g.hook with Audited=true
	//    and still allow the connection after stripping zone.
	auditPolicy, err := NewPolicy(Config{
		Mode:           ModeAudit,
		DenyPrivateIPs: false,
	})
	if err != nil {
		t.Fatalf("NewPolicy audit: %v", err)
	}
	var auditHooks []Decision
	auditGuard := NewGuard(auditPolicy, nil, func(_ context.Context, _ string, d Decision) {
		auditHooks = append(auditHooks, d)
	})
	auditGuard.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("::ffff:127.0.0.1%lo")}, nil
	}
	auditClient := auditGuard.HTTPClient(2 * time.Second)
	auditTr := auditClient.Transport.(*guardedRoundTripper).permissive.(*http.Transport)

	c1, err := auditTr.DialContext(ctx, "tcp", net.JoinHostPort("::ffff:127.0.0.1%lo", port))
	if err != nil {
		t.Fatalf("audit direct zoned IP dial failed: %v", err)
	}
	_ = c1.Close()

	c2, err := auditTr.DialContext(ctx, "tcp", net.JoinHostPort("zoned.example", port))
	if err != nil {
		t.Fatalf("audit DNS zoned IP dial failed: %v", err)
	}
	_ = c2.Close()

	if len(auditHooks) != 2 || !auditHooks[0].Audited || !auditHooks[0].Allowed || !auditHooks[1].Audited || !auditHooks[1].Allowed {
		t.Fatalf("expected 2 audited-allowed hook calls in audit mode, got %+v", auditHooks)
	}
}
