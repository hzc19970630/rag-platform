package datasource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/formats"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var (
	s3MaxScannedMultiplier = 20
	s3MinMaxScanned        = 50000
	newMinioClient         = minio.New
)

type s3ClientCache struct {
	mu     sync.Mutex
	key    string
	client *minio.Client
}

func newS3ClientCache() *s3ClientCache {
	return &s3ClientCache{}
}

func s3ClientCacheKey(cfg *S3ConnectorConfig, fetcher *Fetcher, credential *Credentials) string {
	h := sha256.New()
	if fetcher != nil && fetcher.Transport() != nil {
		_, _ = fmt.Fprintf(h, "%p\x00", fetcher.Transport())
	} else {
		_, _ = fmt.Fprint(h, "nil\x00")
	}
	_, _ = fmt.Fprintf(h, "%s\x00%s\x00%t\x00%t\x00", cfg.Endpoint, cfg.Region, cfg.UseTLS, cfg.ForcePathStyle)
	if credential != nil && credential.Type == CredS3Static {
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s", credential.Type, credential.AccessKey, credential.SecretKey, credential.SessionToken)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// S3ConnectorConfig configures an S3-compatible bucket connector (MinIO, Ceph,
// Aliyun OSS, Huawei OBS, AWS S3, or in-house financial object archive).
type S3ConnectorConfig struct {
	Endpoint             string   `json:"endpoint"`
	Bucket               string   `json:"bucket"`
	Prefix               string   `json:"prefix,omitempty"`
	Region               string   `json:"region,omitempty"`
	UseTLS               bool     `json:"useTls"`
	ForcePathStyle       bool     `json:"forcePathStyle"`
	IncludeExtensions    []string `json:"includeExtensions,omitempty"`
	ExcludePrefixes      []string `json:"excludePrefixes,omitempty"`
	SkipUnsupportedFiles *bool    `json:"skipUnsupportedFiles,omitempty"`
}

func (c *S3ConnectorConfig) skipUnsupported() bool {
	if c == nil || c.SkipUnsupportedFiles == nil {
		return true
	}
	return *c.SkipUnsupportedFiles
}

// S3Connector incrementally syncs documents from an S3-compatible bucket in
// single-pass O(n) streaming ListObjects order behind Fetcher's SSRF transport.
type S3Connector struct {
	clients *s3ClientCache
}

func (S3Connector) Type() string { return TypeS3 }

func (S3Connector) NormalizeConfig(input ConnectorConfig, maxItemsPerRun int) (ConnectorConfig, error) {
	if input.S3 == nil {
		return ConnectorConfig{}, apperror.Invalidf("s3 configuration is required for s3 connector")
	}
	common, err := normalizeCommonConfig(input, maxItemsPerRun)
	if err != nil {
		return ConnectorConfig{}, err
	}
	endpoint := strings.TrimSpace(input.S3.Endpoint)
	if endpoint == "" {
		return ConnectorConfig{}, apperror.Invalidf("s3.endpoint is required")
	}
	useTLS := input.S3.UseTLS
	if strings.Contains(endpoint, "://") {
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
			return ConnectorConfig{}, apperror.Invalidf("s3.endpoint must be host[:port] or http(s)://host[:port]")
		}
		switch strings.ToLower(parsed.Scheme) {
		case "https":
			useTLS = true
		case "http":
			useTLS = false
		default:
			return ConnectorConfig{}, apperror.Invalidf("s3.endpoint scheme must be http or https")
		}
		endpoint = parsed.Host
	} else {
		if strings.ContainsAny(endpoint, "/\\?#@ ") {
			return ConnectorConfig{}, apperror.Invalidf("s3.endpoint must be host or host:port without path or userinfo")
		}
		parsed, err := url.Parse("http://" + endpoint)
		if err != nil || parsed.Host == "" || parsed.User != nil {
			return ConnectorConfig{}, apperror.Invalidf("s3.endpoint is invalid")
		}
	}
	bucket := strings.TrimSpace(input.S3.Bucket)
	if bucket == "" || len(bucket) > 255 || strings.ContainsAny(bucket, "/\\ ") {
		return ConnectorConfig{}, apperror.Invalidf("s3.bucket is required and must be a valid bucket name")
	}
	prefix := strings.TrimPrefix(strings.TrimSpace(input.S3.Prefix), "/")
	if len(prefix) > 512 {
		return ConnectorConfig{}, apperror.Invalidf("s3.prefix must be at most 512 characters")
	}
	region := strings.TrimSpace(input.S3.Region)
	if region == "" {
		region = "us-east-1"
	}
	includeExt := normalizeExtensions(input.S3.IncludeExtensions)
	excludePrefixes := normalizePrefixes(input.S3.ExcludePrefixes)
	skipUnsupported := true
	if input.S3.SkipUnsupportedFiles != nil {
		skipUnsupported = *input.S3.SkipUnsupportedFiles
	}
	return ConnectorConfig{
		RequestsPerSecond: common.requestsPerSecond,
		MaxItemsPerRun:    common.maxItemsPerRun,
		ACLMode:           common.aclMode,
		ACLMapping:        common.aclMapping,
		TargetFolderID:    common.targetFolderID,
		TargetTagNames:    common.targetTagNames,
		S3: &S3ConnectorConfig{
			Endpoint:             endpoint,
			Bucket:               bucket,
			Prefix:               prefix,
			Region:               region,
			UseTLS:               useTLS,
			ForcePathStyle:       input.S3.ForcePathStyle,
			IncludeExtensions:    includeExt,
			ExcludePrefixes:      excludePrefixes,
			SkipUnsupportedFiles: &skipUnsupported,
		},
	}, nil
}

func (S3Connector) ValidateCredential(credential *Credentials) error {
	if credential == nil || credential.Type == "" || credential.Type == CredNone {
		return nil
	}
	if credential.Type != CredS3Static {
		return apperror.Invalidf("s3 connector only supports none or s3_static credentials")
	}
	if strings.TrimSpace(credential.AccessKey) == "" || strings.TrimSpace(credential.SecretKey) == "" {
		return apperror.Invalidf("s3_static credential accessKey and secretKey are required")
	}
	return nil
}

func (c S3Connector) newClient(cfg *S3ConnectorConfig, fetcher *Fetcher, credential *Credentials) (*minio.Client, error) {
	if cfg == nil {
		return nil, apperror.Invalidf("s3 configuration is required")
	}
	var cacheKey string
	if c.clients != nil {
		cacheKey = s3ClientCacheKey(cfg, fetcher, credential)
		c.clients.mu.Lock()
		if c.clients.client != nil && c.clients.key == cacheKey {
			client := c.clients.client
			c.clients.mu.Unlock()
			return client, nil
		}
		c.clients.mu.Unlock()
	}
	opts := &minio.Options{
		Secure: cfg.UseTLS,
		Region: cfg.Region,
	}
	if cfg.ForcePathStyle {
		opts.BucketLookup = minio.BucketLookupPath
	}
	if credential != nil && credential.Type == CredS3Static {
		opts.Creds = credentials.NewStaticV4(credential.AccessKey, credential.SecretKey, credential.SessionToken)
	}
	if fetcher != nil && fetcher.Transport() != nil {
		opts.Transport = fetcher.Transport()
	}
	client, err := newMinioClient(cfg.Endpoint, opts)
	if err != nil {
		return nil, fmt.Errorf("create s3 connector client: %w", err)
	}
	if c.clients != nil {
		c.clients.mu.Lock()
		c.clients.key = cacheKey
		c.clients.client = client
		c.clients.mu.Unlock()
	}
	return client, nil
}

func (c S3Connector) FetchManifest(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (Manifest, string, error) {
	if config.S3 == nil {
		return Manifest{}, "", apperror.Invalidf("s3 configuration is required")
	}
	client, err := c.newClient(config.S3, fetcher, credential)
	if err != nil {
		return Manifest{}, "", err
	}
	if err := fetcher.WaitRateLimit(ctx, connectorID, config.RequestsPerSecond); err != nil {
		return Manifest{}, "", err
	}

	extFilter := extensionSet(config.S3.IncludeExtensions)
	skipUnsupported := config.S3.skipUnsupported()
	reg := formats.Default()
	maxCap := config.MaxItemsPerRun
	if maxCap <= 0 {
		maxCap = defaultMaxItemsPerRun
	}

	listCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	maxScanned := maxCap * s3MaxScannedMultiplier
	if maxScanned < s3MinMaxScanned {
		maxScanned = s3MinMaxScanned
	}
	scanned := 0
	truncated := false
	items := make([]ManifestItem, 0, min(maxCap, 128))
	for obj := range client.ListObjects(listCtx, config.S3.Bucket, minio.ListObjectsOptions{
		Prefix:    config.S3.Prefix,
		Recursive: true,
	}) {
		if obj.Err != nil {
			return Manifest{}, "", classifyS3Error("list s3 objects", obj.Err)
		}
		scanned++
		if scanned > maxScanned {
			truncated = true
			cancel()
			break
		}
		key := obj.Key
		if key == "" || strings.HasSuffix(key, "/") || obj.Size == 0 {
			continue
		}
		if matchesAnyPrefix(key, config.S3.ExcludePrefixes) {
			continue
		}
		base := path.Base(key)
		if len(extFilter) > 0 {
			if _, ok := extFilter[strings.ToLower(path.Ext(base))]; !ok {
				continue
			}
		}
		if skipUnsupported && !reg.ExtensionSupported(base) {
			continue
		}
		if len(items) >= maxCap {
			// Append one sentinel item so worker reports clear limit exceeded.
			items = append(items, ManifestItem{ExternalID: key, Path: key})
			cancel()
			break
		}
		etag := strings.Trim(strings.TrimSpace(obj.ETag), `"`)
		version := fmt.Sprintf("%s:%d", etag, obj.LastModified.UTC().UnixNano())
		if len(version) > 255 {
			version = version[:255]
		}
		items = append(items, ManifestItem{
			ExternalID: key,
			Path:       key,
			Version:    version,
		})
	}
	manifest := Manifest{Items: items, Truncated: truncated}
	return manifest, manifestHash(manifest), nil
}

func (c S3Connector) FetchFile(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, item ManifestItem, credential *Credentials) (RemoteFile, error) {
	if config.S3 == nil {
		return RemoteFile{}, apperror.Invalidf("s3 configuration is required")
	}
	client, err := c.newClient(config.S3, fetcher, credential)
	if err != nil {
		return RemoteFile{}, err
	}
	if err := fetcher.WaitRateLimit(ctx, connectorID, config.RequestsPerSecond); err != nil {
		return RemoteFile{}, err
	}
	maxBytes := int64(100 * 1024 * 1024)
	if fetcher != nil && fetcher.MaxFileBytes() > 0 {
		maxBytes = fetcher.MaxFileBytes()
	}
	obj, err := client.GetObject(ctx, config.S3.Bucket, item.ExternalID, minio.GetObjectOptions{})
	if err != nil {
		return RemoteFile{}, classifyS3Error("get s3 object", err)
	}
	defer obj.Close()

	body, err := io.ReadAll(io.LimitReader(obj, maxBytes+1))
	if err != nil {
		return RemoteFile{}, classifyS3Error("read s3 object", err)
	}
	if int64(len(body)) > maxBytes {
		return RemoteFile{}, fmt.Errorf("s3 object %q exceeds maximum file size", item.ExternalID)
	}
	digest := sha256.Sum256(body)
	return RemoteFile{
		Content:     body,
		ContentHash: hex.EncodeToString(digest[:]),
	}, nil
}

func (c S3Connector) TestConnection(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (TestResult, error) {
	started := time.Now()
	client, err := c.newClient(config.S3, fetcher, credential)
	checkedAt := time.Now().UTC()
	if err != nil {
		return TestResult{OK: false, Message: err.Error(), LatencyMS: time.Since(started).Milliseconds(), CheckedAt: checkedAt}, nil
	}
	exists, err := client.BucketExists(ctx, config.S3.Bucket)
	if err != nil {
		return TestResult{OK: false, Message: err.Error(), LatencyMS: time.Since(started).Milliseconds(), CheckedAt: time.Now().UTC()}, nil
	}
	if !exists {
		return TestResult{OK: false, Message: fmt.Sprintf("bucket %q does not exist", config.S3.Bucket), LatencyMS: time.Since(started).Milliseconds(), CheckedAt: time.Now().UTC()}, nil
	}
	// Sample up to 20 objects in O(1) bounded time to verify ListObjects permission.
	listCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sample := 0
	for obj := range client.ListObjects(listCtx, config.S3.Bucket, minio.ListObjectsOptions{
		Prefix:    config.S3.Prefix,
		Recursive: true,
	}) {
		if obj.Err != nil {
			return TestResult{OK: false, Message: obj.Err.Error(), LatencyMS: time.Since(started).Milliseconds(), CheckedAt: time.Now().UTC()}, nil
		}
		if obj.Key == "" || strings.HasSuffix(obj.Key, "/") || obj.Size == 0 {
			continue
		}
		sample++
		if sample >= 20 {
			cancel()
			break
		}
	}
	return TestResult{
		OK:          true,
		Message:     fmt.Sprintf("s3 bucket %q reachable", config.S3.Bucket),
		SampleCount: sample,
		LatencyMS:   time.Since(started).Milliseconds(),
		CheckedAt:   time.Now().UTC(),
	}, nil
}

func classifyS3Error(op string, err error) error {
	if err == nil {
		return nil
	}
	resp := minio.ToErrorResponse(err)
	if resp.StatusCode == 429 || resp.StatusCode >= 500 {
		return &RetryableError{Err: fmt.Errorf("%s: %w", op, err)}
	}
	if resp.StatusCode == 0 {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "timeout") || strings.Contains(msg, "connection reset") || strings.Contains(msg, "eof") {
			return &RetryableError{Err: fmt.Errorf("%s: %w", op, err)}
		}
	}
	return fmt.Errorf("%s: %w", op, err)
}

func normalizeExtensions(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		ext := strings.ToLower(strings.TrimSpace(item))
		if ext == "" {
			continue
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		if _, dup := seen[ext]; dup {
			continue
		}
		seen[ext] = struct{}{}
		out = append(out, ext)
	}
	return out
}

func normalizePrefixes(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		p := strings.TrimPrefix(strings.TrimSpace(item), "/")
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func extensionSet(exts []string) map[string]struct{} {
	if len(exts) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(exts))
	for _, ext := range exts {
		set[strings.ToLower(ext)] = struct{}{}
	}
	return set
}

func matchesAnyPrefix(key string, prefixes []string) bool {
	trimmed := strings.TrimPrefix(key, "/")
	for _, p := range prefixes {
		if strings.HasPrefix(trimmed, p) {
			return true
		}
	}
	return false
}

func init() {
	_ = RegisterConnectorDescriptor(func() Connector { return S3Connector{clients: newS3ClientCache()} }, ConnectorDescriptor{
		Type:                     TypeS3,
		DisplayName:              "S3 / Object Storage",
		Description:              "Sync objects from S3-compatible buckets (MinIO, Ceph, OSS, OBS, AWS S3) with optional path-prefix ACL mapping.",
		Builtin:                  true,
		SupportedCredentialTypes: []string{CredNone, CredS3Static},
		SupportsSourceACL:        true,
	})
}
