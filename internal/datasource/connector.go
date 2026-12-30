package datasource

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/apperror"
)

// TestResult reports the outcome of a read-only connector connectivity probe.
type TestResult struct {
	OK          bool      `json:"ok"`
	Message     string    `json:"message"`
	SampleCount int       `json:"sampleCount"`
	LatencyMS   int64     `json:"latencyMs"`
	CheckedAt   time.Time `json:"checkedAt"`
}

// Connector is the source-specific half of a sync run. The worker owns run,
// cursor, tombstone and item bookkeeping; the connector owns configuration
// validation, credential validation, connectivity probing, and how a manifest
// and its files are fetched. New source types register a factory instead of
// modifying the worker.
type Connector interface {
	Type() string
	NormalizeConfig(input ConnectorConfig, maxItemsPerRun int) (ConnectorConfig, error)
	ValidateCredential(credential *Credentials) error
	FetchManifest(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (Manifest, string, error)
	FetchFile(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, item ManifestItem, credential *Credentials) (RemoteFile, error)
	TestConnection(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (TestResult, error)
}

type ConnectorFactory func() Connector

var connectorRegistry = struct {
	sync.RWMutex
	factories map[string]ConnectorFactory
}{factories: map[string]ConnectorFactory{}}

// RegisterConnectorFactory adds a connector type. Registration is idempotent
// for the same type so both init wiring and tests can call it safely.
func RegisterConnectorFactory(factory ConnectorFactory) error {
	if factory == nil {
		return fmt.Errorf("connector factory is required")
	}
	connector := factory()
	if connector == nil {
		return fmt.Errorf("connector factory returned nil")
	}
	connectorType := strings.ToLower(strings.TrimSpace(connector.Type()))
	if connectorType == "" {
		return fmt.Errorf("connector type is required")
	}
	connectorRegistry.Lock()
	defer connectorRegistry.Unlock()
	connectorRegistry.factories[connectorType] = factory
	return nil
}

// ConnectorFor resolves a registered connector type. The lookup is
// case-insensitive so stored values and API input agree.
func ConnectorFor(connectorType string) (Connector, bool) {
	connectorRegistry.RLock()
	factory, ok := connectorRegistry.factories[strings.ToLower(strings.TrimSpace(connectorType))]
	connectorRegistry.RUnlock()
	if !ok {
		return nil, false
	}
	connector := factory()
	if connector == nil {
		return nil, false
	}
	return connector, true
}

func ConnectorTypes() []string {
	connectorRegistry.RLock()
	defer connectorRegistry.RUnlock()
	types := make([]string, 0, len(connectorRegistry.factories))
	for connectorType := range connectorRegistry.factories {
		types = append(types, connectorType)
	}
	return types
}

const (
	maxConnectorTargetTags   = 10
	maxConnectorTagNameRunes = 64
)

// normalizeTargetTagNames validates and case-insensitively deduplicates
// connector-level document tags (e.g. ["faq"]) in O(T).
func normalizeTargetTagNames(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if utf8.RuneCountInString(name) > maxConnectorTagNameRunes {
			return nil, apperror.Invalidf("targetTagNames entry must be at most %d characters", maxConnectorTagNameRunes)
		}
		key := strings.ToLower(name)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, name)
	}
	if len(out) > maxConnectorTargetTags {
		return nil, apperror.Invalidf("at most %d targetTagNames are allowed", maxConnectorTargetTags)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// normalizeCommonConfig validates the source-agnostic fields shared across all
// connector types in O(1) + O(T).
func normalizeCommonConfig(input ConnectorConfig, maxItemsPerRun int) (float64, int, string, string, []string, error) {
	if input.RequestsPerSecond < 0 || input.RequestsPerSecond > 50 {
		return 0, 0, "", "", nil, apperror.Invalidf("requests per second must be between 0 and 50")
	}
	maxItems := input.MaxItemsPerRun
	if maxItems == 0 {
		maxItems = min(maxItemsPerRun, defaultMaxItemsPerRun)
	}
	if maxItems < 1 || maxItems > maxItemsPerRun {
		return 0, 0, "", "", nil, apperror.Invalidf("max items per run must be between 1 and %d", maxItemsPerRun)
	}
	aclMode := strings.TrimSpace(input.ACLMode)
	if aclMode == "" {
		aclMode = ACLModeKnowledgeBase
	}
	if aclMode != ACLModeKnowledgeBase {
		return 0, 0, "", "", nil, apperror.Invalidf("unsupported ACL mode")
	}
	targetFolderID := strings.TrimSpace(input.TargetFolderID)
	if len(targetFolderID) > 64 {
		return 0, 0, "", "", nil, apperror.Invalidf("targetFolderId must be at most 64 characters")
	}
	targetTagNames, err := normalizeTargetTagNames(input.TargetTagNames)
	if err != nil {
		return 0, 0, "", "", nil, err
	}
	return input.RequestsPerSecond, maxItems, aclMode, targetFolderID, targetTagNames, nil
}

// HTTPManifestConnector fetches an allow-listed HTTP JSON manifest and its
// linked files.
type HTTPManifestConnector struct{}

func (HTTPManifestConnector) Type() string { return TypeHTTPManifest }

func (HTTPManifestConnector) NormalizeConfig(input ConnectorConfig, maxItemsPerRun int) (ConnectorConfig, error) {
	if _, err := ParseManifestURL(input.ManifestURL); err != nil {
		return ConnectorConfig{}, err
	}
	rps, maxItems, aclMode, targetFolderID, targetTagNames, err := normalizeCommonConfig(input, maxItemsPerRun)
	if err != nil {
		return ConnectorConfig{}, err
	}
	return ConnectorConfig{
		ManifestURL:       strings.TrimSpace(input.ManifestURL),
		RequestsPerSecond: rps,
		MaxItemsPerRun:    maxItems,
		ACLMode:           aclMode,
		TargetFolderID:    targetFolderID,
		TargetTagNames:    targetTagNames,
	}, nil
}

func (HTTPManifestConnector) ValidateCredential(credential *Credentials) error {
	return validateHTTPConnectorCredential(TypeHTTPManifest, credential)
}

func validateHTTPConnectorCredential(connectorType string, credential *Credentials) error {
	if credential == nil || credential.Type == "" || credential.Type == CredNone {
		return nil
	}
	switch credential.Type {
	case CredBearer, CredBasic:
		return nil
	case CredHeader:
		return validateHeaderName(credential.HeaderName)
	default:
		return apperror.Invalidf("%s connector does not support credential type %q", connectorType, credential.Type)
	}
}

func (HTTPManifestConnector) FetchManifest(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (Manifest, string, error) {
	manifestURL, err := ParseManifestURL(config.ManifestURL)
	if err != nil {
		return Manifest{}, "", err
	}
	return fetcher.FetchManifest(ctx, connectorID, manifestURL, credential, config.RequestsPerSecond)
}

func (HTTPManifestConnector) FetchFile(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, item ManifestItem, credential *Credentials) (RemoteFile, error) {
	manifestURL, err := ParseManifestURL(config.ManifestURL)
	if err != nil {
		return RemoteFile{}, err
	}
	return fetcher.FetchFile(ctx, connectorID, item, manifestURL, credential, config.RequestsPerSecond)
}

func (c HTTPManifestConnector) TestConnection(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (TestResult, error) {
	started := time.Now()
	manifest, _, err := c.FetchManifest(ctx, fetcher, connectorID, config, credential)
	checkedAt := time.Now().UTC()
	if err != nil {
		return TestResult{OK: false, Message: err.Error(), LatencyMS: time.Since(started).Milliseconds(), CheckedAt: checkedAt}, nil
	}
	return TestResult{
		OK:          true,
		Message:     fmt.Sprintf("manifest reachable (%d items)", len(manifest.Items)),
		SampleCount: len(manifest.Items),
		LatencyMS:   time.Since(started).Milliseconds(),
		CheckedAt:   checkedAt,
	}, nil
}

func init() {
	_ = RegisterConnectorFactory(func() Connector { return HTTPManifestConnector{} })
}
