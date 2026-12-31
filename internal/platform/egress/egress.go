// Package egress enforces model outbound allowlists and SSRF/DNS-rebinding
// protection across every remote model adapter (chat, vision OCR, embedding,
// rerank, and health probes).
//
// Complexity: rules are pre-compiled once into an O(1) exact-host hash map
// plus small linear slices of wildcard domains and CIDR prefixes. Evaluating a
// URL or resolved IP is O(k) where k is the number of wildcard/CIDR entries.
package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
)

const (
	ModeOff     = "off"
	ModeAudit   = "audit"
	ModeEnforce = "enforce"

	maxRedirects = 5
)

// cloudMetadataPrefixes are blocked whenever egress checks are active (audit or
// enforce) unless an operator explicitly places that exact IP/CIDR on the
// allowlist.
var cloudMetadataPrefixes = []netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"),     // Link-local & AWS/GCP/Azure/ECS IMDS
	netip.MustParsePrefix("fe80::/10"),          // IPv6 link-local
	netip.MustParsePrefix("100.100.100.200/32"), // Alibaba Cloud metadata
	netip.MustParsePrefix("fd00:ec2::254/128"),  // AWS IPv6 IMDS
}

var (
	nat64WellKnownPrefix = netip.MustParsePrefix("64:ff9b::/96")
	nat64LocalUsePrefix  = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFourPrefix      = netip.MustParsePrefix("2002::/16")      // RFC 3056 6to4
	teredoPrefix         = netip.MustParsePrefix("2001:0000::/32") // RFC 4380 Teredo
)

// nonPublicPrefixes supplements Go's netip.Addr helpers with RFC 6598 CGNAT,
// RFC 1122 "this network" (0.0.0.0/8), RFC 3927 link-local (169.254.0.0/16),
// RFC 2544 benchmarking (198.18.0.0/15), RFC 1112 reserved/broadcast
// (240.0.0.0/4), RFC 6052/8215 NAT64, RFC 3056 6to4, and RFC 4380 Teredo.
var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	nat64WellKnownPrefix,
	nat64LocalUsePrefix,
	sixToFourPrefix,
	teredoPrefix,
}

// Config describes the deployment-level model egress baseline.
type Config struct {
	Mode           string
	Allowlist      []string
	DenyPrivateIPs bool
	RequireHTTPS   bool
}

// TenantOverride is an optional per-tenant narrowing policy. It can only
// restrict the effective allowlist further; it can never widen the deployment
// baseline.
type TenantOverride struct {
	Enabled        bool
	AllowedHosts   []string
	DenyPrivateIPs bool
	RequireHTTPS   bool
}

// Decision records the evaluation outcome for one outbound target.
type Decision struct {
	Allowed bool
	Audited bool
	Mode    string
	Host    string
	Reason  string
}

type ruleSet struct {
	raw        []string
	exactHosts map[string]struct{} // host (no port) -> matches any port
	exactPorts map[string]struct{} // host:port -> matches exact port
	wildcards  []wildcardRule
	cidrs      []cidrRule
}

type wildcardRule struct {
	suffix string // ".example.com"
	port   string // empty = any port
}

type cidrRule struct {
	prefix netip.Prefix
	port   string // empty = any port
}

// Policy is an immutable, pre-compiled outbound allowlist policy.
type Policy struct {
	mode           string
	denyPrivateIPs bool
	requireHTTPS   bool
	rules          ruleSet
	// parent, when non-nil, enforces intersection semantics for tenant
	// narrowing policies: a target must satisfy both parent and child.
	parent *Policy
}

// NewPolicy parses and compiles a Config. Invalid entries fail immediately so
// startup and admin saves fail closed.
func NewPolicy(cfg Config) (*Policy, error) {
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = ModeOff
	}
	switch mode {
	case ModeOff, ModeAudit, ModeEnforce:
	default:
		return nil, apperror.Invalidf("MODEL_EGRESS_MODE must be off, audit, or enforce, got %q", cfg.Mode)
	}
	rs, err := compileRuleSet(cfg.Allowlist)
	if err != nil {
		return nil, err
	}
	return &Policy{
		mode:           mode,
		denyPrivateIPs: cfg.DenyPrivateIPs,
		requireHTTPS:   cfg.RequireHTTPS,
		rules:          rs,
	}, nil
}

// ValidateEntries verifies syntax of raw allowlist patterns without building a
// full Policy.
func ValidateEntries(entries []string) ([]string, error) {
	rs, err := compileRuleSet(entries)
	if err != nil {
		return nil, err
	}
	return rs.raw, nil
}

func compileRuleSet(entries []string) (ruleSet, error) {
	rs := ruleSet{
		raw:        make([]string, 0, len(entries)),
		exactHosts: make(map[string]struct{}, len(entries)),
		exactPorts: make(map[string]struct{}),
	}
	seen := make(map[string]struct{}, len(entries))
	for _, raw := range entries {
		item := strings.ToLower(strings.TrimSpace(raw))
		if item == "" {
			continue
		}
		if strings.Contains(item, "://") {
			return ruleSet{}, apperror.Invalidf("egress allowlist entry %q must be a host, *.domain, IP, or CIDR without scheme", raw)
		}
		if strings.ContainsAny(item, "/\\?#@ ") && !strings.Contains(item, "/") {
			return ruleSet{}, apperror.Invalidf("invalid egress allowlist entry %q", raw)
		}
		if _, dup := seen[item]; dup {
			continue
		}
		seen[item] = struct{}{}
		rs.raw = append(rs.raw, item)

		// Check CIDR (e.g. 10.0.0.0/8 or 10.0.0.0/8:443)
		if strings.Contains(item, "/") {
			cidrPart := item
			port := ""
			if idx := strings.LastIndex(item, ":"); idx > strings.LastIndex(item, "/") {
				cidrPart = item[:idx]
				port = item[idx+1:]
				if err := validatePort(port); err != nil {
					return ruleSet{}, apperror.Invalidf("invalid port in egress entry %q: %v", raw, err)
				}
			}
			prefix, err := netip.ParsePrefix(cidrPart)
			if err != nil {
				return ruleSet{}, apperror.Invalidf("invalid CIDR in egress entry %q: %v", raw, err)
			}
			rs.cidrs = append(rs.cidrs, cidrRule{prefix: prefix.Masked(), port: port})
			continue
		}

		host, port, err := splitHostOptionalPort(item)
		if err != nil {
			return ruleSet{}, apperror.Invalidf("invalid egress allowlist entry %q: %v", raw, err)
		}
		if strings.HasPrefix(host, "*.") {
			suffix := host[1:] // ".example.com"
			if len(suffix) < 3 || strings.Contains(suffix[1:], "*") || strings.HasPrefix(suffix, "..") {
				return ruleSet{}, apperror.Invalidf("invalid wildcard domain in egress entry %q", raw)
			}
			rs.wildcards = append(rs.wildcards, wildcardRule{suffix: suffix, port: port})
			continue
		}
		if strings.Contains(host, "*") {
			return ruleSet{}, apperror.Invalidf("wildcard is only allowed as leading '*.' in egress entry %q", raw)
		}
		if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
			addr = normalizeIP(addr)
			bits := addr.BitLen()
			rs.cidrs = append(rs.cidrs, cidrRule{prefix: netip.PrefixFrom(addr, bits), port: port})
			continue
		}
		if port != "" {
			rs.exactPorts[host+":"+port] = struct{}{}
		} else {
			rs.exactHosts[host] = struct{}{}
		}
	}
	return rs, nil
}

func splitHostOptionalPort(value string) (string, string, error) {
	if strings.HasPrefix(value, "[") {
		host, port, err := net.SplitHostPort(value)
		if err == nil {
			if err := validatePort(port); err != nil {
				return "", "", err
			}
			return strings.Trim(host, "[]"), port, nil
		}
		if strings.HasSuffix(value, "]") {
			return strings.Trim(value, "[]"), "", nil
		}
		return "", "", fmt.Errorf("malformed bracketed host")
	}
	if strings.Count(value, ":") == 1 {
		host, port, err := net.SplitHostPort(value)
		if err != nil {
			return "", "", err
		}
		if err := validatePort(port); err != nil {
			return "", "", err
		}
		if host == "" {
			return "", "", fmt.Errorf("empty host")
		}
		return host, port, nil
	}
	if strings.Count(value, ":") > 1 {
		// Bare IPv6 address without port.
		if _, err := netip.ParseAddr(value); err != nil {
			return "", "", err
		}
		return value, "", nil
	}
	if value == "" {
		return "", "", fmt.Errorf("empty host")
	}
	return value, "", nil
}

func validatePort(port string) error {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("port must be 1-65535")
	}
	return nil
}

func (p *Policy) Mode() string {
	if p == nil {
		return ModeOff
	}
	return p.mode
}

func (p *Policy) DenyPrivateIPs() bool {
	if p == nil {
		return false
	}
	return p.denyPrivateIPs
}

func (p *Policy) RequireHTTPS() bool {
	if p == nil {
		return false
	}
	return p.requireHTTPS
}

func (p *Policy) Allowlist() []string {
	if p == nil {
		return nil
	}
	return append([]string(nil), p.rules.raw...)
}

// HasAllowlist reports whether this policy or any parent deployment baseline
// restricts outbound targets with an explicit allowlist.
func (p *Policy) HasAllowlist() bool {
	if p == nil {
		return false
	}
	return !p.rules.empty() || (p.parent != nil && p.parent.HasAllowlist())
}

// Intersect returns a narrowed policy that enforces both the deployment
// baseline (p) and the tenant override. A tenant can never relax deployment
// restrictions.
func (p *Policy) Intersect(override TenantOverride) (*Policy, error) {
	if !override.Enabled {
		return p, nil
	}
	rs, err := compileRuleSet(override.AllowedHosts)
	if err != nil {
		return nil, err
	}
	baseMode := ModeOff
	baseDenyPrivate := false
	baseRequireHTTPS := false
	if p != nil {
		baseMode = p.mode
		baseDenyPrivate = p.denyPrivateIPs
		baseRequireHTTPS = p.requireHTTPS
	}
	effectiveMode := ModeEnforce
	if baseMode == ModeEnforce {
		effectiveMode = ModeEnforce
	}
	return &Policy{
		mode:           effectiveMode,
		denyPrivateIPs: baseDenyPrivate || override.DenyPrivateIPs,
		requireHTTPS:   baseRequireHTTPS || override.RequireHTTPS,
		rules:          rs,
		parent:         p,
	}, nil
}

func (rs ruleSet) empty() bool {
	return len(rs.raw) == 0
}

func (rs ruleSet) matchesHostPort(host, port string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if _, ok := rs.exactHosts[host]; ok {
		return true
	}
	if port != "" {
		if _, ok := rs.exactPorts[host+":"+port]; ok {
			return true
		}
	}
	for _, w := range rs.wildcards {
		if w.port != "" && w.port != port {
			continue
		}
		if strings.HasSuffix(host, w.suffix) && len(host) > len(w.suffix) {
			return true
		}
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return rs.matchesIP(normalizeIP(addr), port)
	}
	return false
}

func normalizeIP(addr netip.Addr) netip.Addr {
	return addr.WithZone("").Unmap()
}

func (rs ruleSet) matchesIP(addr netip.Addr, port string) bool {
	addr = normalizeIP(addr)
	for _, c := range rs.cidrs {
		if c.port != "" && c.port != port {
			continue
		}
		if c.prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func matchesCloudMetadataPrefix(addr netip.Addr) bool {
	for _, prefix := range cloudMetadataPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// IsCloudMetadataIP reports whether addr targets a cloud metadata or link-local
// address directly, via IPv4-mapped IPv6, or embedded in NAT64 (RFC 6052/8215),
// 6to4 (RFC 3056), or Teredo (RFC 4380). Any IPv6 zone identifier is stripped
// before prefix matching. Returns false for an invalid (zero) addr.
func IsCloudMetadataIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = normalizeIP(addr)
	if matchesCloudMetadataPrefix(addr) {
		return true
	}
	if nat64WellKnownPrefix.Contains(addr) {
		raw := addr.As16()
		embedded := netip.AddrFrom4([4]byte{raw[12], raw[13], raw[14], raw[15]})
		if matchesCloudMetadataPrefix(embedded) {
			return true
		}
	}
	// RFC 8215 local-use NAT64 prefix (64:ff9b:1::/48) can embed IPv4 targets
	// at /96, /64, /56, or /48 offsets per RFC 6052 Section 2.2.
	if nat64LocalUsePrefix.Contains(addr) {
		raw := addr.As16()
		candidates := [4]netip.Addr{
			netip.AddrFrom4([4]byte{raw[12], raw[13], raw[14], raw[15]}), // /96
			netip.AddrFrom4([4]byte{raw[9], raw[10], raw[11], raw[12]}),  // /64
			netip.AddrFrom4([4]byte{raw[7], raw[9], raw[10], raw[11]}),   // /56
			netip.AddrFrom4([4]byte{raw[6], raw[7], raw[9], raw[10]}),    // /48
		}
		for _, embedded := range candidates {
			if matchesCloudMetadataPrefix(embedded) {
				return true
			}
		}
	}
	// RFC 3056 6to4 (2002::/16) embeds the IPv4 address in bytes 2..5.
	if sixToFourPrefix.Contains(addr) {
		raw := addr.As16()
		embedded := netip.AddrFrom4([4]byte{raw[2], raw[3], raw[4], raw[5]})
		if matchesCloudMetadataPrefix(embedded) {
			return true
		}
	}
	// RFC 4380 Teredo (2001:0000::/32) embeds the obfuscated IPv4 address in
	// bytes 12..15 (XOR 0xff).
	if teredoPrefix.Contains(addr) {
		raw := addr.As16()
		embedded := netip.AddrFrom4([4]byte{^raw[12], ^raw[13], ^raw[14], ^raw[15]})
		if matchesCloudMetadataPrefix(embedded) {
			return true
		}
	}
	return false
}

// IsPrivateOrLocalIP reports whether addr is invalid (fail-closed) or belongs
// to a private, loopback, link-local, multicast, unspecified, CGNAT,
// benchmarking, reserved, or IPv6-transition prefix.
func IsPrivateOrLocalIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = normalizeIP(addr)
	if addr.IsPrivate() ||
		addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// IPCheckOptions configures standalone IP validation performed by ValidateIP.
type IPCheckOptions struct {
	AllowPrivate bool
}

// ValidateIP checks a single target IP address for validity, disallowed IPv6
// zone identifiers, cloud metadata / link-local ranges, and (when
// !opts.AllowPrivate) private or reserved ranges.
func ValidateIP(addr netip.Addr, opts IPCheckOptions) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid target IP address", apperror.ErrEgressDenied)
	}
	if addr.Zone() != "" {
		return fmt.Errorf("%w: IPv6 zone identifier is not permitted", apperror.ErrEgressDenied)
	}
	clean := normalizeIP(addr)
	if IsCloudMetadataIP(clean) {
		return fmt.Errorf("%w: target resolves to a blocked cloud metadata address", apperror.ErrEgressDenied)
	}
	if !opts.AllowPrivate && IsPrivateOrLocalIP(clean) {
		return fmt.Errorf("%w: target resolves to a private or reserved address", apperror.ErrEgressDenied)
	}
	return nil
}

// DialOptions configures NewSafeDialContext for standalone SSRF- and
// DNS-rebinding-safe outbound dialing.
type DialOptions struct {
	AllowPrivate bool
	Dialer       *net.Dialer
	LookupIP     func(ctx context.Context, host string) ([]netip.Addr, error)
}

// NewSafeDialContext returns a DialContext function that validates literal IPs
// and all DNS-resolved A/AAAA records via ValidateIP before dialing any
// candidate (fail-closed), preventing DNS rebinding and mixed-record bypasses
// while preserving dual-stack failover across validated addresses.
func NewSafeDialContext(opts DialOptions) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := opts.Dialer
	if dialer == nil {
		dialer = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	}
	lookup := opts.LookupIP
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	checkOpts := IPCheckOptions{AllowPrivate: opts.AllowPrivate}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: malformed dial target %q", apperror.ErrEgressDenied, addr)
		}
		if parsedIP, parseErr := netip.ParseAddr(host); parseErr == nil {
			if err := ValidateIP(parsedIP, checkOpts); err != nil {
				return nil, err
			}
			clean := normalizeIP(parsedIP)
			return dialer.DialContext(ctx, network, net.JoinHostPort(clean.String(), port))
		}
		ips, err := lookup(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve outbound host %q: %w", host, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("outbound host %q resolved to no addresses", host)
		}
		validated := make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			if err := ValidateIP(ip, checkOpts); err != nil {
				return nil, err
			}
			validated = append(validated, normalizeIP(ip))
		}
		var lastErr error
		for _, ip := range validated {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

// ValidateURL checks whether rawURL is permitted by this policy (and any
// parent deployment baseline).
func (p *Policy) ValidateURL(rawURL string) Decision {
	if p == nil || p.mode == ModeOff {
		return Decision{Allowed: true, Mode: ModeOff}
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed == nil || parsed.Hostname() == "" {
		return p.decide(false, "", "invalid outbound model URL")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return p.decide(false, parsed.Hostname(), fmt.Sprintf("unsupported scheme %q", scheme))
	}
	rawHost := parsed.Hostname()
	if !strings.Contains(rawHost, ":") {
		rawHost = strings.TrimSuffix(rawHost, ".")
	}
	host := strings.ToLower(rawHost)
	port := parsed.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	var parentAudited Decision
	if p.parent != nil && p.parent.mode != ModeOff {
		parentDecision := p.parent.ValidateURL(rawURL)
		if !parentDecision.Allowed {
			return parentDecision
		}
		if parentDecision.Audited {
			parentAudited = parentDecision
		}
	}
	if p.requireHTTPS && scheme != "https" {
		return p.decide(false, host, "outbound model endpoint must use https")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		hasZone := addr.Zone() != ""
		addr = normalizeIP(addr)
		if IsCloudMetadataIP(addr) && !p.rules.matchesIP(addr, port) {
			return p.decide(false, host, "cloud metadata endpoint is blocked by egress policy")
		}
		if p.denyPrivateIPs && IsPrivateOrLocalIP(addr) {
			return p.decide(false, host, "private or loopback IP is blocked by egress policy")
		}
		if hasZone {
			return p.decide(false, host, "IPv6 zone identifier is not permitted in outbound model URL")
		}
	} else if strings.Contains(host, "%") {
		return p.decide(false, host, "IPv6 zone identifier is not permitted in outbound model URL")
	}
	if !p.rules.empty() && !p.rules.matchesHostPort(host, port) {
		return p.decide(false, host, fmt.Sprintf("host %q is not in model egress allowlist", host))
	}
	if parentAudited.Audited {
		return Decision{Allowed: true, Audited: true, Mode: parentAudited.Mode, Host: host, Reason: parentAudited.Reason}
	}
	return Decision{Allowed: true, Mode: p.mode, Host: host, Reason: "allowed"}
}

func (p *Policy) validateResolvedIP(host, port string, addr netip.Addr) Decision {
	if p == nil || p.mode == ModeOff {
		return Decision{Allowed: true, Mode: ModeOff, Host: host}
	}
	if !addr.IsValid() {
		return p.decide(false, host, "resolved IP is invalid")
	}
	var parentAudited Decision
	if p.parent != nil && p.parent.mode != ModeOff {
		d := p.parent.validateResolvedIP(host, port, addr)
		if !d.Allowed {
			return d
		}
		if d.Audited {
			parentAudited = d
		}
	}
	hasZone := addr.Zone() != ""
	addr = normalizeIP(addr)
	if IsCloudMetadataIP(addr) && !p.rules.matchesIP(addr, port) {
		return p.decide(false, host, fmt.Sprintf("resolved IP %s is a blocked cloud metadata endpoint", addr))
	}
	if p.denyPrivateIPs && IsPrivateOrLocalIP(addr) {
		return p.decide(false, host, fmt.Sprintf("resolved IP %s is private or loopback", addr))
	}
	if hasZone {
		return p.decide(false, host, "IPv6 zone identifier is not permitted")
	}
	if !p.rules.empty() && !p.rules.matchesHostPort(host, port) && !p.rules.matchesIP(addr, port) {
		return p.decide(false, host, fmt.Sprintf("host %q (%s) is not in model egress allowlist", host, addr))
	}
	if parentAudited.Audited {
		return Decision{Allowed: true, Audited: true, Mode: parentAudited.Mode, Host: host, Reason: parentAudited.Reason}
	}
	return Decision{Allowed: true, Mode: p.mode, Host: host, Reason: "allowed"}
}

func (p *Policy) decide(ok bool, host, reason string) Decision {
	if ok {
		return Decision{Allowed: true, Mode: p.mode, Host: host, Reason: reason}
	}
	if p.mode == ModeAudit {
		return Decision{Allowed: true, Audited: true, Mode: p.mode, Host: host, Reason: reason}
	}
	return Decision{Allowed: false, Mode: p.mode, Host: host, Reason: reason}
}

// BlockedError wraps an egress denial with apperror.ErrEgressDenied so HTTP
// handlers map it to 403 egress_denied.
func BlockedError(d Decision) error {
	return fmt.Errorf("%w: %s", apperror.ErrEgressDenied, d.Reason)
}

// DecisionHook receives every outbound egress evaluation for metrics/audit.
type DecisionHook func(ctx context.Context, targetURL string, decision Decision)

// PolicyResolver optionally narrows the deployment Policy using the caller's
// tenant context.
type PolicyResolver interface {
	Resolve(ctx context.Context) (*Policy, error)
}

// Guard combines a deployment baseline Policy, an optional tenant resolver,
// and an observability hook. It builds safe *http.Client instances that guard
// URLs, DNS resolution (preventing DNS rebinding), and HTTP redirects.
type Guard struct {
	base     *Policy
	resolver PolicyResolver
	hook     DecisionHook
	lookupIP func(ctx context.Context, host string) ([]netip.Addr, error)
}

func NewGuard(base *Policy, resolver PolicyResolver, hook DecisionHook) *Guard {
	return &Guard{base: base, resolver: resolver, hook: hook}
}

func (g *Guard) Base() *Policy {
	if g == nil {
		return nil
	}
	return g.base
}

func (g *Guard) EffectivePolicy(ctx context.Context) (*Policy, error) {
	if g == nil {
		return nil, nil
	}
	if g.resolver != nil {
		policy, err := g.resolver.Resolve(ctx)
		if err != nil {
			return nil, err
		}
		if policy != nil {
			return policy, nil
		}
	}
	return g.base, nil
}

// ValidateURL checks rawURL against the effective policy for ctx and triggers
// the decision hook.
func (g *Guard) ValidateURL(ctx context.Context, rawURL string) (Decision, error) {
	policy, err := g.EffectivePolicy(ctx)
	if err != nil {
		return Decision{Allowed: false, Reason: err.Error()}, err
	}
	return g.validateURLWithPolicy(ctx, policy, rawURL)
}

func (g *Guard) validateURLWithPolicy(ctx context.Context, policy *Policy, rawURL string) (Decision, error) {
	if policy == nil || policy.Mode() == ModeOff {
		return Decision{Allowed: true, Mode: ModeOff}, nil
	}
	d := policy.ValidateURL(rawURL)
	if g.hook != nil {
		g.hook(ctx, rawURL, d)
	}
	if !d.Allowed {
		return d, BlockedError(d)
	}
	return d, nil
}

type redirectValidatedURLKey struct{}

func effectiveURLPort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	return ""
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	hostA := strings.ToLower(strings.TrimSuffix(a.Hostname(), "."))
	hostB := strings.ToLower(strings.TrimSuffix(b.Hostname(), "."))
	return strings.EqualFold(a.Scheme, b.Scheme) && hostA == hostB && effectiveURLPort(a) == effectiveURLPort(b)
}

func stripSensitiveRedirectHeaders(h http.Header) {
	if h == nil {
		return
	}
	for k := range h {
		if strings.EqualFold(k, "Authorization") ||
			strings.EqualFold(k, "Proxy-Authorization") ||
			strings.EqualFold(k, "Cookie") ||
			strings.EqualFold(k, "X-API-Key") ||
			strings.EqualFold(k, "api-key") {
			delete(h, k)
		}
	}
}

func policyAllowsCloudMetadata(p *Policy) bool {
	if p == nil || p.mode != ModeEnforce {
		return true
	}
	if p.parent != nil && p.parent.mode != ModeOff && !policyAllowsCloudMetadata(p.parent) {
		return false
	}
	for _, rule := range p.rules.cidrs {
		for _, meta := range cloudMetadataPrefixes {
			if rule.prefix.Overlaps(meta) {
				return true
			}
		}
		if rule.prefix.Overlaps(nat64WellKnownPrefix) || rule.prefix.Overlaps(nat64LocalUsePrefix) ||
			rule.prefix.Overlaps(sixToFourPrefix) || rule.prefix.Overlaps(teredoPrefix) {
			return true
		}
	}
	return false
}

func (g *Guard) checkDialIP(ctx context.Context, policy *Policy, target, host, port string, ip netip.Addr) (netip.Addr, error) {
	d := policy.validateResolvedIP(host, port, ip)
	if !d.Allowed || d.Audited {
		if g.hook != nil {
			g.hook(ctx, target, d)
		}
		if !d.Allowed {
			return netip.Addr{}, BlockedError(d)
		}
	}
	if !ip.IsValid() {
		return netip.Addr{}, fmt.Errorf("%w: resolved IP is invalid", apperror.ErrEgressDenied)
	}
	return normalizeIP(ip), nil
}

func (g *Guard) dialContext(dialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		policy, err := g.EffectivePolicy(ctx)
		if err != nil {
			return nil, err
		}
		if policy == nil || policy.Mode() == ModeOff {
			return dialer.DialContext(ctx, network, addr)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: malformed dial target %q", apperror.ErrEgressDenied, addr)
		}
		target := "tcp://" + addr
		if parsedIP, parseErr := netip.ParseAddr(host); parseErr == nil {
			cleanIP, checkErr := g.checkDialIP(ctx, policy, target, host, port, parsedIP)
			if checkErr != nil {
				return nil, checkErr
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(cleanIP.String(), port))
		}
		var ips []netip.Addr
		if g.lookupIP != nil {
			ips, err = g.lookupIP(ctx, host)
		} else {
			ips, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
		if err != nil {
			return nil, fmt.Errorf("resolve outbound host %q: %w", host, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("outbound host %q resolved to no addresses", host)
		}
		// Validate every resolved address before dialing so a dual-homed or
		// rebinding DNS record cannot slip an internal IP through, then iterate
		// across all validated IPs to support IPv6 -> IPv4 dual-stack failover.
		validated := make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			cleanIP, checkErr := g.checkDialIP(ctx, policy, target, host, port, ip)
			if checkErr != nil {
				return nil, checkErr
			}
			validated = append(validated, cleanIP)
		}
		var lastErr error
		for _, ip := range validated {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

// HTTPClient returns an *http.Client that enforces the Guard on request URLs,
// resolved IPs (anti-DNS-rebinding), and HTTP redirects.
func (g *Guard) HTTPClient(timeout time.Duration) *http.Client {
	if g == nil {
		return &http.Client{Timeout: timeout}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	dialContext := g.dialContext(dialer)

	newTransport := func() *http.Transport {
		var tr *http.Transport
		if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
			tr = dt.Clone()
		} else {
			tr = &http.Transport{
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          100,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
			}
		}
		// Never inherit http.ProxyFromEnvironment: outbound proxies bypass
		// DialContext IP validation and enable SSRF/allowlist evasion.
		tr.Proxy = nil
		tr.DialContext = dialContext
		return tr
	}

	// Isolate keep-alive TCP connection pools by effective security posture so a
	// request under DenyPrivateIPs=true (or ModeEnforce) can never reuse an idle
	// connection opened under DenyPrivateIPs=false, ModeAudit, or ModeOff.
	rt := &guardedRoundTripper{
		guard:      g,
		base:       newTransport(),
		strict:     newTransport(),
		permissive: newTransport(),
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: rt,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("stopped after maximum redirects")
			}
			if len(via) > 0 && (!sameOrigin(via[0].URL, req.URL) || !sameOrigin(via[len(via)-1].URL, req.URL)) {
				stripSensitiveRedirectHeaders(req.Header)
			}
			targetURL := req.URL.String()
			if _, err := g.ValidateURL(req.Context(), targetURL); err != nil {
				return err
			}
			// Mark this exact target URL as already validated so RoundTrip does
			// not double-fire g.hook for the same redirect hop.
			*req = *req.WithContext(context.WithValue(req.Context(), redirectValidatedURLKey{}, targetURL))
			return nil
		},
	}
}

type guardedRoundTripper struct {
	guard      *Guard
	base       http.RoundTripper // enforce + denyPrivateIPs=false (no metadata allowlisted)
	strict     http.RoundTripper // enforce + denyPrivateIPs=true
	permissive http.RoundTripper // off / audit / metadata-allowlisted
}

func (rt *guardedRoundTripper) selectTransport(policy *Policy) http.RoundTripper {
	if policy == nil || policy.Mode() != ModeEnforce {
		if rt.permissive != nil {
			return rt.permissive
		}
		return rt.base
	}
	if policy.DenyPrivateIPs() {
		if rt.strict != nil {
			return rt.strict
		}
		return rt.base
	}
	if policyAllowsCloudMetadata(policy) {
		if rt.permissive != nil {
			return rt.permissive
		}
		return rt.base
	}
	return rt.base
}

func (rt *guardedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	policy, err := rt.guard.EffectivePolicy(req.Context())
	if err != nil {
		return nil, err
	}
	targetURL := req.URL.String()
	if prev, ok := req.Context().Value(redirectValidatedURLKey{}).(string); !ok || prev != targetURL {
		if _, err := rt.guard.validateURLWithPolicy(req.Context(), policy, targetURL); err != nil {
			return nil, err
		}
	}
	return rt.selectTransport(policy).RoundTrip(req)
}

func (rt *guardedRoundTripper) CloseIdleConnections() {
	for _, tr := range []http.RoundTripper{rt.base, rt.strict, rt.permissive} {
		if closer, ok := tr.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
}

// DefaultGuard holds the process-wide model egress guard used by netprobe and
// adapters constructed without an explicit guard.
var (
	defaultGuardMu sync.RWMutex
	defaultGuard   *Guard
)

func SetDefaultGuard(g *Guard) {
	defaultGuardMu.Lock()
	defaultGuard = g
	defaultGuardMu.Unlock()
}

func DefaultGuard() *Guard {
	defaultGuardMu.RLock()
	g := defaultGuard
	defaultGuardMu.RUnlock()
	return g
}
