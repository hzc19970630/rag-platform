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
