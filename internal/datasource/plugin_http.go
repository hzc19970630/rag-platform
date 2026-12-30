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
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
)

const (
	pluginSchemaVersionV1 = "connector-plugin/v1"
	maxPluginConfigBytes  = 16 * 1024
	defaultPluginTimeout  = 30 * time.Second
	maxPluginTimeoutSec   = 120
)

// PluginManifest defines one independently loaded external HTTP connector
// plugin (connector-plugin/v1). Manifests are loaded exclusively from
// operator-controlled env/directory sources at process startup.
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
}

// HTTPPluginConnector adapts an out-of-process HTTP connector plugin service
// onto the standard datasource.Connector interface. It uses a dedicated plugin
// HTTP client honoring the plugin's configured timeout (up to 120s) and
// allowing operator-configured internal plugin endpoints independently of
// untrusted tenant Fetcher.allowPrivate while still blocking cloud metadata IPs
// and inheriting per-connector rate limiting and response byte caps.
type HTTPPluginConnector struct {
	descriptor  ConnectorDescriptor
	endpointURL *url.URL
	endpointStr string
	authHeader  string
	authSecret  string
	allowedCred map[string]struct{}
	timeout     time.Duration
	clientOnce  sync.Once
	client      *http.Client
}

func newPluginHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultPluginTimeout
	}
	guard := &ssrfGuard{allowPrivate: true}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           guard.dialContext(dialer),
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
			if origin.Scheme == "https" && request.URL.Scheme != "https" {
				return fmt.Errorf("%w: cross-scheme redirect rejected", errSecurityRejected)
			}
			if request.URL.Scheme != "http" && request.URL.Scheme != "https" {
				return fmt.Errorf("%w: redirect scheme must be http or https", errSecurityRejected)
			}
			return nil
		},
	}
}

func (c *HTTPPluginConnector) httpClient() *http.Client {
	c.clientOnce.Do(func() {
		if c.client == nil {
			c.client = newPluginHTTPClient(c.timeout)
		}
	})
	return c.client
}

func (c *HTTPPluginConnector) doPluginRequest(ctx context.Context, fetcher *Fetcher, connectorID, pathSuffix, accept string, payload []byte, requestsPerSecond float64, maxBytes int64) ([]byte, string, error) {
	if maxBytes <= 0 {
		maxBytes = 2 * 1024 * 1024
	}
	rawURL := c.endpointStr + pathSuffix
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return nil, "", fmt.Errorf("plugin URL is invalid")
	}
	client := c.httpClient()
	headers := c.pluginHeaders(accept)
	var lastErr error
	for attempt := 0; attempt < maxRetry; attempt++ {
		if err := fetcher.WaitRateLimit(ctx, connectorID, requestsPerSecond); err != nil {
			return nil, "", err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, parsed.String(), bytes.NewReader(payload))
		if err != nil {
			return nil, "", fmt.Errorf("build plugin request: %w", err)
		}
		request.Header.Set("User-Agent", "rag-platform-connector/1.0")
		for k, v := range headers {
			if strings.TrimSpace(k) != "" {
				request.Header.Set(k, v)
			}
		}
		response, err := client.Do(request)
		if err != nil {
			if errors.Is(err, errSecurityRejected) {
				return nil, "", fmt.Errorf("plugin request failed: %w", err)
			}
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			lastErr = fmt.Errorf("plugin request failed: %w", err)
			if attempt+1 < maxRetry {
				if err := sleepContext(ctx, retryDelay(attempt, "")); err != nil {
					return nil, "", err
				}
				continue
			}
			break
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
		closeErr := response.Body.Close()
		if readErr != nil {
			return nil, "", &RetryableError{Err: fmt.Errorf("read plugin response: %w", readErr)}
		}
		if closeErr != nil {
			return nil, "", &RetryableError{Err: fmt.Errorf("close plugin response: %w", closeErr)}
		}
		if int64(len(body)) > maxBytes {
			return nil, "", fmt.Errorf("plugin response exceeds the configured size limit")
		}
		if response.StatusCode == http.StatusOK {
			return body, response.Header.Get("Content-Type"), nil
		}
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 {
			lastErr = fmt.Errorf("plugin returned HTTP %d", response.StatusCode)
			if attempt+1 < maxRetry {
				if err := sleepContext(ctx, retryDelay(attempt, response.Header.Get("Retry-After"))); err != nil {
					return nil, "", err
				}
				continue
			}
			break
		}
		return nil, "", fmt.Errorf("plugin returned HTTP %d", response.StatusCode)
	}
	return nil, "", &RetryableError{Err: lastErr}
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

func (c *HTTPPluginConnector) pluginHeaders(accept string) map[string]string {
	headers := map[string]string{
		"Content-Type": "application/json",
		"Accept":       accept,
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

func (c *HTTPPluginConnector) TestConnection(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (TestResult, error) {
	started := time.Now()
	reqCtx, cancel := c.pluginContext(ctx)
	defer cancel()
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
	body, _, err := c.doPluginRequest(
		reqCtx, fetcher, connectorID, "/v1/test", "application/json",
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
	reqCtx, cancel := c.pluginContext(ctx)
	defer cancel()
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
		reqCtx, fetcher, connectorID, "/v1/manifest", "application/json",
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
	seen := make(map[string]struct{}, len(manifest.Items))
	for i := range manifest.Items {
		item := &manifest.Items[i]
		item.ExternalID = strings.TrimSpace(item.ExternalID)
		if item.ExternalID == "" {
			return Manifest{}, "", fmt.Errorf("plugin %s manifest item %d has no id", c.descriptor.Type, i)
		}
		if len(item.ExternalID) > 512 {
			return Manifest{}, "", fmt.Errorf("plugin %s manifest item id exceeds 512 characters", c.descriptor.Type)
		}
		if _, dup := seen[item.ExternalID]; dup {
			return Manifest{}, "", fmt.Errorf("plugin %s manifest contains duplicate item id %q", c.descriptor.Type, item.ExternalID)
		}
		seen[item.ExternalID] = struct{}{}
		item.URL = strings.TrimSpace(item.URL)
		item.Version = strings.TrimSpace(item.Version)
		if len(item.Version) > 255 {
			return Manifest{}, "", fmt.Errorf("plugin %s manifest item %q version exceeds 255 characters", c.descriptor.Type, item.ExternalID)
		}
		item.SHA256 = strings.ToLower(strings.TrimSpace(item.SHA256))
		if item.SHA256 != "" && !isHexDigest(item.SHA256) {
			return Manifest{}, "", fmt.Errorf("plugin %s manifest item %q has an invalid sha256", c.descriptor.Type, item.ExternalID)
		}
		if len(item.Path) > 1024 {
			return Manifest{}, "", fmt.Errorf("plugin %s manifest item %q path exceeds 1024 characters", c.descriptor.Type, item.ExternalID)
		}
		item.ACL = normalizeSourceACL(item.ACL)
	}
	return manifest, pluginManifestHash(manifest), nil
}

func (c *HTTPPluginConnector) FetchFile(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, item ManifestItem, credential *Credentials) (RemoteFile, error) {
	reqCtx, cancel := c.pluginContext(ctx)
	defer cancel()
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
	body, contentType, err := c.doPluginRequest(
		reqCtx, fetcher, connectorID, "/v1/fetch", "*/*",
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
	lines := make([]string, 0, len(manifest.Items)+1)
	if d := sourceACLCanonicalDigest(manifest.DefaultACL); d != "" {
		lines = append(lines, "default_acl="+d)
	}
	for _, item := range manifest.Items {
		lines = append(lines, fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%t\x00%s",
			item.ExternalID, item.URL, item.Path, item.Version, item.SHA256, item.Deleted, sourceACLCanonicalDigest(item.ACL)))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}
