package config

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/platform/search"
)

const (
	DefaultSearchBackend         = search.BackendParadeDB
	DefaultOpenSearchIndexPrefix = "rag_platform"
	DefaultOpenSearchTimeoutSec  = 10
)

var openSearchIndexPrefixPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// SearchConfig selects and configures the keyword search backend (Pillar B).
// Default is "paradedb" (ParadeDB pg_search BM25 on PostgreSQL); "postgres_fts"
// uses standard PostgreSQL/openGauss/KingbaseES FTS without AGPL extensions,
// and "opensearch" delegates keyword recall and chunk mirroring to an external
// OpenSearch 2.x/3.x or Elasticsearch 8.x cluster.
type SearchConfig struct {
	Backend               string
	OpenSearchEndpoints   []string
	OpenSearchIndexPrefix string
	OpenSearchUsername    string
	OpenSearchPassword    string
	OpenSearchAPIKey      string
	OpenSearchTimeoutSec  int
}

// NormalizedBackend returns the trimmed lowercase search backend, defaulting
// empty values to "paradedb" for backward compatibility.
func (s SearchConfig) NormalizedBackend() string {
	backend := strings.ToLower(strings.TrimSpace(s.Backend))
	if backend == "" {
		return DefaultSearchBackend
	}
	return backend
}

// ValidateBackend checks only SEARCH_BACKEND without requiring runtime
// endpoint settings such as OPENSEARCH_ENDPOINTS. Used by cmd/migrate, which
// only inspects SEARCH_BACKEND to decide whether to skip ParadeDB DDL.
func (s SearchConfig) ValidateBackend() error {
	if err := search.ValidateBackend(s.NormalizedBackend()); err != nil {
		return fmt.Errorf("SEARCH_BACKEND: %w", err)
	}
	return nil
}

// Validate checks SEARCH_BACKEND and, when "opensearch" is active, validates
// OPENSEARCH_ENDPOINTS, OPENSEARCH_INDEX_PREFIX, and OPENSEARCH_TIMEOUT_SECONDS.
func (s SearchConfig) Validate() error {
	if err := s.ValidateBackend(); err != nil {
		return err
	}
	backend := s.NormalizedBackend()
	if backend != search.BackendOpenSearch {
		if s.OpenSearchTimeoutSec < 0 {
			return fmt.Errorf("OPENSEARCH_TIMEOUT_SECONDS must be a positive integer")
		}
		return nil
	}
	if len(s.OpenSearchEndpoints) == 0 {
		return fmt.Errorf("OPENSEARCH_ENDPOINTS is required when SEARCH_BACKEND=opensearch")
	}
	validEndpoints := 0
	for _, raw := range s.OpenSearchEndpoints {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if err := validateStrictHTTPURL("OPENSEARCH_ENDPOINTS", trimmed); err != nil {
			return err
		}
		validEndpoints++
	}
	if validEndpoints == 0 {
		return fmt.Errorf("OPENSEARCH_ENDPOINTS is required when SEARCH_BACKEND=opensearch")
	}
	prefix := strings.TrimSpace(s.OpenSearchIndexPrefix)
	if prefix == "" {
		return fmt.Errorf("OPENSEARCH_INDEX_PREFIX must not be empty when SEARCH_BACKEND=opensearch")
	}
	for _, candidate := range []string{prefix, prefix + "_chunks", prefix + "_knowledge"} {
		if !openSearchIndexPrefixPattern.MatchString(candidate) {
			return fmt.Errorf("OPENSEARCH_INDEX_PREFIX %q produces invalid index name %q (must match %s)",
				prefix, candidate, openSearchIndexPrefixPattern.String())
		}
	}
	if s.OpenSearchTimeoutSec <= 0 {
		return fmt.Errorf("OPENSEARCH_TIMEOUT_SECONDS must be a positive integer when SEARCH_BACKEND=opensearch")
	}
	return nil
}

// validateStrictHTTPURL enforces http/https scheme, non-empty host, no embedded
// URL credentials, and no query or fragment parameters.
func validateStrictHTTPURL(name, raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("%s must be a valid http(s) URL", name)
	}
	if parsed.User != nil {
		return fmt.Errorf("%s must not embed credentials in the URL", name)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("%s must not contain query parameters or fragments", name)
	}
	return nil
}
