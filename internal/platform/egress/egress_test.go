package egress

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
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
	for _, rawAddr := range []string{"fd00:ec2::254%eth0", "::ffff:169.254.169.254%lo"} {
		addr := netip.MustParseAddr(rawAddr)
		if !isCloudMetadata(addr) {
			t.Errorf("isCloudMetadata(%q) = false, want true", rawAddr)
		}
	}
	for _, rawAddr := range []string{"fe80::1%eth0", "::ffff:100.64.0.1%lo", "::ffff:0.1.2.3%eth0"} {
		addr := netip.MustParseAddr(rawAddr)
		if !isPrivateOrLocalIP(addr) {
			t.Errorf("isPrivateOrLocalIP(%q) = false, want true", rawAddr)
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
		"http://[64:ff9b:1:a9fe:a9fe::]/latest/meta-data/", // RFC 6052 /48 encoding of 169.254.169.254
	} {
		if d := metaPolicy.ValidateURL(blocked); d.Allowed {
			t.Errorf("expected local-use NAT64 metadata URL %q to be blocked even with DenyPrivateIPs=false", blocked)
		}
	}
	// Non-metadata address under 64:ff9b:1::/48 is not classified as cloud metadata (still blocked under DenyPrivateIPs=true).
	if isCloudMetadata(netip.MustParseAddr("64:ff9b:1::10.0.0.1")) {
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
