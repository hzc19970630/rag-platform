package datasource

import (
	"context"
	"fmt"
	"sort"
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

// ConnectorDescriptor exposes non-secret metadata for a registered connector
// type (built-in or independently loaded external plugin) via GET /connectors/types.
type ConnectorDescriptor struct {
	Type                     string   `json:"type"`
	DisplayName              string   `json:"displayName"`
	Description              string   `json:"description,omitempty"`
	Builtin                  bool     `json:"builtin"`
	SupportedCredentialTypes []string `json:"supportedCredentialTypes"`
	SupportsSourceACL        bool     `json:"supportsSourceAcl"`
}

var connectorRegistry = struct {
	sync.RWMutex
	factories   map[string]ConnectorFactory
	descriptors map[string]ConnectorDescriptor
}{
	factories:   map[string]ConnectorFactory{},
	descriptors: map[string]ConnectorDescriptor{},
}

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
	_, isBuiltin := builtinConnectorTypeSet[connectorType]
	return RegisterConnectorDescriptor(factory, ConnectorDescriptor{
		Type:                     connectorType,
		DisplayName:              connectorType,
		Builtin:                  isBuiltin,
		SupportedCredentialTypes: []string{CredNone, CredBearer, CredBasic, CredHeader},
		SupportsSourceACL:        true,
	})
}

type connectorRegistration struct {
	factory ConnectorFactory
	desc    ConnectorDescriptor
}

func validateConnectorRegistration(entry connectorRegistration) (string, connectorRegistration, error) {
	if entry.factory == nil {
		return "", connectorRegistration{}, fmt.Errorf("connector factory is required")
	}
	connector := entry.factory()
	if connector == nil {
		return "", connectorRegistration{}, fmt.Errorf("connector factory returned nil")
	}
	connectorType := strings.ToLower(strings.TrimSpace(connector.Type()))
	if connectorType == "" {
		return "", connectorRegistration{}, fmt.Errorf("connector type is required")
	}
	desc := entry.desc
	desc.Type = connectorType
	if strings.TrimSpace(desc.DisplayName) == "" {
		desc.DisplayName = connectorType
	}
	if len(desc.SupportedCredentialTypes) == 0 {
		desc.SupportedCredentialTypes = []string{CredNone}
	} else {
		desc.SupportedCredentialTypes = append([]string(nil), desc.SupportedCredentialTypes...)
	}
	return connectorType, connectorRegistration{factory: entry.factory, desc: desc}, nil
}

// RegisterConnectorDescriptor registers a connector factory together with its
// discovery metadata so UIs and operators can inspect built-in and external
// plugin capabilities uniformly.
func RegisterConnectorDescriptor(factory ConnectorFactory, desc ConnectorDescriptor) error {
	return registerConnectorDescriptors([]connectorRegistration{{factory: factory, desc: desc}})
}

// registerConnectorDescriptors validates every entry before acquiring the
// global registry lock so a malformed batch never leaves partial state.
func registerConnectorDescriptors(entries []connectorRegistration) error {
	validated := make([]connectorRegistration, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		connectorType, normalized, err := validateConnectorRegistration(entry)
		if err != nil {
			return err
		}
		if _, dup := seen[connectorType]; dup {
			return fmt.Errorf("duplicate connector type %q", connectorType)
		}
		seen[connectorType] = struct{}{}
		validated = append(validated, normalized)
	}
	connectorRegistry.Lock()
	defer connectorRegistry.Unlock()
	for _, item := range validated {
		connectorRegistry.factories[item.desc.Type] = item.factory
		connectorRegistry.descriptors[item.desc.Type] = item.desc
	}
	return nil
}

func connectorDescriptorFor(connectorType string) (ConnectorDescriptor, bool) {
	connectorRegistry.RLock()
	desc, ok := connectorRegistry.descriptors[strings.ToLower(strings.TrimSpace(connectorType))]
	connectorRegistry.RUnlock()
	if !ok {
		return ConnectorDescriptor{}, false
	}
	desc.SupportedCredentialTypes = append([]string(nil), desc.SupportedCredentialTypes...)
	return desc, true
}

// UnregisterConnectorType removes a dynamically loaded connector type. Used by
// tests to keep registry state isolated.
func UnregisterConnectorType(connectorType string) {
	key := strings.ToLower(strings.TrimSpace(connectorType))
	connectorRegistry.Lock()
	defer connectorRegistry.Unlock()
	delete(connectorRegistry.factories, key)
	delete(connectorRegistry.descriptors, key)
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
	sort.Strings(types)
	return types
}

// ConnectorDescriptors returns metadata for every registered built-in and
// external connector plugin, ordered with built-ins first.
func ConnectorDescriptors() []ConnectorDescriptor {
	connectorRegistry.RLock()
	defer connectorRegistry.RUnlock()
	out := make([]ConnectorDescriptor, 0, len(connectorRegistry.descriptors))
	for _, desc := range connectorRegistry.descriptors {
		copied := desc
		copied.SupportedCredentialTypes = append([]string(nil), desc.SupportedCredentialTypes...)
		out = append(out, copied)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Builtin != out[j].Builtin {
			return out[i].Builtin
		}
		return out[i].Type < out[j].Type
	})
	return out
}

// ExternalPluginTypes returns the sorted type names of independently loaded
// non-builtin connector plugins.
func ExternalPluginTypes() []string {
	connectorRegistry.RLock()
	defer connectorRegistry.RUnlock()
	var out []string
	for _, desc := range connectorRegistry.descriptors {
		if !desc.Builtin {
			out = append(out, desc.Type)
		}
	}
	sort.Strings(out)
	return out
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

type commonConnectorConfig struct {
	requestsPerSecond float64
	maxItemsPerRun    int
	aclMode           string
	aclMapping        *ACLMappingConfig
	targetFolderID    string
	targetTagNames    []string
}

// normalizeCommonConfig validates the source-agnostic fields shared across all
// connector types (built-in and external plugins) in O(1) + O(T + R + P).
func normalizeCommonConfig(input ConnectorConfig, maxItemsPerRun int) (commonConnectorConfig, error) {
	if input.RequestsPerSecond < 0 || input.RequestsPerSecond > 50 {
		return commonConnectorConfig{}, apperror.Invalidf("requests per second must be between 0 and 50")
	}
	maxItems := input.MaxItemsPerRun
	if maxItems == 0 {
		maxItems = min(maxItemsPerRun, defaultMaxItemsPerRun)
	}
	if maxItems < 1 || maxItems > maxItemsPerRun {
		return commonConnectorConfig{}, apperror.Invalidf("max items per run must be between 1 and %d", maxItemsPerRun)
	}
	aclMode, err := normalizeACLMode(input.ACLMode)
	if err != nil {
		return commonConnectorConfig{}, err
	}
	targetFolderID := strings.TrimSpace(input.TargetFolderID)
	if len(targetFolderID) > 64 {
		return commonConnectorConfig{}, apperror.Invalidf("targetFolderId must be at most 64 characters")
	}
	aclMapping, err := normalizeACLMapping(aclMode, targetFolderID, input.ACLMapping)
	if err != nil {
		return commonConnectorConfig{}, err
	}
	targetTagNames, err := normalizeTargetTagNames(input.TargetTagNames)
	if err != nil {
		return commonConnectorConfig{}, err
	}
	return commonConnectorConfig{
		requestsPerSecond: input.RequestsPerSecond,
		maxItemsPerRun:    maxItems,
		aclMode:           aclMode,
		aclMapping:        aclMapping,
		targetFolderID:    targetFolderID,
		targetTagNames:    targetTagNames,
	}, nil
}

// HTTPManifestConnector fetches an allow-listed HTTP JSON manifest and its
// linked files.
type HTTPManifestConnector struct{}

func (HTTPManifestConnector) Type() string { return TypeHTTPManifest }

func (HTTPManifestConnector) NormalizeConfig(input ConnectorConfig, maxItemsPerRun int) (ConnectorConfig, error) {
	if _, err := ParseManifestURL(input.ManifestURL); err != nil {
		return ConnectorConfig{}, err
	}
	common, err := normalizeCommonConfig(input, maxItemsPerRun)
	if err != nil {
		return ConnectorConfig{}, err
	}
	return ConnectorConfig{
		ManifestURL:       strings.TrimSpace(input.ManifestURL),
		RequestsPerSecond: common.requestsPerSecond,
		MaxItemsPerRun:    common.maxItemsPerRun,
		ACLMode:           common.aclMode,
		ACLMapping:        common.aclMapping,
		TargetFolderID:    common.targetFolderID,
		TargetTagNames:    common.targetTagNames,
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
	_ = RegisterConnectorDescriptor(func() Connector { return HTTPManifestConnector{} }, ConnectorDescriptor{
		Type:                     TypeHTTPManifest,
		DisplayName:              "HTTP Manifest",
		Description:              "Sync documents and optional per-item ACLs from an HTTP JSON manifest.",
		Builtin:                  true,
		SupportedCredentialTypes: []string{CredNone, CredBearer, CredBasic, CredHeader},
		SupportsSourceACL:        true,
	})
}
