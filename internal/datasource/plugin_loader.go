package datasource

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	maxExternalPlugins         = 32
	maxPluginManifestFileBytes = 64 * 1024
	pluginAuthSecretEnvPrefix  = "CONNECTOR_PLUGIN_SECRET_"
)

var builtinConnectorTypeSet = map[string]struct{}{
	TypeHTTPManifest:  {},
	TypeS3:            {},
	TypeEnterpriseDMS: {},
	TypeWebDAV:        {},
}

var knownCredentialTypeSet = map[string]struct{}{
	CredNone:     {},
	CredBearer:   {},
	CredBasic:    {},
	CredHeader:   {},
	CredS3Static: {},
}

// PluginLoadOptions specifies operator-controlled external connector plugin
// sources loaded at API and worker startup.
type PluginLoadOptions struct {
	PluginDir   string
	PluginsJSON string
	LookupEnv   func(string) (string, bool)
}

// LoadExternalPlugins discovers, validates, and registers external HTTP
// connector plugins from CONNECTOR_PLUGIN_DIR (*.json) and/or
// CONNECTOR_PLUGINS_JSON. Fails fast on malformed or conflicting manifests so
// API and worker never diverge silently.
func LoadExternalPlugins(opts PluginLoadOptions) ([]ConnectorDescriptor, error) {
	lookupEnv := opts.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	var manifests []PluginManifest
	if dir := strings.TrimSpace(opts.PluginDir); dir != "" {
		loaded, err := readPluginManifestDir(dir)
		if err != nil {
			return nil, err
		}
		manifests = append(manifests, loaded...)
	}
	if raw := strings.TrimSpace(opts.PluginsJSON); raw != "" {
		loaded, err := decodePluginManifestJSON([]byte(raw), "CONNECTOR_PLUGINS_JSON")
		if err != nil {
			return nil, err
		}
		manifests = append(manifests, loaded...)
	}
	if len(manifests) == 0 {
		return nil, nil
	}
	if len(manifests) > maxExternalPlugins {
		return nil, fmt.Errorf("at most %d external connector plugins are allowed, got %d", maxExternalPlugins, len(manifests))
	}

	seenTypes := make(map[string]struct{}, len(manifests))
	connectors := make([]*HTTPPluginConnector, 0, len(manifests))
	descriptors := make([]ConnectorDescriptor, 0, len(manifests))
	for _, m := range manifests {
		conn, err := buildHTTPPluginConnector(m, lookupEnv)
		if err != nil {
			return nil, err
		}
		if _, dup := seenTypes[conn.descriptor.Type]; dup {
			return nil, fmt.Errorf("duplicate external connector plugin type %q", conn.descriptor.Type)
		}
		seenTypes[conn.descriptor.Type] = struct{}{}
		connectors = append(connectors, conn)
		descriptors = append(descriptors, conn.descriptor)
	}
	registrations := make([]connectorRegistration, 0, len(connectors))
	for _, conn := range connectors {
		captured := conn
		registrations = append(registrations, connectorRegistration{
			factory: func() Connector { return captured },
			desc:    captured.descriptor,
		})
	}
	if err := registerConnectorDescriptors(registrations); err != nil {
		return nil, err
	}
	return descriptors, nil
}

func readPluginManifestDir(dir string) ([]PluginManifest, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read CONNECTOR_PLUGIN_DIR %q: %w", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	var all []PluginManifest
	for _, name := range names {
		fullPath := filepath.Join(dir, name)
		info, err := os.Stat(fullPath)
		if err != nil {
			return nil, fmt.Errorf("stat plugin manifest %q: %w", fullPath, err)
		}
		if info.Size() > maxPluginManifestFileBytes {
			return nil, fmt.Errorf("plugin manifest %q exceeds %d bytes", fullPath, maxPluginManifestFileBytes)
		}
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			return nil, fmt.Errorf("read plugin manifest %q: %w", fullPath, err)
		}
		loaded, err := decodePluginManifestJSON(raw, fullPath)
		if err != nil {
			return nil, err
		}
		all = append(all, loaded...)
		if len(all) > maxExternalPlugins {
			return nil, fmt.Errorf("at most %d external connector plugins are allowed", maxExternalPlugins)
		}
	}
	return all, nil
}

func decodePluginManifestJSON(raw []byte, source string) ([]PluginManifest, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var list []PluginManifest
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, fmt.Errorf("decode plugin manifests from %s: %w", source, err)
		}
		return list, nil
	}
	var single PluginManifest
	if err := json.Unmarshal(trimmed, &single); err != nil {
		return nil, fmt.Errorf("decode plugin manifest from %s: %w", source, err)
	}
	return []PluginManifest{single}, nil
}

func buildHTTPPluginConnector(m PluginManifest, lookupEnv func(string) (string, bool)) (*HTTPPluginConnector, error) {
	schemaVersion := strings.TrimSpace(m.SchemaVersion)
	if schemaVersion != pluginSchemaVersionV1 && schemaVersion != pluginSchemaVersionV2 {
		return nil, fmt.Errorf("plugin %q schemaVersion must be %q or %q", m.Type, pluginSchemaVersionV1, pluginSchemaVersionV2)
	}
	protocol := strings.ToLower(strings.TrimSpace(m.Protocol))
	if protocol == "" {
		protocol = "http"
	}
	if protocol != "http" {
		return nil, fmt.Errorf("plugin %q unsupported protocol %q (only http is supported)", m.Type, m.Protocol)
	}
	pluginType := strings.ToLower(strings.TrimSpace(m.Type))
	if !isValidPluginType(pluginType) {
		return nil, fmt.Errorf("plugin type %q must start with a letter and use 2-48 lowercase letters, digits, '_' or '-'", m.Type)
	}
	if _, isBuiltin := builtinConnectorTypeSet[pluginType]; isBuiltin {
		return nil, fmt.Errorf("external plugin type %q cannot shadow a built-in connector", pluginType)
	}
	endpoint, err := ParseManifestURL(m.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("plugin %q invalid endpoint: %w", pluginType, err)
	}
	if endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return nil, fmt.Errorf("plugin %q endpoint must not contain query parameters or fragments", pluginType)
	}
	if m.RequireTLS && !strings.EqualFold(endpoint.Scheme, "https") {
		return nil, fmt.Errorf("plugin %q requires https endpoint when requireTls is enabled", pluginType)
	}
	displayName := strings.TrimSpace(m.DisplayName)
	if displayName == "" {
		displayName = pluginType
	}
	authHeader := strings.TrimSpace(m.AuthHeader)
	if authHeader != "" {
		if err := validateHeaderName(authHeader); err != nil {
			return nil, fmt.Errorf("plugin %q invalid authHeader: %w", pluginType, err)
		}
	}
	var authSecret string
	if envName := strings.TrimSpace(m.AuthSecretEnv); envName != "" {
		secret, err := resolvePluginSecretEnv(pluginType, "authSecretEnv", envName, lookupEnv)
		if err != nil {
			return nil, err
		}
		if authHeader == "" {
			authHeader = "Authorization"
		}
		authSecret = secret
	}
	var signingSecret string
	if envName := strings.TrimSpace(m.SigningSecretEnv); envName != "" {
		secret, err := resolvePluginSecretEnv(pluginType, "signingSecretEnv", envName, lookupEnv)
		if err != nil {
			return nil, err
		}
		signingSecret = secret
	}
	pageSize := defaultPluginV2PageSize
	if m.PageSize != 0 {
		if m.PageSize < 1 || m.PageSize > maxPluginV2PageSize {
			return nil, fmt.Errorf("plugin %q pageSize must be between 1 and %d", pluginType, maxPluginV2PageSize)
		}
		pageSize = m.PageSize
	}
	maxPages := defaultPluginV2MaxPages
	if m.MaxPages != 0 {
		if m.MaxPages < 1 || m.MaxPages > maxPluginV2MaxPages {
			return nil, fmt.Errorf("plugin %q maxPages must be between 1 and %d", pluginType, maxPluginV2MaxPages)
		}
		maxPages = m.MaxPages
	}
	schemaEndpoint := strings.TrimSpace(m.SchemaEndpoint)
	if schemaEndpoint != "" {
		if err := validatePluginRelativePath(pluginType, "schemaEndpoint", schemaEndpoint); err != nil {
			return nil, err
		}
	} else if schemaVersion == pluginSchemaVersionV2 {
		schemaEndpoint = defaultPluginSchemaPath
	}

	credTypes := m.SupportedCredentialTypes
	if len(credTypes) == 0 {
		credTypes = []string{CredNone, CredBearer, CredBasic, CredHeader}
	}
	allowedCred := make(map[string]struct{}, len(credTypes))
	normCreds := make([]string, 0, len(credTypes))
	for _, ct := range credTypes {
		ct = strings.ToLower(strings.TrimSpace(ct))
		if _, ok := knownCredentialTypeSet[ct]; !ok {
			return nil, fmt.Errorf("plugin %q unsupported credential type %q", pluginType, ct)
		}
		if _, dup := allowedCred[ct]; dup {
			continue
		}
		allowedCred[ct] = struct{}{}
		normCreds = append(normCreds, ct)
	}
	timeout := defaultPluginTimeout
	if m.TimeoutSeconds != 0 {
		if m.TimeoutSeconds < 1 || m.TimeoutSeconds > maxPluginTimeoutSec {
			return nil, fmt.Errorf("plugin %q timeoutSeconds must be between 1 and %d", pluginType, maxPluginTimeoutSec)
		}
		timeout = time.Duration(m.TimeoutSeconds) * time.Second
	}
	desc := ConnectorDescriptor{
		Type:                     pluginType,
		DisplayName:              displayName,
		Description:              strings.TrimSpace(m.Description),
		Builtin:                  false,
		SupportedCredentialTypes: normCreds,
		SupportsSourceACL:        m.SupportsSourceACL,
	}
	return &HTTPPluginConnector{
		schemaVersion:  schemaVersion,
		descriptor:     desc,
		endpointURL:    endpoint,
		endpointStr:    strings.TrimRight(endpoint.String(), "/"),
		authHeader:     authHeader,
		authSecret:     authSecret,
		signingSecret:  signingSecret,
		requireTLS:     m.RequireTLS,
		pageSize:       pageSize,
		maxPages:       maxPages,
		schemaEndpoint: schemaEndpoint,
		allowedCred:    allowedCred,
		timeout:        timeout,
		client:         newPluginHTTPClient(timeout, m.RequireTLS),
		guard:          newPluginResilienceGuard(),
	}, nil
}

func resolvePluginSecretEnv(pluginType, fieldName, envName string, lookupEnv func(string) (string, bool)) (string, error) {
	if !strings.HasPrefix(envName, pluginAuthSecretEnvPrefix) || len(envName) <= len(pluginAuthSecretEnvPrefix) || strings.ContainsAny(envName, " \t\r\n") {
		return "", fmt.Errorf("plugin %q %s %q must start with %q", pluginType, fieldName, envName, pluginAuthSecretEnvPrefix)
	}
	val, ok := lookupEnv(envName)
	if !ok || strings.TrimSpace(val) == "" {
		return "", fmt.Errorf("plugin %q requires non-empty env %q for %s", pluginType, envName, fieldName)
	}
	return strings.TrimSpace(val), nil
}

func validatePluginRelativePath(pluginType, fieldName, value string) error {
	if !strings.HasPrefix(value, "/") || strings.Contains(value, "://") || strings.Contains(value, "..") || strings.ContainsAny(value, " \t\r\n?#") {
		return fmt.Errorf("plugin %q %s %q must be a clean relative path starting with '/'", pluginType, fieldName, value)
	}
	return nil
}

func isValidPluginType(s string) bool {
	if len(s) < 2 || len(s) > 48 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		isLetter := ch >= 'a' && ch <= 'z'
		isDigit := ch >= '0' && ch <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit && ch != '_' && ch != '-' {
			return false
		}
	}
	return true
}
