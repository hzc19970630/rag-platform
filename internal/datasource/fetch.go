package datasource

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
)

const (
	maxRedirects    = 3
	maxManifestItem = 10000
	maxRetry        = 3
	limiterIdleTTL  = 30 * time.Minute

	SyncModeFull        = "full"
	SyncModeIncremental = "incremental"
)

var (
	// errSecurityRejected marks SSRF, cloud-metadata, or unsafe redirect
	// rejections that must fail permanently without retries.
	errSecurityRejected = errors.New("request blocked by security policy")
	maxLimiterEntries   = 4096
)

// Credentials is the plaintext shape of a connector credential. It only ever
// exists inside the API process (while sealing) and the worker process (while
// fetching). The database stores an AES-GCM / KMS envelope instead.
type Credentials struct {
	Type         string `json:"type"`
	Token        string `json:"token,omitempty"`
	Username     string `json:"username,omitempty"`
	Password     string `json:"password,omitempty"`
	HeaderName   string `json:"headerName,omitempty"`
	AccessKey    string `json:"accessKey,omitempty"`
	SecretKey    string `json:"secretKey,omitempty"`
	SessionToken string `json:"sessionToken,omitempty"`
}

type ManifestItem struct {
	ExternalID string `json:"id"`
	URL        string `json:"url"`
	// Path is an optional filename/permission path hint. The filename from Path
	// (or the URL basename) determines the ingestion type by extension.
	Path string `json:"path,omitempty"`
	// Version is the remote change token. When present and unchanged, the item
	// is skipped without downloading it.
	Version string `json:"version,omitempty"`
	// SHA256 is an optional expected content digest. It is verified after
	// download and also serves as a change token.
	SHA256 string `json:"sha256,omitempty"`
	// Deleted signals an explicit remote tombstone returned by OA/DMS feeds so
	// the worker tombstones the item immediately without downloading it.
	Deleted bool `json:"deleted,omitempty"`
	// ACL carries optional per-item source permissions (groups, departments,
	// users, or structured principals) enforced when aclMode='source_item_acl'.
	ACL *SourceACL `json:"acl,omitempty"`
}

type Manifest struct {
	Items              []ManifestItem `json:"items"`
	DeletedExternalIDs []string       `json:"deletedExternalIds,omitempty"`
	DefaultACL         *SourceACL     `json:"defaultAcl,omitempty"`
	Truncated          bool           `json:"truncated,omitempty"`
	NextCursor         string         `json:"nextCursor,omitempty"`
	SyncMode           string         `json:"syncMode,omitempty"`
}

type RemoteFile struct {
	Content     []byte
	ContentHash string
	ContentType string
}

// RetryableError marks a remote failure that a later attempt may resolve
// (network error, timeout, 429 or 5xx). The sync worker leaves the run active
// and lets Asynq retry instead of recording a per-item failure.
type RetryableError struct {
	Err error
}

func (e *RetryableError) Error() string { return e.Err.Error() }

func (e *RetryableError) Unwrap() error { return e.Err }

func IsRetryable(err error) bool {
	var retryable *RetryableError
	return errors.As(err, &retryable)
}

// FetchOptions carries the operator-configured guardrails. Every value is
// applied per request, so a connector cannot widen its own limits.
type FetchOptions struct {
	AllowPrivateNetworks     bool
	Timeout                  time.Duration
	MaxManifestBytes         int64
	MaxFileBytes             int64
	DefaultRequestsPerSecond float64
}

// Fetcher performs connector HTTP reads behind an SSRF guard, a per-connector
// rate limiter, bounded bodies and bounded retries. Credentials are attached
// only to same-scheme, same-host requests, so a manifest that points at a
// third-party host cannot exfiltrate the connector secret.
type Fetcher struct {
	client       *http.Client
	transport    *http.Transport
	allowPrivate bool
	maxManifest  int64
	maxFile      int64
	defaultRate  float64
	timeout      time.Duration

	mu       sync.Mutex
	limiters map[string]*rateLimiter
}

func NewFetcher(options FetchOptions) *Fetcher {
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	maxManifest := options.MaxManifestBytes
	if maxManifest <= 0 {
		maxManifest = 2 * 1024 * 1024
	}
	maxFile := options.MaxFileBytes
	if maxFile <= 0 {
		maxFile = 100 * 1024 * 1024
	}
	defaultRate := options.DefaultRequestsPerSecond
	if defaultRate <= 0 {
		defaultRate = 2
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: egress.NewSafeDialContext(egress.DialOptions{
			AllowPrivate: options.AllowPrivateNetworks,
			Dialer:       dialer,
		}),
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
		MaxIdleConns:          20,
		IdleConnTimeout:       60 * time.Second,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("%w: too many redirects", errSecurityRejected)
			}
			origin := via[0].URL
			if !sameHost(origin, request.URL) {
				return fmt.Errorf("%w: cross-host redirect rejected", errSecurityRejected)
			}
			if origin.Scheme == "https" && request.URL.Scheme != "https" {
				return fmt.Errorf("%w: cross-scheme redirect rejected", errSecurityRejected)
			}
			if request.URL.Scheme != "http" && request.URL.Scheme != "https" {
				return fmt.Errorf("%w: redirect scheme must be http or https", errSecurityRejected)
			}
			if err := checkEgressURL(request.Context(), request.URL.String(), options.AllowPrivateNetworks); err != nil {
				return err
			}
			return nil
		},
	}
	return &Fetcher{
		client:       client,
		transport:    transport,
		allowPrivate: options.AllowPrivateNetworks,
		maxManifest:  maxManifest,
		maxFile:      maxFile,
		defaultRate:  defaultRate,
		timeout:      timeout,
		limiters:     map[string]*rateLimiter{},
	}
}

// Transport returns the shared SSRF-guarded HTTP transport so source adapters
// such as S3 inherit the exact same DNS-rebinding and metadata IP defenses.
func (f *Fetcher) Transport() *http.Transport {
	if f == nil {
		return nil
	}
	return f.transport
}

func (f *Fetcher) MaxManifestBytes() int64 { return f.maxManifest }
func (f *Fetcher) MaxFileBytes() int64     { return f.maxFile }
func (f *Fetcher) Timeout() time.Duration  { return f.timeout }

// WaitRateLimit blocks until connectorID's rate limiter permits the next call.
func (f *Fetcher) WaitRateLimit(ctx context.Context, connectorID string, requestsPerSecond float64) error {
	if f == nil {
		return nil
	}
	return f.limiter(connectorID, requestsPerSecond).wait(ctx)
}

// ParseManifestURL validates the configured entry point. Item URLs may be
// relative to it.
func ParseManifestURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, apperror.Invalidf("manifest URL is invalid: unsupported URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, apperror.Invalidf("unsupported manifest URL scheme")
	}
	if parsed.Host == "" {
		return nil, apperror.Invalidf("manifest URL host is required")
	}
	if parsed.User != nil {
		return nil, apperror.Invalidf("manifest URL credentials are unsupported")
	}
	return parsed, nil
}

// FetchManifest downloads and normalizes the manifest. The returned hash is a
// canonical digest over the sorted item list: it changes when any item's
// identity, URL, version or checksum changes, regardless of JSON ordering. An
// empty list is a valid snapshot: the source currently has no items, so every
// previously synced item becomes a tombstone.
func (f *Fetcher) FetchManifest(ctx context.Context, connectorID string, manifestURL *url.URL, credential *Credentials, requestsPerSecond float64) (Manifest, string, error) {
	body, _, err := f.get(ctx, connectorID, manifestURL.String(), manifestURL, credential, requestsPerSecond, "application/json", f.maxManifest)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("fetch manifest: %w", err)
	}
	var manifest Manifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return Manifest{}, "", fmt.Errorf("decode manifest: %w", err)
	}
	if len(manifest.Items) > maxManifestItem {
		return Manifest{}, "", fmt.Errorf("manifest contains more than %d items", maxManifestItem)
	}
	seen := make(map[string]struct{}, len(manifest.Items))
	for index := range manifest.Items {
		item := &manifest.Items[index]
		item.ExternalID = strings.TrimSpace(item.ExternalID)
		if item.ExternalID == "" {
			return Manifest{}, "", fmt.Errorf("manifest item %d has no id", index)
		}
		if len(item.ExternalID) > 512 {
			return Manifest{}, "", fmt.Errorf("manifest item id exceeds 512 characters")
		}
		if _, exists := seen[item.ExternalID]; exists {
			return Manifest{}, "", fmt.Errorf("manifest contains duplicate item id %q", item.ExternalID)
		}
		seen[item.ExternalID] = struct{}{}
		itemURL, err := resolveItemURL(manifestURL, item.URL)
		if err != nil {
			return Manifest{}, "", fmt.Errorf("manifest item %q: %w", item.ExternalID, err)
		}
		item.URL = itemURL
		item.Version = strings.TrimSpace(item.Version)
		if len(item.Version) > 255 {
			return Manifest{}, "", fmt.Errorf("manifest item %q version exceeds 255 characters", item.ExternalID)
		}
		item.SHA256 = strings.ToLower(strings.TrimSpace(item.SHA256))
		if item.SHA256 != "" && !isHexDigest(item.SHA256) {
			return Manifest{}, "", fmt.Errorf("manifest item %q has an invalid sha256", item.ExternalID)
		}
		if len(item.Path) > 1024 {
			return Manifest{}, "", fmt.Errorf("manifest item %q path exceeds 1024 characters", item.ExternalID)
		}
		item.ACL = normalizeSourceACL(item.ACL)
	}
	manifest.DefaultACL = normalizeSourceACL(manifest.DefaultACL)
	manifest.SyncMode = strings.ToLower(strings.TrimSpace(manifest.SyncMode))
	return manifest, manifestHash(manifest), nil
}

func (f *Fetcher) FetchFile(ctx context.Context, connectorID string, item ManifestItem, manifestURL *url.URL, credential *Credentials, requestsPerSecond float64) (RemoteFile, error) {
	itemURL, err := resolveItemURL(manifestURL, item.URL)
	if err != nil {
		return RemoteFile{}, fmt.Errorf("manifest item %q: %w", item.ExternalID, err)
	}
	body, contentType, err := f.get(ctx, connectorID, itemURL, manifestURL, credential, requestsPerSecond, "*/*", f.maxFile)
	if err != nil {
		return RemoteFile{}, fmt.Errorf("fetch manifest item %q: %w", item.ExternalID, err)
	}
	digest := sha256.Sum256(body)
	contentHash := hex.EncodeToString(digest[:])
	if item.SHA256 != "" && contentHash != item.SHA256 {
		return RemoteFile{}, fmt.Errorf("manifest item %q checksum mismatch", item.ExternalID)
	}
	return RemoteFile{Content: body, ContentHash: contentHash, ContentType: contentType}, nil
}

// ItemFilename derives a safe basename. Directory components in a remote path
// are discarded so a manifest cannot influence the object key layout.
func ItemFilename(item ManifestItem) string {
	candidate := strings.TrimSpace(item.Path)
	if candidate == "" {
		if parsed, err := url.Parse(item.URL); err == nil {
			candidate = parsed.Path
		}
	}
	name := path.Base(strings.ReplaceAll(candidate, "\\", "/"))
	if name == "." || name == "/" {
		return ""
	}
	return name
}

func (f *Fetcher) get(ctx context.Context, connectorID, rawURL string, credentialOrigin *url.URL, credential *Credentials, requestsPerSecond float64, accept string, maxBytes int64) ([]byte, string, error) {
	headers := map[string]string{"Accept": accept}
	body, contentType, _, err := f.DoRequest(ctx, connectorID, http.MethodGet, rawURL, credentialOrigin, credential, headers, nil, requestsPerSecond, maxBytes, http.StatusOK)
	return body, contentType, err
}

// DoRequest executes an HTTP method (GET, PROPFIND, etc.) behind the Fetcher's
// SSRF guard, per-connector rate limiter, same-origin credential scoping,
// bounded body reader, and 429/5xx exponential backoff retries.
func (f *Fetcher) DoRequest(ctx context.Context, connectorID, method, rawURL string, credentialOrigin *url.URL, credential *Credentials, extraHeaders map[string]string, reqBody []byte, requestsPerSecond float64, maxBytes int64, okStatuses ...int) ([]byte, string, int, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return nil, "", 0, fmt.Errorf("remote URL is invalid")
	}
	if err := checkEgressURL(ctx, parsed.String(), f.allowPrivate); err != nil {
		return nil, "", 0, fmt.Errorf("remote request failed: %w", err)
	}
	if maxBytes <= 0 {
		maxBytes = f.maxManifest
	}
	if len(okStatuses) == 0 {
		okStatuses = []int{http.StatusOK}
	}
	isOK := func(code int) bool {
		for _, allowed := range okStatuses {
			if code == allowed {
				return true
			}
		}
		return false
	}
	limiter := f.limiter(connectorID, requestsPerSecond)
	var lastErr error
	for attempt := 0; attempt < maxRetry; attempt++ {
		if err := limiter.wait(ctx); err != nil {
			return nil, "", 0, err
		}
		var bodyReader io.Reader
		if len(reqBody) > 0 {
			bodyReader = bytes.NewReader(reqBody)
		}
		request, err := http.NewRequestWithContext(ctx, method, parsed.String(), bodyReader)
		if err != nil {
			return nil, "", 0, fmt.Errorf("build remote request: %w", err)
		}
		request.Header.Set("User-Agent", "rag-platform-connector/1.0")
		for k, v := range extraHeaders {
			if strings.TrimSpace(k) != "" {
				request.Header.Set(k, v)
			}
		}
		if credential != nil && credential.Type != "" && sameOrigin(credentialOrigin, parsed) {
			switch credential.Type {
			case CredBearer:
				request.Header.Set("Authorization", "Bearer "+credential.Token)
			case CredBasic:
				request.SetBasicAuth(credential.Username, credential.Password)
			case CredHeader:
				if credential.HeaderName != "" {
					request.Header.Set(credential.HeaderName, credential.Token)
				}
			}
		}
		response, err := f.client.Do(request)
		if err != nil {
			if errors.Is(err, errSecurityRejected) || errors.Is(err, apperror.ErrEgressDenied) {
				return nil, "", 0, fmt.Errorf("remote request failed: %w", err)
			}
			if ctx.Err() != nil {
				return nil, "", 0, ctx.Err()
			}
			lastErr = fmt.Errorf("remote request failed: %w", err)
			if attempt+1 < maxRetry {
				if err := sleepContext(ctx, retryDelay(attempt, "")); err != nil {
					return nil, "", 0, err
				}
				continue
			}
			break
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
		closeErr := response.Body.Close()
		if readErr != nil {
			return nil, "", response.StatusCode, &RetryableError{Err: fmt.Errorf("read remote response: %w", readErr)}
		}
		if closeErr != nil {
			return nil, "", response.StatusCode, &RetryableError{Err: fmt.Errorf("close remote response: %w", closeErr)}
		}
		if int64(len(body)) > maxBytes {
			return nil, "", response.StatusCode, fmt.Errorf("remote response exceeds the configured size limit")
		}
		if isOK(response.StatusCode) {
			return body, response.Header.Get("Content-Type"), response.StatusCode, nil
		}
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 {
			lastErr = fmt.Errorf("remote returned HTTP %d", response.StatusCode)
			if attempt+1 < maxRetry {
				if err := sleepContext(ctx, retryDelay(attempt, response.Header.Get("Retry-After"))); err != nil {
					return nil, "", response.StatusCode, err
				}
				continue
			}
			break
		}
		// Client errors are final and the body may contain provider details, so
		// only the status is reported.
		return nil, "", response.StatusCode, fmt.Errorf("remote returned HTTP %d", response.StatusCode)
	}
	return nil, "", 0, &RetryableError{Err: lastErr}
}

func retryDelay(attempt int, retryAfter string) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && seconds > 0 {
		if seconds > 30 {
			seconds = 30
		}
		return time.Duration(seconds) * time.Second
	}
	return time.Duration(1<<attempt) * 500 * time.Millisecond
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (f *Fetcher) limiter(connectorID string, requestsPerSecond float64) *rateLimiter {
	if requestsPerSecond <= 0 {
		requestsPerSecond = f.defaultRate
	}
	interval := time.Duration(float64(time.Second) / requestsPerSecond)
	if interval <= 0 {
		interval = time.Nanosecond
	}
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	limiter, ok := f.limiters[connectorID]
	// The configured rate can change through PATCH. Replacing the limiter keeps
	// the new rate effective on the next request instead of after a restart.
	if !ok || limiter.interval != interval {
		if !ok && maxLimiterEntries > 0 && len(f.limiters) >= maxLimiterEntries {
			f.evictLimitersLocked(now)
		}
		limiter = &rateLimiter{interval: interval, lastUsed: now}
		f.limiters[connectorID] = limiter
	} else {
		limiter.lastUsed = now
	}
	return limiter
}

func (f *Fetcher) evictLimitersLocked(now time.Time) {
	cutoff := now.Add(-limiterIdleTTL)
	for id, entry := range f.limiters {
		if entry.lastUsed.Before(cutoff) {
			delete(f.limiters, id)
		}
	}
	for len(f.limiters) >= maxLimiterEntries {
		var oldestID string
		var oldestAt time.Time
		first := true
		for id, entry := range f.limiters {
			if first || entry.lastUsed.Before(oldestAt) {
				oldestID = id
				oldestAt = entry.lastUsed
				first = false
			}
		}
		if first {
			break
		}
		delete(f.limiters, oldestID)
	}
}

// rateLimiter spaces requests per connector. It is intentionally not a burst
// bucket: remote sources are usually rate-limited over a window, and steady
// spacing keeps the connector inside that window.
type rateLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	next     time.Time
	lastUsed time.Time
}

func (r *rateLimiter) wait(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.mu.Lock()
		now := time.Now()
		if !r.next.After(now) {
			r.next = now.Add(r.interval)
			r.mu.Unlock()
			return nil
		}
		wait := r.next.Sub(now)
		r.mu.Unlock()
		if err := sleepContext(ctx, wait); err != nil {
			return err
		}
	}
}

// checkEgressURL evaluates rawURL against the process-wide egress.DefaultGuard
// when configured. Cloud metadata targets, explicit host allowlists, HTTPS
// requirements, and tenant narrowing rules are always enforced; when
// allowPrivate is true (dev/test FetchOptions.AllowPrivateNetworks or internal
// operator plugin sidecars) and no allowlist or HTTPS rule is active, bare
// private/loopback IP rejections are deferred to the safe dialer so local test
// servers and internal sidecars keep working.
func checkEgressURL(ctx context.Context, rawURL string, allowPrivate bool) error {
	eg := egress.DefaultGuard()
	if eg == nil {
		return nil
	}
	if allowPrivate {
		policy, err := eg.EffectivePolicy(ctx)
		if err != nil {
			return fmt.Errorf("%w: %w", errSecurityRejected, err)
		}
		if policy == nil || policy.Mode() == egress.ModeOff {
			return nil
		}
		if !policy.HasAllowlist() && !policy.RequireHTTPS() && policy.DenyPrivateIPs() {
			if parsed, parseErr := url.Parse(strings.TrimSpace(rawURL)); parseErr == nil {
				rawHost := parsed.Hostname()
				if !strings.Contains(rawHost, ":") {
					rawHost = strings.TrimSuffix(rawHost, ".")
				}
				host := strings.ToLower(rawHost)
				if host == "localhost" || strings.HasSuffix(host, ".localhost") {
					return nil
				}
				if addr, ipErr := netip.ParseAddr(host); ipErr == nil && addr.Zone() == "" {
					if egress.IsPrivateOrLocalIP(addr) && !egress.IsCloudMetadataIP(addr) {
						return nil
					}
				}
			}
		}
	}
	if _, err := eg.ValidateURL(ctx, rawURL); err != nil {
		return fmt.Errorf("%w: %w", errSecurityRejected, err)
	}
	return nil
}

func resolveItemURL(manifestURL *url.URL, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("url is required")
	}
	reference, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("url is invalid")
	}
	resolved := manifestURL.ResolveReference(reference)
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return "", fmt.Errorf("url must use http or https")
	}
	if resolved.Host == "" {
		return "", fmt.Errorf("url must include a host")
	}
	if resolved.User != nil {
		return "", fmt.Errorf("url must not contain credentials")
	}
	return resolved.String(), nil
}

func sameHost(left, right *url.URL) bool {
	return strings.EqualFold(left.Host, right.Host)
}

// sameOrigin scopes credentials to the exact scheme and host they were
// configured for. Host equality alone would let an http item URL on an
// https-configured manifest receive the credential in cleartext.
func sameOrigin(origin, target *url.URL) bool {
	if origin == nil || target == nil {
		return false
	}
	return strings.EqualFold(origin.Scheme, target.Scheme) && strings.EqualFold(origin.Host, target.Host)
}

func manifestHash(manifest Manifest) string {
	canonical := make([]ManifestItem, len(manifest.Items))
	for i, item := range manifest.Items {
		item.ACL = canonicalizeSourceACL(item.ACL)
		canonical[i] = item
	}
	sort.Slice(canonical, func(i, j int) bool { return canonical[i].ExternalID < canonical[j].ExternalID })
	payload := struct {
		Items      []ManifestItem `json:"items"`
		DefaultACL *SourceACL     `json:"defaultAcl,omitempty"`
	}{
		Items:      canonical,
		DefaultACL: canonicalizeSourceACL(manifest.DefaultACL),
	}
	encoded, _ := json.Marshal(payload)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func isHexDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
