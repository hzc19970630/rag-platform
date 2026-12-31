package datasource

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
)

const (
	pluginSchemaVersionV1 = "connector-plugin/v1"
	pluginSchemaVersionV2 = "connector-plugin/v2"
	maxPluginConfigBytes  = 16 * 1024
	defaultPluginTimeout  = 30 * time.Second
	maxPluginTimeoutSec   = 120

	defaultPluginV2PageSize = 100
	maxPluginV2PageSize     = 500
	defaultPluginV2MaxPages = 200
	maxPluginV2MaxPages     = 500
	defaultPluginSchemaPath = "/v2/schema"
	maxPluginSchemaBytes    = 512 * 1024

	maxPluginTenantGuards = 4096
	pluginGuardIdleTTL    = 30 * time.Minute

	pluginSignatureTimestampHeader = "X-Rag-Plugin-Timestamp"
	pluginSignatureHeader          = "X-Rag-Plugin-Signature"
)

// PluginManifest defines one independently loaded external HTTP connector
// plugin (connector-plugin/v1 or connector-plugin/v2). Manifests are loaded
// exclusively from operator-controlled env/directory sources at process startup.
type PluginManifest struct {
	SchemaVersion            string   `json:"schemaVersion"`
	Type                     string   `json:"type"`
	DisplayName              string   `json:"displayName"`
	Description              string   `json:"description,omitempty"`
	Protocol                 string   `json:"protocol,omitempty"` // http (default)
	Endpoint                 string   `json:"endpoint"`
	AuthHeader               string   `json:"authHeader,omitempty"`
	AuthSecretEnv            string   `json:"authSecretEnv,omitempty"`
	SupportedCredentialTypes []string `json:"supportedCredentialTypes,omitempty"`
	SupportsSourceACL        bool     `json:"supportsSourceAcl"`
	TimeoutSeconds           int      `json:"timeoutSeconds,omitempty"`
	// connector-plugin/v2 additive fields:
	RequireTLS       bool   `json:"requireTls,omitempty"`
	SigningSecretEnv string `json:"signingSecretEnv,omitempty"`
	PageSize         int    `json:"pageSize,omitempty"`
	MaxPages         int    `json:"maxPages,omitempty"`
	SchemaEndpoint   string `json:"schemaEndpoint,omitempty"`
}

// HTTPPluginConnector adapts an out-of-process HTTP connector plugin service
// onto the standard datasource.Connector interface. It uses a dedicated plugin
// HTTP client honoring the plugin's configured timeout (up to 120s), optional
// mandatory TLS, optional HMAC-SHA256 request signing, a per-plugin circuit
// breaker (resilience.Guard), and allowing operator-configured internal plugin
// endpoints independently of untrusted tenant Fetcher.allowPrivate while still
// blocking cloud metadata IPs and inheriting per-connector rate limiting and
// response byte caps.
type pluginTenantGuard struct {
	guard    *resilience.Guard
	lastUsed time.Time
}

type HTTPPluginConnector struct {
	schemaVersion  string
	descriptor     ConnectorDescriptor
	endpointURL    *url.URL
	endpointStr    string
	authHeader     string
	authSecret     string
	signingSecret  string
	requireTLS     bool
	pageSize       int
	maxPages       int
	schemaEndpoint string
	allowedCred    map[string]struct{}
	timeout        time.Duration
	clientOnce     sync.Once
	client         *http.Client
	guardMu        sync.RWMutex
	guard          *resilience.Guard
	guardConfig    *resilience.Config
	tenantGuards   map[string]*pluginTenantGuard
}

func defaultPluginResilienceConfig() resilience.Config {
	return resilience.Config{
		FailureThreshold:       5,
		Cooldown:               30 * time.Second,
		MaxConcurrentPerTenant: 4,
		MaxAttempts:            maxRetry,
		BaseBackoff:            200 * time.Millisecond,
	}
}

func newPluginResilienceGuard() *resilience.Guard {
	return resilience.New(defaultPluginResilienceConfig())
}

func newPluginHTTPClient(timeout time.Duration, requireTLS bool) *http.Client {
	if timeout <= 0 {
		timeout = defaultPluginTimeout
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: egress.NewSafeDialContext(egress.DialOptions{
			AllowPrivate: true,
			Dialer:       dialer,
		}),
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
		MaxIdleConns:          10,
		IdleConnTimeout:       60 * time.Second,
	}
	return &http.Client{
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
			if requireTLS && request.URL.Scheme != "https" {
				return fmt.Errorf("%w: https redirect required", errSecurityRejected)
			}
			if origin.Scheme == "https" && request.URL.Scheme != "https" {
				return fmt.Errorf("%w: cross-scheme redirect rejected", errSecurityRejected)
			}
			if request.URL.Scheme != "http" && request.URL.Scheme != "https" {
				return fmt.Errorf("%w: redirect scheme must be http or https", errSecurityRejected)
			}
			if err := checkEgressURL(request.Context(), request.URL.String(), true); err != nil {
				return err
			}
			return nil
		},
	}
}

func (c *HTTPPluginConnector) httpClient() *http.Client {
	c.clientOnce.Do(func() {
		if c.client == nil {
			c.client = newPluginHTTPClient(c.timeout, c.requireTLS)
		}
	})
	return c.client
}

func (c *HTTPPluginConnector) resilienceGuard() *resilience.Guard {
	return c.resilienceGuardFor(context.Background())
}

func (c *HTTPPluginConnector) resilienceGuardFor(ctx context.Context) *resilience.Guard {
	c.guardMu.RLock()
	override := c.guard
	c.guardMu.RUnlock()
	if override != nil {
		return override
	}
	tenantKey, ok := tenantdb.TenantFrom(ctx)
	if !ok || strings.TrimSpace(tenantKey) == "" {
		tenantKey = "_unscoped"
	}
	now := time.Now()
	c.guardMu.Lock()
	defer c.guardMu.Unlock()
	if c.guard != nil {
		return c.guard
	}
	if c.tenantGuards == nil {
		c.tenantGuards = make(map[string]*pluginTenantGuard)
	}
	if entry, exists := c.tenantGuards[tenantKey]; exists && entry != nil && entry.guard != nil {
		entry.lastUsed = now
		return entry.guard
	}
	if len(c.tenantGuards) >= maxPluginTenantGuards {
		c.evictTenantGuardsLocked(now)
	}
	cfg := defaultPluginResilienceConfig()
	if c.guardConfig != nil {
		cfg = *c.guardConfig
	}
	g := resilience.New(cfg)
	c.tenantGuards[tenantKey] = &pluginTenantGuard{guard: g, lastUsed: now}
	return g
}

func (c *HTTPPluginConnector) evictTenantGuardsLocked(now time.Time) {
	cutoff := now.Add(-pluginGuardIdleTTL)
	for k, entry := range c.tenantGuards {
		if entry == nil || entry.lastUsed.Before(cutoff) {
			delete(c.tenantGuards, k)
		}
	}
	for len(c.tenantGuards) >= maxPluginTenantGuards {
		var oldestKey string
		var oldestAt time.Time
		first := true
		for k, entry := range c.tenantGuards {
			if first || entry.lastUsed.Before(oldestAt) {
				oldestKey = k
				oldestAt = entry.lastUsed
				first = false
			}
		}
		if first {
			break
		}
		delete(c.tenantGuards, oldestKey)
	}
}

// SetGuard replaces the circuit breaker guard with a shared explicit override
// (primarily for tests or custom single-guard tuning).
func (c *HTTPPluginConnector) SetGuard(g *resilience.Guard) {
	c.guardMu.Lock()
	c.guard = g
	c.guardMu.Unlock()
}

// SetGuardConfig configures per-tenant circuit breaker / retry settings and
// resets cached tenant guards so subsequent calls use isolated per-tenant
// breakers with cfg.
func (c *HTTPPluginConnector) SetGuardConfig(cfg resilience.Config) {
	copied := cfg
	c.guardMu.Lock()
	c.guard = nil
	c.guardConfig = &copied
	c.tenantGuards = nil
	c.guardMu.Unlock()
}

func (c *HTTPPluginConnector) isV2() bool {
	return c.schemaVersion == pluginSchemaVersionV2
}

// SignPluginRequest computes the connector-plugin/v2 HMAC-SHA256 signature
// header value (`sha256=<hex>`) over:
//
//	timestamp + "\n" + method + "\n" + path + "\n" + sha256(body)
func SignPluginRequest(secret, timestamp, method, reqPath string, body []byte) string {
	bodySum := sha256.Sum256(body)
	canonical := timestamp + "\n" + strings.ToUpper(strings.TrimSpace(method)) + "\n" + reqPath + "\n" + hex.EncodeToString(bodySum[:])
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(canonical))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyPluginSignature validates an X-Rag-Plugin-Signature header value in
// constant time.
func VerifyPluginSignature(secret, timestamp, method, reqPath string, body []byte, signatureHeader string) bool {
	if secret == "" || timestamp == "" || signatureHeader == "" {
		return false
	}
	expected := SignPluginRequest(secret, timestamp, method, reqPath, body)
	return hmac.Equal([]byte(expected), []byte(strings.TrimSpace(signatureHeader)))
}

func (c *HTTPPluginConnector) doPluginRequest(ctx context.Context, fetcher *Fetcher, connectorID, pathSuffix, accept string, payload []byte, requestsPerSecond float64, maxBytes int64) ([]byte, string, error) {
	return c.doPluginHTTP(ctx, fetcher, connectorID, http.MethodPost, pathSuffix, accept, payload, requestsPerSecond, maxBytes)
}

func (c *HTTPPluginConnector) doPluginHTTP(ctx context.Context, fetcher *Fetcher, connectorID, method, pathSuffix, accept string, payload []byte, requestsPerSecond float64, maxBytes int64) ([]byte, string, error) {
	if maxBytes <= 0 {
		maxBytes = 2 * 1024 * 1024
	}
	rawURL := c.endpointStr + pathSuffix
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return nil, "", fmt.Errorf("plugin URL is invalid")
	}
	if c.requireTLS && !strings.EqualFold(parsed.Scheme, "https") {
		return nil, "", fmt.Errorf("plugin request failed: %w: https endpoint is required", errSecurityRejected)
	}
	if err := checkEgressURL(ctx, parsed.String(), true); err != nil {
		return nil, "", fmt.Errorf("plugin request failed: %w", err)
	}
	if err := fetcher.WaitRateLimit(ctx, connectorID, requestsPerSecond); err != nil {
		return nil, "", err
	}
	client := c.httpClient()
	guard := c.resilienceGuardFor(ctx)
	headers := c.pluginHeaders(accept, method == http.MethodPost)
	attemptTimeout := c.timeout
	if attemptTimeout <= 0 {
		attemptTimeout = defaultPluginTimeout
	}

	var (
		respBody        []byte
		respContentType string
		oversized       bool
	)
	callErr := guard.DoWithTimeout(ctx, attemptTimeout, func(callCtx context.Context) error {
		var bodyReader io.Reader
		if len(payload) > 0 {
			bodyReader = bytes.NewReader(payload)
		}
		request, reqErr := http.NewRequestWithContext(callCtx, method, parsed.String(), bodyReader)
		if reqErr != nil {
			return apperror.Invalidf("build plugin request: %v", reqErr)
		}
		request.Header.Set("User-Agent", "rag-platform-connector/1.0")
		for k, v := range headers {
			if strings.TrimSpace(k) != "" {
				request.Header.Set(k, v)
			}
		}
		if c.signingSecret != "" {
			ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
			reqPath := parsed.Path
			if reqPath == "" {
				reqPath = "/"
			}
			request.Header.Set(pluginSignatureTimestampHeader, ts)
			request.Header.Set(pluginSignatureHeader, SignPluginRequest(c.signingSecret, ts, method, reqPath, payload))
		}

		response, doErr := client.Do(request)
		if doErr != nil {
			if errors.Is(doErr, apperror.ErrEgressDenied) {
				return doErr
			}
			if errors.Is(doErr, errSecurityRejected) {
				return fmt.Errorf("%w: %w", apperror.ErrEgressDenied, doErr)
			}
			if callCtx.Err() != nil {
				return callCtx.Err()
			}
			return resilience.Retryable(fmt.Errorf("plugin request failed: %w", doErr))
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
		closeErr := response.Body.Close()
		if readErr != nil {
			return resilience.Retryable(fmt.Errorf("read plugin response: %w", readErr))
		}
		if closeErr != nil {
			return resilience.Retryable(fmt.Errorf("close plugin response: %w", closeErr))
		}
		if int64(len(body)) > maxBytes {
			oversized = true
			return apperror.Invalidf("plugin response exceeds the configured size limit")
		}
		if response.StatusCode == http.StatusOK {
			respBody = body
			respContentType = response.Header.Get("Content-Type")
			return nil
		}
		return resilience.ProviderStatusError(response.StatusCode, "")
	})

	if callErr == nil {
		return respBody, respContentType, nil
	}
	if errors.Is(callErr, resilience.ErrCircuitOpen) {
		return nil, "", &RetryableError{Err: fmt.Errorf("plugin %s circuit breaker open: %w", c.descriptor.Type, callErr)}
	}
	if errors.Is(callErr, errSecurityRejected) || errors.Is(callErr, apperror.ErrEgressDenied) {
		return nil, "", fmt.Errorf("plugin request failed: %w", callErr)
	}
	if oversized {
		return nil, "", fmt.Errorf("plugin response exceeds the configured size limit")
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	var statusErr *resilience.StatusError
	if errors.As(callErr, &statusErr) {
		if statusErr.StatusCode == http.StatusTooManyRequests || statusErr.StatusCode >= 500 {
			return nil, "", &RetryableError{Err: fmt.Errorf("plugin returned HTTP %d", statusErr.StatusCode)}
		}
		return nil, "", fmt.Errorf("plugin returned HTTP %d", statusErr.StatusCode)
	}
	if _, isVal := apperror.AsValidation(callErr); isVal {
		return nil, "", callErr
	}
	return nil, "", &RetryableError{Err: callErr}
}

func (c *HTTPPluginConnector) Type() string { return c.descriptor.Type }

func (c *HTTPPluginConnector) NormalizeConfig(input ConnectorConfig, maxItemsPerRun int) (ConnectorConfig, error) {
	common, err := normalizeCommonConfig(input, maxItemsPerRun)
	if err != nil {
		return ConnectorConfig{}, err
	}
	var pluginCfg map[string]any
	if len(input.PluginConfig) > 0 {
		raw, err := json.Marshal(input.PluginConfig)
		if err != nil {
			return ConnectorConfig{}, apperror.Invalidf("pluginConfig must be a valid JSON object")
		}
		if len(raw) > maxPluginConfigBytes {
			return ConnectorConfig{}, apperror.Invalidf("pluginConfig exceeds %d bytes", maxPluginConfigBytes)
		}
		pluginCfg = input.PluginConfig
	}
	return ConnectorConfig{
		RequestsPerSecond: common.requestsPerSecond,
		MaxItemsPerRun:    common.maxItemsPerRun,
		ACLMode:           common.aclMode,
		ACLMapping:        common.aclMapping,
		TargetFolderID:    common.targetFolderID,
		TargetTagNames:    common.targetTagNames,
		PluginConfig:      pluginCfg,
	}, nil
}

func (c *HTTPPluginConnector) ValidateCredential(credential *Credentials) error {
	credType := CredNone
	if credential != nil && strings.TrimSpace(credential.Type) != "" {
		credType = strings.ToLower(strings.TrimSpace(credential.Type))
	}
	if _, ok := c.allowedCred[credType]; !ok {
		return apperror.Invalidf("%s plugin does not support credential type %q", c.descriptor.Type, credType)
	}
	if credType == CredHeader && credential != nil {
		return validateHeaderName(credential.HeaderName)
	}
	return nil
}

type pluginRequestEnvelope struct {
	ConnectorID string         `json:"connectorId"`
	Config      map[string]any `json:"config,omitempty"`
	Credential  *Credentials   `json:"credential,omitempty"`
	MaxItems    int            `json:"maxItems,omitempty"`
	Item        *ManifestItem  `json:"item,omitempty"`
}

type pluginV2ManifestRequest struct {
	ConnectorID string         `json:"connectorId"`
	Config      map[string]any `json:"config,omitempty"`
	Credential  *Credentials   `json:"credential,omitempty"`
	MaxItems    int            `json:"maxItems,omitempty"`
	Cursor      string         `json:"cursor,omitempty"`
	PageSize    int            `json:"pageSize,omitempty"`
	Since       string         `json:"since,omitempty"`
}

type pluginV2ManifestResponse struct {
	Items              []ManifestItem `json:"items"`
	DeletedExternalIDs []string       `json:"deletedExternalIds,omitempty"`
	DefaultACL         *SourceACL     `json:"defaultAcl,omitempty"`
	HasMore            bool           `json:"hasMore"`
	NextCursor         string         `json:"nextCursor,omitempty"`
	Truncated          bool           `json:"truncated,omitempty"`
	SyncMode           string         `json:"syncMode,omitempty"`
}

func (c *HTTPPluginConnector) pluginHeaders(accept string, includeContentType bool) map[string]string {
	headers := map[string]string{
		"Accept": accept,
	}
	if includeContentType {
		headers["Content-Type"] = "application/json"
	}
	if c.authHeader != "" && c.authSecret != "" {
		headers[c.authHeader] = c.authSecret
	}
	return headers
}

func (c *HTTPPluginConnector) pluginContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.timeout > 0 {
		return context.WithTimeout(ctx, c.timeout)
	}
	return context.WithTimeout(ctx, defaultPluginTimeout)
}

// FetchSchema fetches the optional connector-plugin/v2 JSON config schema from
// SchemaEndpoint (default "/v2/schema") so operators and UIs can validate
// pluginConfig payloads against plugin-declared requirements.
func (c *HTTPPluginConnector) FetchSchema(ctx context.Context) (map[string]any, error) {
	schemaPath := strings.TrimSpace(c.schemaEndpoint)
	if schemaPath == "" {
		if !c.isV2() {
			return nil, fmt.Errorf("plugin %s does not declare a schema endpoint", c.descriptor.Type)
		}
		schemaPath = defaultPluginSchemaPath
	}
	body, _, err := c.doPluginHTTP(
		ctx, nil, c.descriptor.Type, http.MethodGet, schemaPath, "application/json",
		nil, 0, maxPluginSchemaBytes,
	)
	if err != nil {
		return nil, fmt.Errorf("plugin %s fetch schema: %w", c.descriptor.Type, err)
	}
	var schema map[string]any
	if err := json.Unmarshal(body, &schema); err != nil {
		return nil, fmt.Errorf("plugin %s decode schema: %w", c.descriptor.Type, err)
	}
	if schema == nil {
		return nil, fmt.Errorf("plugin %s schema response must be a JSON object", c.descriptor.Type)
	}
	return schema, nil
}

func (c *HTTPPluginConnector) TestConnection(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (TestResult, error) {
	started := time.Now()
	payload, err := json.Marshal(pluginRequestEnvelope{
		ConnectorID: connectorID,
		Config:      config.PluginConfig,
		Credential:  credential,
		MaxItems:    config.MaxItemsPerRun,
	})
	if err != nil {
		return TestResult{}, fmt.Errorf("encode plugin test request: %w", err)
	}
	maxBytes := int64(2 * 1024 * 1024)
	if fetcher != nil && fetcher.MaxManifestBytes() > 0 {
		maxBytes = fetcher.MaxManifestBytes()
	}
	testPath := "/v1/test"
	if c.isV2() {
		testPath = "/v2/test"
	}
	body, _, err := c.doPluginRequest(
		ctx, fetcher, connectorID, testPath, "application/json",
		payload, config.RequestsPerSecond, maxBytes,
	)
	checkedAt := time.Now().UTC()
	if err != nil {
		return TestResult{OK: false, Message: err.Error(), LatencyMS: time.Since(started).Milliseconds(), CheckedAt: checkedAt}, nil
	}
	var resp struct {
		OK          bool   `json:"ok"`
		Message     string `json:"message"`
		SampleCount int    `json:"sampleCount"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return TestResult{OK: false, Message: "plugin returned invalid JSON test response", LatencyMS: time.Since(started).Milliseconds(), CheckedAt: checkedAt}, nil
	}
	if resp.Message == "" {
		if resp.OK {
			resp.Message = fmt.Sprintf("plugin reachable (%d items)", resp.SampleCount)
		} else {
			resp.Message = "plugin reported unhealthy connection"
		}
	}
	return TestResult{
		OK:          resp.OK,
		Message:     truncate(resp.Message, 500),
		SampleCount: resp.SampleCount,
		LatencyMS:   time.Since(started).Milliseconds(),
		CheckedAt:   checkedAt,
	}, nil
}

func (c *HTTPPluginConnector) FetchManifest(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (Manifest, string, error) {
	if c.isV2() {
		return c.fetchManifestV2(ctx, fetcher, connectorID, config, credential)
	}
	return c.fetchManifestV1(ctx, fetcher, connectorID, config, credential)
}

func (c *HTTPPluginConnector) fetchManifestV1(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (Manifest, string, error) {
	payload, err := json.Marshal(pluginRequestEnvelope{
		ConnectorID: connectorID,
		Config:      config.PluginConfig,
		Credential:  credential,
		MaxItems:    config.MaxItemsPerRun,
	})
	if err != nil {
		return Manifest{}, "", fmt.Errorf("encode plugin manifest request: %w", err)
	}
	maxBytes := int64(2 * 1024 * 1024)
	if fetcher != nil && fetcher.MaxManifestBytes() > 0 {
		maxBytes = fetcher.MaxManifestBytes()
	}
	body, _, err := c.doPluginRequest(
		ctx, fetcher, connectorID, "/v1/manifest", "application/json",
		payload, config.RequestsPerSecond, maxBytes,
	)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("plugin %s fetch manifest: %w", c.descriptor.Type, err)
	}
	var manifest Manifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return Manifest{}, "", fmt.Errorf("plugin %s decode manifest: %w", c.descriptor.Type, err)
	}
	if len(manifest.Items) > maxManifestItem {
		return Manifest{}, "", fmt.Errorf("plugin %s manifest contains more than %d items", c.descriptor.Type, maxManifestItem)
	}
	manifest.DefaultACL = normalizeSourceACL(manifest.DefaultACL)
	manifest.SyncMode = strings.ToLower(strings.TrimSpace(manifest.SyncMode))
	seen := make(map[string]struct{}, len(manifest.Items))
	for i := range manifest.Items {
		item := &manifest.Items[i]
		if err := c.normalizePluginManifestItem(item, i); err != nil {
			return Manifest{}, "", err
		}
		if _, dup := seen[item.ExternalID]; dup {
			return Manifest{}, "", fmt.Errorf("plugin %s manifest contains duplicate item id %q", c.descriptor.Type, item.ExternalID)
		}
		seen[item.ExternalID] = struct{}{}
	}
	return manifest, pluginManifestHash(manifest), nil
}

func (c *HTTPPluginConnector) fetchManifestV2(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (Manifest, string, error) {
	maxBytes := int64(2 * 1024 * 1024)
	if fetcher != nil && fetcher.MaxManifestBytes() > 0 {
		maxBytes = fetcher.MaxManifestBytes()
	}
	pageSize := c.pageSize
	if pageSize <= 0 {
		pageSize = defaultPluginV2PageSize
	}
	if pageSize > maxPluginV2PageSize {
		pageSize = maxPluginV2PageSize
	}
	maxPages := c.maxPages
	if maxPages <= 0 {
		maxPages = defaultPluginV2MaxPages
	}
	if maxPages > maxPluginV2MaxPages {
		maxPages = maxPluginV2MaxPages
	}
	itemCap := maxManifestItem
	if config.MaxItemsPerRun > 0 && config.MaxItemsPerRun < itemCap {
		itemCap = config.MaxItemsPerRun
	}

	cursor := stringFromConfigMap(config.PluginConfig, "cursor")
	since := stringFromConfigMap(config.PluginConfig, "since")

	items := make([]ManifestItem, 0, min(itemCap, pageSize))
	seenItemIdx := make(map[string]int, min(itemCap, pageSize))
	deletedIDs := make([]string, 0)
	seenDeleted := make(map[string]struct{})
	seenCursors := make(map[string]struct{}, 16)
	if cursor != "" {
		seenCursors[cursor] = struct{}{}
	}

	var defaultACL *SourceACL
	truncated := false
	lastNextCursor := ""
	syncMode := ""
	effectivePageSize := min(pageSize, itemCap)

	for page := 0; page < maxPages; page++ {
		payload, err := json.Marshal(pluginV2ManifestRequest{
			ConnectorID: connectorID,
			Config:      config.PluginConfig,
			Credential:  credential,
			MaxItems:    config.MaxItemsPerRun,
			Cursor:      cursor,
			PageSize:    effectivePageSize,
			Since:       since,
		})
		if err != nil {
			return Manifest{}, "", fmt.Errorf("encode plugin v2 manifest request: %w", err)
		}
		body, _, err := c.doPluginRequest(
			ctx, fetcher, connectorID, "/v2/manifest", "application/json",
			payload, config.RequestsPerSecond, maxBytes,
		)
		if err != nil {
			return Manifest{}, "", fmt.Errorf("plugin %s fetch v2 manifest page %d: %w", c.descriptor.Type, page+1, err)
		}

		var resp pluginV2ManifestResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return Manifest{}, "", fmt.Errorf("plugin %s decode v2 manifest page %d: %w", c.descriptor.Type, page+1, err)
		}
		if defaultACL == nil && resp.DefaultACL != nil {
			defaultACL = normalizeSourceACL(resp.DefaultACL)
		}
		if resp.Truncated {
			truncated = true
		}
		if mode := strings.ToLower(strings.TrimSpace(resp.SyncMode)); mode != "" {
			if mode == SyncModeIncremental || syncMode == "" {
				syncMode = mode
			}
		}

		hitItemCap := false
		for i := range resp.Items {
			item := resp.Items[i]
			if err := c.normalizePluginManifestItem(&item, i); err != nil {
				return Manifest{}, "", err
			}
			if existingIdx, dup := seenItemIdx[item.ExternalID]; dup {
				items[existingIdx] = item
				continue
			}
			if len(items) >= itemCap {
				truncated = true
				hitItemCap = true
				break
			}
			seenItemIdx[item.ExternalID] = len(items)
			items = append(items, item)
		}

		for _, rawDel := range resp.DeletedExternalIDs {
			delID := strings.TrimSpace(rawDel)
			if delID == "" {
				continue
			}
			if len(delID) > 512 {
				return Manifest{}, "", fmt.Errorf("plugin %s deletedExternalId exceeds 512 characters", c.descriptor.Type)
			}
			if _, dup := seenDeleted[delID]; !dup {
				if len(deletedIDs) >= maxManifestItem {
					return Manifest{}, "", fmt.Errorf("plugin %s manifest exceeds maximum %d deletedExternalIds", c.descriptor.Type, maxManifestItem)
				}
				seenDeleted[delID] = struct{}{}
				deletedIDs = append(deletedIDs, delID)
			}
			if idx, ok := seenItemIdx[delID]; ok {
				items[idx].Deleted = true
			}
		}

		nextCursor := strings.TrimSpace(resp.NextCursor)
		if hitItemCap {
			// If page 0 itself exceeds itemCap, retaining cursor would restart
			// on the exact same page forever with zero forward progress. Fail
			// clearly so the operator can raise maxItemsPerRun or lower pageSize.
			if page == 0 {
				return Manifest{}, "", fmt.Errorf("plugin %s v2 manifest page 1 exceeded maxItemsPerRun (%d); increase maxItemsPerRun or reduce plugin pageSize", c.descriptor.Type, itemCap)
			}
			// Retain the cursor of the partially consumed later page rather
			// than advancing to nextCursor so resuming does not skip dropped
			// items from this page while still making forward progress.
			lastNextCursor = cursor
			break
		}
		lastNextCursor = nextCursor

		if !resp.HasMore || nextCursor == "" {
			if resp.HasMore && nextCursor == "" {
				truncated = true
			}
			break
		}
		if _, loop := seenCursors[nextCursor]; loop {
			return Manifest{}, "", fmt.Errorf("plugin %s v2 pagination cursor loop detected", c.descriptor.Type)
		}
		seenCursors[nextCursor] = struct{}{}
		cursor = nextCursor

		if page+1 == maxPages {
			truncated = true
		}
	}

	manifest := Manifest{
		Items:              items,
		DeletedExternalIDs: deletedIDs,
		DefaultACL:         defaultACL,
		Truncated:          truncated,
		NextCursor:         lastNextCursor,
		SyncMode:           syncMode,
	}
	return manifest, pluginManifestHash(manifest), nil
}

func (c *HTTPPluginConnector) normalizePluginManifestItem(item *ManifestItem, index int) error {
	item.ExternalID = strings.TrimSpace(item.ExternalID)
	if item.ExternalID == "" {
		return fmt.Errorf("plugin %s manifest item %d has no id", c.descriptor.Type, index)
	}
	if len(item.ExternalID) > 512 {
		return fmt.Errorf("plugin %s manifest item id exceeds 512 characters", c.descriptor.Type)
	}
	item.URL = strings.TrimSpace(item.URL)
	item.Version = strings.TrimSpace(item.Version)
	if len(item.Version) > 255 {
		return fmt.Errorf("plugin %s manifest item %q version exceeds 255 characters", c.descriptor.Type, item.ExternalID)
	}
	item.SHA256 = strings.ToLower(strings.TrimSpace(item.SHA256))
	if item.SHA256 != "" && !isHexDigest(item.SHA256) {
		return fmt.Errorf("plugin %s manifest item %q has an invalid sha256", c.descriptor.Type, item.ExternalID)
	}
	if len(item.Path) > 1024 {
		return fmt.Errorf("plugin %s manifest item %q path exceeds 1024 characters", c.descriptor.Type, item.ExternalID)
	}
	item.ACL = normalizeSourceACL(item.ACL)
	return nil
}

func stringFromConfigMap(cfg map[string]any, key string) string {
	if len(cfg) == 0 {
		return ""
	}
	raw, ok := cfg[key]
	if !ok || raw == nil {
		return ""
	}
	s, ok := raw.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func (c *HTTPPluginConnector) FetchFile(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, item ManifestItem, credential *Credentials) (RemoteFile, error) {
	itemCopy := item
	payload, err := json.Marshal(pluginRequestEnvelope{
		ConnectorID: connectorID,
		Config:      config.PluginConfig,
		Credential:  credential,
		Item:        &itemCopy,
	})
	if err != nil {
		return RemoteFile{}, fmt.Errorf("encode plugin fetch request: %w", err)
	}
	maxBytes := int64(100 * 1024 * 1024)
	if fetcher != nil && fetcher.MaxFileBytes() > 0 {
		maxBytes = fetcher.MaxFileBytes()
	}
	fetchPath := "/v1/fetch"
	if c.isV2() {
		fetchPath = "/v2/fetch"
	}
	body, contentType, err := c.doPluginRequest(
		ctx, fetcher, connectorID, fetchPath, "*/*",
		payload, config.RequestsPerSecond, maxBytes,
	)
	if err != nil {
		return RemoteFile{}, fmt.Errorf("plugin %s fetch item %q: %w", c.descriptor.Type, item.ExternalID, err)
	}
	digest := sha256.Sum256(body)
	contentHash := hex.EncodeToString(digest[:])
	if item.SHA256 != "" && contentHash != item.SHA256 {
		return RemoteFile{}, fmt.Errorf("plugin %s item %q checksum mismatch", c.descriptor.Type, item.ExternalID)
	}
	return RemoteFile{Content: body, ContentHash: contentHash, ContentType: contentType}, nil
}

func pluginManifestHash(manifest Manifest) string {
	lines := make([]string, 0, len(manifest.Items)+len(manifest.DeletedExternalIDs)+1)
	if d := sourceACLCanonicalDigest(manifest.DefaultACL); d != "" {
		lines = append(lines, "default_acl="+d)
	}
	for _, item := range manifest.Items {
		lines = append(lines, fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%t\x00%s",
			item.ExternalID, item.URL, item.Path, item.Version, item.SHA256, item.Deleted, sourceACLCanonicalDigest(item.ACL)))
	}
	for _, delID := range manifest.DeletedExternalIDs {
		lines = append(lines, "deleted="+delID)
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}
