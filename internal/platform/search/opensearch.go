package search

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"github.com/hzc19970630/rag-platform/internal/status"
)

const (
	defaultOpenSearchIndexPrefix            = "rag_platform"
	defaultOpenSearchTimeout                = 10 * time.Second
	defaultOpenSearchMaxConcurrentPerTenant = 32
	maxOpenSearchResponseBytes              = 8 << 20 // 8 MiB response ceiling
	maxOpenSearchErrorSnippet               = 512
	maxOpenSearchBulkBatch                  = 500
	maxOpenSearchTermsBatch                 = 10000
)

// openSearchIndexNamePattern enforces lowercase ASCII OpenSearch/Elasticsearch
// index naming rules and eliminates path traversal ("..", "/", "?", "#") or
// wildcard ("*") injection in request URLs.
var openSearchIndexNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// OpenSearchAllowedDocumentsFunc optionally resolves the exact set of D4
// source-ACL-enforced document IDs readable by a subject from an authoritative
// store (e.g. PostgreSQL document_source_acls) at query time. When nil, the
// OpenSearch adapter matches indexed `allowed_principals` tokens directly and
// fails closed whenever no caller principals are present.
type OpenSearchAllowedDocumentsFunc func(ctx context.Context, tenantID string, kbIDs []string, subjectID string, departmentIDs, groupIDs []string) ([]string, error)

// OpenSearchKnowledgeACLVersionFunc optionally resolves the current
// knowledge_bases.acl_version so SearchKnowledgeKeyword pushes down an exact
// `acl_version` filter into OpenSearch bool.filter. The boolean reports whether
// the knowledge base exists for tenantID; when false (missing or deleted KB),
// SearchKnowledgeKeyword fails closed without querying OpenSearch.
type OpenSearchKnowledgeACLVersionFunc func(ctx context.Context, tenantID, kbID string) (aclVersion int64, found bool, err error)

// OpenSearchOptions configures OpenSearchSearcher for OpenSearch 2.x/3.x and
// Elasticsearch 8.x REST JSON APIs.
type OpenSearchOptions struct {
	Endpoints   []string
	IndexPrefix string
	Username    string
	Password    string
	APIKey      string
	Timeout     time.Duration
	HTTPClient  *http.Client
	Guard       *resilience.Guard
	// AllowedDocumentIDsFunc optionally supplies live D4 allowed document IDs
	// for source_acl_enforced filtering.
	AllowedDocumentIDsFunc OpenSearchAllowedDocumentsFunc
	// KnowledgeACLVersionFunc optionally supplies the active knowledge base
	// acl_version so SearchKnowledgeKeyword filters out stale ACL versions in
	// OpenSearch before returning hits.
	KnowledgeACLVersionFunc OpenSearchKnowledgeACLVersionFunc
}

// IndexableChunk is the denormalized chunk document mirrored into OpenSearch.
// Scope and ACL attributes are stored as keyword/boolean fields so every
// authorization constraint pushes down into bool.filter.
type IndexableChunk struct {
	ChunkID           string   `json:"chunk_id"`
	ChunkRevision     int      `json:"chunk_revision"`
	TenantID          string   `json:"tenant_id"`
	KnowledgeBaseID   string   `json:"knowledge_base_id"`
	DocumentID        string   `json:"document_id"`
	DocumentVersionID string   `json:"document_version_id"`
	ParentID          string   `json:"parent_id,omitempty"`
	Ordinal           int      `json:"ordinal"`
	Content           string   `json:"content"`
	ContentHash       string   `json:"content_hash"`
	HeadingPath       string   `json:"heading_path,omitempty"`
	PageNumber        int      `json:"page_number"`
	SourcePath        string   `json:"source_path,omitempty"`
	Status            string   `json:"status"`
	FolderID          string   `json:"folder_id,omitempty"`
	FolderPath        string   `json:"folder_path,omitempty"`
	TagIDs            []string `json:"tag_ids,omitempty"`
	SourceACLEnforced bool     `json:"source_acl_enforced"`
	AllowedPrincipals []string `json:"allowed_principals,omitempty"`
}

// IndexableKnowledgeRecord is one published wiki page mirrored into the
// `<prefix>_knowledge` OpenSearch index.
type IndexableKnowledgeRecord struct {
	PageID          string `json:"page_id"`
	VersionID       string `json:"version_id"`
	TenantID        string `json:"tenant_id"`
	KnowledgeBaseID string `json:"knowledge_base_id"`
	Title           string `json:"title"`
	Content         string `json:"content"`
	ACLVersion      int64  `json:"acl_version"`
	Status          string `json:"status"`
}

// OpenSearchSearcher implements keyword search and indexing against OpenSearch
// 2.x/3.x and Elasticsearch 8.x REST endpoints.
type OpenSearchSearcher struct {
	endpoints               []string
	chunksIndex             string
	knowledgeIndex          string
	username                string
	password                string
	apiKey                  string
	client                  *http.Client
	guard                   *resilience.Guard
	allowedDocumentIDsFunc  OpenSearchAllowedDocumentsFunc
	knowledgeACLVersionFunc OpenSearchKnowledgeACLVersionFunc
	nextEndpoint            atomic.Uint64
}

func defaultOpenSearchHTTPClient(timeout time.Duration) *http.Client {
	if defaultGuard := egress.DefaultGuard(); defaultGuard != nil {
		return defaultGuard.HTTPClient(timeout)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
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
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid opensearch dial target %q", apperror.ErrEgressDenied, address)
		}
		if parsedIP, parseErr := netip.ParseAddr(host); parseErr == nil {
			if parsedIP.Zone() != "" {
				return nil, fmt.Errorf("%w: opensearch target must not contain an IPv6 zone identifier", apperror.ErrEgressDenied)
			}
			cleanIP := parsedIP.WithZone("").Unmap()
			if isOpenSearchMetadataIP(cleanIP) {
				return nil, fmt.Errorf("%w: opensearch target resolves to cloud metadata address", apperror.ErrEgressDenied)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(cleanIP.String(), port))
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("resolve opensearch host %q: %w", host, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("resolve opensearch host %q: no addresses", host)
		}
		cleaned := make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			if ip.Zone() != "" {
				return nil, fmt.Errorf("%w: opensearch host %q resolves to an IPv6 address with zone identifier", apperror.ErrEgressDenied, host)
			}
			cleanIP := ip.WithZone("").Unmap()
			if isOpenSearchMetadataIP(cleanIP) {
				return nil, fmt.Errorf("%w: opensearch host %q resolves to cloud metadata address", apperror.ErrEgressDenied, host)
			}
			cleaned = append(cleaned, cleanIP)
		}
		var lastErr error
		for _, ip := range cleaned {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}
}

var (
	openSearchMetadataPrefixes = []netip.Prefix{
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("100.100.100.200/32"),
		netip.MustParsePrefix("fd00:ec2::254/128"),
	}
	openSearchNAT64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	openSearchNAT64LocalUse  = netip.MustParsePrefix("64:ff9b:1::/48")
	openSearchSixToFour      = netip.MustParsePrefix("2002::/16")
	openSearchTeredo         = netip.MustParsePrefix("2001:0000::/32")
)

func isOpenSearchMetadataIP(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	addr = addr.WithZone("").Unmap()
	for _, prefix := range openSearchMetadataPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	if addr.Is6() {
		raw := addr.As16()
		if openSearchNAT64WellKnown.Contains(addr) {
			embedded := netip.AddrFrom4([4]byte{raw[12], raw[13], raw[14], raw[15]})
			for _, prefix := range openSearchMetadataPrefixes {
				if prefix.Contains(embedded) {
					return true
				}
			}
		}
		if openSearchNAT64LocalUse.Contains(addr) {
			for _, octets := range [][4]byte{
				{raw[12], raw[13], raw[14], raw[15]},
				{raw[9], raw[10], raw[11], raw[12]},
				{raw[7], raw[9], raw[10], raw[11]},
				{raw[6], raw[7], raw[9], raw[10]},
			} {
				embedded := netip.AddrFrom4(octets)
				for _, prefix := range openSearchMetadataPrefixes {
					if prefix.Contains(embedded) {
						return true
					}
				}
			}
		}
		if openSearchSixToFour.Contains(addr) {
			embedded := netip.AddrFrom4([4]byte{raw[2], raw[3], raw[4], raw[5]})
			for _, prefix := range openSearchMetadataPrefixes {
				if prefix.Contains(embedded) {
					return true
				}
			}
		}
		if openSearchTeredo.Contains(addr) {
			embedded := netip.AddrFrom4([4]byte{^raw[12], ^raw[13], ^raw[14], ^raw[15]})
			for _, prefix := range openSearchMetadataPrefixes {
				if prefix.Contains(embedded) {
					return true
				}
			}
		}
	}
	return false
}

func NewOpenSearchSearcher(opts OpenSearchOptions) (*OpenSearchSearcher, error) {
	endpoints, err := normalizeOpenSearchEndpoints(opts.Endpoints)
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimSpace(opts.IndexPrefix)
	if prefix == "" {
		prefix = defaultOpenSearchIndexPrefix
	}
	if err := validateOpenSearchIndexName(prefix); err != nil {
		return nil, fmt.Errorf("opensearch index prefix: %w", err)
	}
	chunksIndex := prefix + "_chunks"
	knowledgeIndex := prefix + "_knowledge"
	if err := validateOpenSearchIndexName(chunksIndex); err != nil {
		return nil, fmt.Errorf("opensearch chunks index: %w", err)
	}
	if err := validateOpenSearchIndexName(knowledgeIndex); err != nil {
		return nil, fmt.Errorf("opensearch knowledge index: %w", err)
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultOpenSearchTimeout
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = defaultOpenSearchHTTPClient(timeout)
	}
	guard := opts.Guard
	if guard == nil {
		cfg := resilience.DefaultConfig()
		cfg.MaxConcurrentPerTenant = defaultOpenSearchMaxConcurrentPerTenant
		guard = resilience.New(cfg)
	}
	return &OpenSearchSearcher{
		endpoints:               endpoints,
		chunksIndex:             chunksIndex,
		knowledgeIndex:          knowledgeIndex,
		username:                strings.TrimSpace(opts.Username),
		password:                opts.Password,
		apiKey:                  strings.TrimSpace(opts.APIKey),
		client:                  httpClient,
		guard:                   guard,
		allowedDocumentIDsFunc:  opts.AllowedDocumentIDsFunc,
		knowledgeACLVersionFunc: opts.KnowledgeACLVersionFunc,
	}, nil
}

// ChunksIndex returns the validated chunk index name.
func (s *OpenSearchSearcher) ChunksIndex() string { return s.chunksIndex }

// KnowledgeIndex returns the validated knowledge index name.
func (s *OpenSearchSearcher) KnowledgeIndex() string { return s.knowledgeIndex }

// CloseIdleConnections releases idle HTTP connections held by the OpenSearch client.
func (s *OpenSearchSearcher) CloseIdleConnections() {
	if s != nil && s.client != nil {
		s.client.CloseIdleConnections()
	}
}

// Close implements io.Closer by releasing idle HTTP connections.
func (s *OpenSearchSearcher) Close() error {
	s.CloseIdleConnections()
	return nil
}

func normalizeOpenSearchEndpoints(raw []string) ([]string, error) {
	endpoints := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		trimmed := strings.TrimRight(strings.TrimSpace(entry), "/")
		if trimmed == "" {
			continue
		}
		parsed, err := url.Parse(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid opensearch endpoint %q: %w", entry, err)
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return nil, fmt.Errorf("invalid opensearch endpoint %q: scheme must be http or https", entry)
		}
		if parsed.Host == "" {
			return nil, fmt.Errorf("invalid opensearch endpoint %q: host is required", entry)
		}
		if parsed.User != nil {
			return nil, fmt.Errorf("invalid opensearch endpoint %q: embedded credentials are not allowed; use Username/Password or APIKey", parsed.Redacted())
		}
		if parsed.RawQuery != "" || parsed.Fragment != "" {
			return nil, fmt.Errorf("invalid opensearch endpoint %q: query and fragment are not allowed", parsed.Redacted())
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		endpoints = append(endpoints, trimmed)
	}
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("opensearch requires at least one endpoint")
	}
	return endpoints, nil
}

func validateOpenSearchIndexName(name string) error {
	if !openSearchIndexNamePattern.MatchString(name) {
		return fmt.Errorf("invalid index name %q: must match %s", name, openSearchIndexNamePattern.String())
	}
	return nil
}

// SearchKeyword executes BM25 recall against `<prefix>_chunks` with strict
// multi-tenant, knowledge-base, status, tag (AND), folder, and D4 source ACL
// filters pushed down into OpenSearch bool.filter.
func (s *OpenSearchSearcher) SearchKeyword(ctx context.Context, request ports.RecallRequest) ([]ports.Hit, error) {
	terms := ExtractSearchTerms(request.Query)
	if len(terms) == 0 || request.TopK <= 0 || len(request.KnowledgeBaseIDs) == 0 {
		return nil, nil
	}
	tenantID := strings.TrimSpace(request.TenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("opensearch recall: tenant id is required")
	}
	request.TenantID = tenantID

	aclFilter, denyAll, err := s.buildChunkACLFilter(ctx, request)
	if err != nil {
		return nil, err
	}
	if denyAll {
		return nil, nil
	}

	filters := []map[string]any{
		{"term": map[string]any{"tenant_id": tenantID}},
		{"terms": map[string]any{"knowledge_base_id": uniqueNonEmptyStrings(request.KnowledgeBaseIDs)}},
		{"term": map[string]any{"status": status.EvidenceReady}},
		{"exists": map[string]any{"field": "parent_id"}},
	}
	for _, tagID := range uniqueNonEmptyStrings(request.TagIDs) {
		filters = append(filters, map[string]any{
			"term": map[string]any{"tag_ids": tagID},
		})
	}
	if aclFilter != nil {
		filters = append(filters, aclFilter)
	}

	body := map[string]any{
		"size": request.TopK,
		"query": map[string]any{
			"bool": map[string]any{
				"must": []map[string]any{
					{
						"multi_match": map[string]any{
							"query":    strings.Join(terms, " "),
							"fields":   []string{"content", "heading_path^1.5"},
							"type":     "best_fields",
							"operator": "or",
						},
					},
				},
				"filter": filters,
			},
		},
	}
	if request.Threshold > 0 {
		body["min_score"] = request.Threshold
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode opensearch search request: %w", err)
	}

	respBytes, err := s.doJSON(ctx, http.MethodPost, "/"+s.chunksIndex+"/_search", "application/json", raw, false)
	if err != nil {
		return nil, fmt.Errorf("opensearch recall: %w", err)
	}

	var parsed openSearchChunkSearchResponse
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("decode opensearch recall response: %w", err)
	}

	hits := make([]ports.Hit, 0, len(parsed.Hits.Hits))
	rank := 0
	for _, item := range parsed.Hits.Hits {
		if request.Threshold > 0 && item.Score < request.Threshold {
			continue
		}
		chunkID := item.Source.ChunkID
		if chunkID == "" {
			chunkID = item.ID
		}
		revision := item.Source.ChunkRevision
		if revision <= 0 {
			revision = 1
		}
		rank++
		hits = append(hits, ports.Hit{
			ChunkID:           chunkID,
			ChunkRevision:     revision,
			DocumentID:        item.Source.DocumentID,
			DocumentVersionID: item.Source.DocumentVersionID,
			KnowledgeBaseID:   item.Source.KnowledgeBaseID,
			ParentID:          item.Source.ParentID,
			Ordinal:           item.Source.Ordinal,
			Content:           item.Source.Content,
			ContentHash:       item.Source.ContentHash,
			HeadingPath:       item.Source.HeadingPath,
			PageNumber:        item.Source.PageNumber,
			SourcePath:        item.Source.SourcePath,
			Score:             item.Score,
			Rank:              rank,
			Channel:           ports.ChannelKeyword,
		})
	}
	return hits, nil
}

// buildChunkACLFilter translates B6-c/B6-d folder grants and D4 per-document
// source ACLs into OpenSearch bool.filter clauses with strict fail-closed
// semantics:
//   - Empty folder access grants deny that KB.
//   - When !Scope.BypassSourceACL, documents with source_acl_enforced=true are
//     excluded unless the KB is explicitly source-ACL-scoped AND the caller
//     matches either live AllowedDocumentIDsFunc results or indexed
//     allowed_principals tokens (user:<id>, department:<id>, group:<id>).
//   - If no requested KB yields an allowed predicate, denyAll=true short-circuits
//     without issuing any network request.
func (s *OpenSearchSearcher) buildChunkACLFilter(ctx context.Context, request ports.RecallRequest) (map[string]any, bool, error) {
	kbIDs := uniqueNonEmptyStrings(request.KnowledgeBaseIDs)
	if len(kbIDs) == 0 {
		return nil, true, nil
	}
	scope := request.Scope

	var sourceRestrictedKBs []string
	if !scope.BypassSourceACL {
		for _, kbID := range kbIDs {
			if scope.SourceACLRestrictedKBs[kbID] || scope.SourceACLOnlyKBs[kbID] {
				sourceRestrictedKBs = append(sourceRestrictedKBs, kbID)
			}
		}
	}

	var (
		sourceMatchClause map[string]any
		hasSourceMatch    bool
	)
	if len(sourceRestrictedKBs) > 0 {
		if s.allowedDocumentIDsFunc != nil {
			docIDs, err := s.allowedDocumentIDsFunc(
				ctx,
				request.TenantID,
				sourceRestrictedKBs,
				scope.SubjectID,
				scope.EffectiveDepartmentIDs,
				scope.EffectiveGroupIDs,
			)
			if err != nil {
				return nil, true, fmt.Errorf("opensearch resolve allowed documents: %w", err)
			}
			docIDs = uniqueNonEmptyStrings(docIDs)
			if len(docIDs) > 0 {
				sourceMatchClause = buildOpenSearchTermsFilter("document_id", docIDs)
				hasSourceMatch = true
			}
		} else {
			principals := callerPrincipalTokens(scope.SubjectID, scope.EffectiveDepartmentIDs, scope.EffectiveGroupIDs)
			if len(principals) > 0 {
				sourceMatchClause = map[string]any{"terms": map[string]any{"allowed_principals": principals}}
				hasSourceMatch = true
			}
		}
	}

	nonSourceEnforcedClause := map[string]any{
		"bool": map[string]any{
			"must_not": []map[string]any{
				{"term": map[string]any{"source_acl_enforced": true}},
			},
		},
	}

	var (
		fullKBs   []string
		predParts []map[string]any
	)
	for _, kbID := range kbIDs {
		sourceOnly := !scope.BypassSourceACL && scope.SourceACLOnlyKBs[kbID]
		sourceRestricted := !scope.BypassSourceACL && scope.SourceACLRestrictedKBs[kbID]
		folderAccess, folderRestricted := scope.FolderScopes[kbID]
		folderPred, hasFolder := buildOpenSearchFolderClause(folderAccess.FolderIDs, folderAccess.FolderPaths)

		switch {
		case sourceOnly:
			if !hasSourceMatch {
				continue
			}
			predParts = append(predParts, map[string]any{
				"bool": map[string]any{
					"filter": []map[string]any{
						{"term": map[string]any{"knowledge_base_id": kbID}},
						{"term": map[string]any{"source_acl_enforced": true}},
						sourceMatchClause,
					},
				},
			})

		case folderRestricted && sourceRestricted:
			var branches []map[string]any
			if hasFolder {
				branches = append(branches, map[string]any{
					"bool": map[string]any{
						"filter":   []map[string]any{folderPred},
						"must_not": []map[string]any{{"term": map[string]any{"source_acl_enforced": true}}},
					},
				})
			}
			if hasSourceMatch {
				branches = append(branches, map[string]any{
					"bool": map[string]any{
						"filter": []map[string]any{
							{"term": map[string]any{"source_acl_enforced": true}},
							sourceMatchClause,
						},
					},
				})
			}
			if len(branches) == 0 {
				continue
			}
			predParts = append(predParts, map[string]any{
				"bool": map[string]any{
					"filter":               []map[string]any{{"term": map[string]any{"knowledge_base_id": kbID}}},
					"should":               branches,
					"minimum_should_match": 1,
				},
			})

		case sourceRestricted:
			branches := []map[string]any{nonSourceEnforcedClause}
			if hasSourceMatch {
				branches = append(branches, map[string]any{
					"bool": map[string]any{
						"filter": []map[string]any{
							{"term": map[string]any{"source_acl_enforced": true}},
							sourceMatchClause,
						},
					},
				})
			}
			predParts = append(predParts, map[string]any{
				"bool": map[string]any{
					"filter":               []map[string]any{{"term": map[string]any{"knowledge_base_id": kbID}}},
					"should":               branches,
					"minimum_should_match": 1,
				},
			})

		case folderRestricted:
			if !hasFolder {
				continue
			}
			kbBool := map[string]any{
				"filter": []map[string]any{
					{"term": map[string]any{"knowledge_base_id": kbID}},
					folderPred,
				},
			}
			if !scope.BypassSourceACL {
				kbBool["must_not"] = []map[string]any{{"term": map[string]any{"source_acl_enforced": true}}}
			}
			predParts = append(predParts, map[string]any{"bool": kbBool})

		default:
			fullKBs = append(fullKBs, kbID)
		}
	}

	if len(fullKBs) > 0 {
		if scope.BypassSourceACL {
			predParts = append([]map[string]any{
				{"terms": map[string]any{"knowledge_base_id": fullKBs}},
			}, predParts...)
		} else {
			predParts = append([]map[string]any{
				{
					"bool": map[string]any{
						"filter":   []map[string]any{{"terms": map[string]any{"knowledge_base_id": fullKBs}}},
						"must_not": []map[string]any{{"term": map[string]any{"source_acl_enforced": true}}},
					},
				},
			}, predParts...)
		}
	}

	if len(predParts) == 0 {
		return nil, true, nil
	}
	if len(predParts) == 1 {
		return predParts[0], false, nil
	}
	return map[string]any{
		"bool": map[string]any{
			"should":               predParts,
			"minimum_should_match": 1,
		},
	}, false, nil
}

func buildOpenSearchTermsFilter(field string, values []string) map[string]any {
	if len(values) <= maxOpenSearchTermsBatch {
		return map[string]any{"terms": map[string]any{field: values}}
	}
	should := make([]map[string]any, 0, (len(values)+maxOpenSearchTermsBatch-1)/maxOpenSearchTermsBatch)
	for start := 0; start < len(values); start += maxOpenSearchTermsBatch {
		end := start + maxOpenSearchTermsBatch
		if end > len(values) {
			end = len(values)
		}
		should = append(should, map[string]any{"terms": map[string]any{field: values[start:end]}})
	}
	return map[string]any{
		"bool": map[string]any{
			"should":               should,
			"minimum_should_match": 1,
		},
	}
}

func buildOpenSearchFolderClause(folderIDs, folderPaths []string) (map[string]any, bool) {
	ids := uniqueNonEmptyStrings(folderIDs)
	if len(ids) > 0 {
		return map[string]any{"terms": map[string]any{"folder_id": ids}}, true
	}
	paths := uniqueNonEmptyStrings(folderPaths)
	if len(paths) == 0 {
		return nil, false
	}
	should := make([]map[string]any, 0, len(paths))
	for _, p := range paths {
		if strings.HasSuffix(p, "/") {
			should = append(should, map[string]any{
				"prefix": map[string]any{"folder_path": p},
			})
			continue
		}
		should = append(should,
			map[string]any{"term": map[string]any{"folder_path": p}},
			map[string]any{"prefix": map[string]any{"folder_path": p + "/"}},
		)
	}
	if len(should) == 1 {
		return should[0], true
	}
	return map[string]any{
		"bool": map[string]any{
			"should":               should,
			"minimum_should_match": 1,
		},
	}, true
}

func callerPrincipalTokens(subjectID string, deptIDs, groupIDs []string) []string {
	var tokens []string
	seen := make(map[string]struct{})
	add := func(prefix, id string) {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			return
		}
		tok := prefix + ":" + trimmed
		if _, dup := seen[tok]; dup {
			return
		}
		seen[tok] = struct{}{}
		tokens = append(tokens, tok)
	}
	add("user", subjectID)
	for _, id := range deptIDs {
		add("department", id)
	}
	for _, id := range groupIDs {
		add("group", id)
	}
	sort.Strings(tokens)
	return tokens
}

// SearchKnowledgeKeyword executes BM25 recall against `<prefix>_knowledge`.
// When KnowledgeACLVersionFunc is configured, it resolves the active KB
// acl_version (failing closed on error) and pushes down an `acl_version` term
// filter into OpenSearch bool.filter.
func (s *OpenSearchSearcher) SearchKnowledgeKeyword(ctx context.Context, tenantID, kbID, query string, limit int) ([]KnowledgeKeywordHit, error) {
	terms := ExtractSearchTerms(query)
	kbID = strings.TrimSpace(kbID)
	if len(terms) == 0 || kbID == "" || limit <= 0 {
		return nil, nil
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("knowledge opensearch recall: tenant id is required")
	}
	if s.knowledgeACLVersionFunc != nil {
		resolved, found, err := s.knowledgeACLVersionFunc(ctx, tenantID, kbID)
		if err != nil {
			return nil, fmt.Errorf("knowledge opensearch resolve acl version: %w", err)
		}
		if !found || resolved <= 0 {
			return nil, nil
		}
		return s.SearchKnowledgeKeywordWithACLVersion(ctx, tenantID, kbID, query, limit, resolved)
	}
	return s.SearchKnowledgeKeywordWithACLVersion(ctx, tenantID, kbID, query, limit, 0)
}

// SearchKnowledgeKeywordWithACLVersion executes BM25 recall against
// `<prefix>_knowledge` and pushes down an `acl_version` filter when
// aclVersion > 0 so stale knowledge records are excluded inside OpenSearch.
func (s *OpenSearchSearcher) SearchKnowledgeKeywordWithACLVersion(ctx context.Context, tenantID, kbID, query string, limit int, aclVersion int64) ([]KnowledgeKeywordHit, error) {
	terms := ExtractSearchTerms(query)
	kbID = strings.TrimSpace(kbID)
	if len(terms) == 0 || kbID == "" || limit <= 0 {
		return nil, nil
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("knowledge opensearch recall: tenant id is required")
	}

	filters := []map[string]any{
		{"term": map[string]any{"tenant_id": tenantID}},
		{"term": map[string]any{"knowledge_base_id": kbID}},
		{"term": map[string]any{"status": status.Active}},
	}
	if aclVersion > 0 {
		filters = append(filters, map[string]any{
			"term": map[string]any{"acl_version": aclVersion},
		})
	}

	body := map[string]any{
		"size": limit,
		"query": map[string]any{
			"bool": map[string]any{
				"must": []map[string]any{
					{
						"multi_match": map[string]any{
							"query":    strings.Join(terms, " "),
							"fields":   []string{"title^2.0", "content"},
							"type":     "best_fields",
							"operator": "or",
						},
					},
				},
				"filter": filters,
			},
		},
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode knowledge opensearch request: %w", err)
	}

	respBytes, err := s.doJSON(ctx, http.MethodPost, "/"+s.knowledgeIndex+"/_search", "application/json", raw, false)
	if err != nil {
		return nil, fmt.Errorf("knowledge opensearch recall: %w", err)
	}

	var parsed openSearchKnowledgeSearchResponse
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("decode knowledge opensearch response: %w", err)
	}

	hits := make([]KnowledgeKeywordHit, 0, len(parsed.Hits.Hits))
	for _, item := range parsed.Hits.Hits {
		pageID := item.Source.PageID
		if pageID == "" {
			pageID = item.ID
		}
		hits = append(hits, KnowledgeKeywordHit{
			PageID:          pageID,
			VersionID:       item.Source.VersionID,
			KnowledgeBaseID: item.Source.KnowledgeBaseID,
			Title:           item.Source.Title,
			Content:         item.Source.Content,
			Score:           item.Score,
		})
	}
	return hits, nil
}

// IndexChunks bulk-upserts chunk documents into `<prefix>_chunks` using the
// OpenSearch NDJSON `_bulk` API in bounded batches.
func (s *OpenSearchSearcher) IndexChunks(ctx context.Context, chunks []IndexableChunk) error {
	if len(chunks) == 0 {
		return nil
	}
	for _, chunk := range chunks {
		if strings.TrimSpace(chunk.ChunkID) == "" {
			return fmt.Errorf("opensearch index chunks: chunk_id is required")
		}
		if strings.TrimSpace(chunk.TenantID) == "" {
			return fmt.Errorf("opensearch index chunks: chunk %s missing tenant_id", chunk.ChunkID)
		}
	}

	for start := 0; start < len(chunks); start += maxOpenSearchBulkBatch {
		end := min(start+maxOpenSearchBulkBatch, len(chunks))
		var ndjson bytes.Buffer
		for _, chunk := range chunks[start:end] {
			action, err := json.Marshal(map[string]any{
				"index": map[string]any{
					"_index": s.chunksIndex,
					"_id":    chunk.ChunkID,
				},
			})
			if err != nil {
				return fmt.Errorf("encode bulk action: %w", err)
			}
			doc, err := json.Marshal(chunk)
			if err != nil {
				return fmt.Errorf("encode chunk %s: %w", chunk.ChunkID, err)
			}
			ndjson.Write(action)
			ndjson.WriteByte('\n')
			ndjson.Write(doc)
			ndjson.WriteByte('\n')
		}
		if err := s.execBulk(ctx, s.chunksIndex, ndjson.Bytes()); err != nil {
			return err
		}
	}
	return nil
}

// IndexKnowledgeRecords bulk-upserts published wiki pages into
// `<prefix>_knowledge`.
func (s *OpenSearchSearcher) IndexKnowledgeRecords(ctx context.Context, records []IndexableKnowledgeRecord) error {
	if len(records) == 0 {
		return nil
	}
	for _, rec := range records {
		if strings.TrimSpace(rec.PageID) == "" {
			return fmt.Errorf("opensearch index knowledge: page_id is required")
		}
		if strings.TrimSpace(rec.TenantID) == "" {
			return fmt.Errorf("opensearch index knowledge: page %s missing tenant_id", rec.PageID)
		}
	}
	for start := 0; start < len(records); start += maxOpenSearchBulkBatch {
		end := min(start+maxOpenSearchBulkBatch, len(records))
		var ndjson bytes.Buffer
		for _, rec := range records[start:end] {
			action, err := json.Marshal(map[string]any{
				"index": map[string]any{
					"_index": s.knowledgeIndex,
					"_id":    rec.PageID,
				},
			})
			if err != nil {
				return fmt.Errorf("encode knowledge bulk action: %w", err)
			}
			doc, err := json.Marshal(rec)
			if err != nil {
				return fmt.Errorf("encode knowledge page %s: %w", rec.PageID, err)
			}
			ndjson.Write(action)
			ndjson.WriteByte('\n')
			ndjson.Write(doc)
			ndjson.WriteByte('\n')
		}
		if err := s.execBulk(ctx, s.knowledgeIndex, ndjson.Bytes()); err != nil {
			return err
		}
	}
	return nil
}

func (s *OpenSearchSearcher) execBulk(ctx context.Context, indexName string, ndjson []byte) error {
	return s.doRequest(ctx, http.MethodPost, "/"+indexName+"/_bulk", "application/x-ndjson", ndjson, "opensearch bulk "+indexName, func(statusCode int, respBytes []byte) error {
		if statusCode < 200 || statusCode >= 300 {
			return resilience.ProviderStatusError(statusCode, truncateSnippet(respBytes))
		}
		var parsed openSearchBulkResponse
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			return fmt.Errorf("decode opensearch bulk response: %w", err)
		}
		if !parsed.Errors {
			return nil
		}
		for _, entry := range parsed.Items {
			for op, detail := range entry {
				if detail.Error != nil {
					msg := fmt.Sprintf("opensearch bulk %s failed for id=%s status=%d type=%s reason=%s",
						op, detail.ID, detail.Status, detail.Error.Type, detail.Error.Reason)
					return resilience.ProviderStatusError(detail.Status, msg)
				}
			}
		}
		return fmt.Errorf("opensearch bulk index %s reported errors without item details", indexName)
	})
}

// DeleteDocumentVersion deletes all chunks for (tenantID, versionID) from
// `<prefix>_chunks` using `_delete_by_query`. Both tenantID and versionID are
// strictly required so cross-tenant deletion is impossible.
func (s *OpenSearchSearcher) DeleteDocumentVersion(ctx context.Context, tenantID, versionID string) error {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return fmt.Errorf("opensearch delete version: tenant id is required")
	}
	versionID = strings.TrimSpace(versionID)
	if versionID == "" {
		return fmt.Errorf("opensearch delete version: version id is required")
	}
	payload, err := json.Marshal(map[string]any{
		"query": map[string]any{
			"bool": map[string]any{
				"filter": []map[string]any{
					{"term": map[string]any{"tenant_id": tenantID}},
					{"term": map[string]any{"document_version_id": versionID}},
				},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("encode opensearch delete_by_query: %w", err)
	}
	respBytes, err := s.doJSON(ctx, http.MethodPost, "/"+s.chunksIndex+"/_delete_by_query?conflicts=proceed", "application/json", payload, true)
	if err != nil {
		return fmt.Errorf("opensearch delete version %s: %w", versionID, err)
	}
	if len(respBytes) == 0 {
		return nil
	}
	var parsed openSearchDeleteByQueryResponse
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return fmt.Errorf("decode opensearch delete_by_query response: %w", err)
	}
	if len(parsed.Failures) > 0 {
		return fmt.Errorf("opensearch delete version %s had %d failure(s)", versionID, len(parsed.Failures))
	}
	return nil
}

// DeleteKnowledgeRecords deletes published wiki page documents for (tenantID, pageIDs)
// from `<prefix>_knowledge` using `_delete_by_query`. TenantID is strictly required
// so cross-tenant deletion is impossible.
func (s *OpenSearchSearcher) DeleteKnowledgeRecords(ctx context.Context, tenantID string, pageIDs []string) error {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return fmt.Errorf("opensearch delete knowledge records: tenant id is required")
	}
	ids := uniqueNonEmptyStrings(pageIDs)
	if len(ids) == 0 {
		return nil
	}
	for start := 0; start < len(ids); start += maxOpenSearchTermsBatch {
		end := min(start+maxOpenSearchTermsBatch, len(ids))
		payload, err := json.Marshal(map[string]any{
			"query": map[string]any{
				"bool": map[string]any{
					"filter": []map[string]any{
						{"term": map[string]any{"tenant_id": tenantID}},
						{"terms": map[string]any{"page_id": ids[start:end]}},
					},
				},
			},
		})
		if err != nil {
			return fmt.Errorf("encode opensearch delete knowledge records: %w", err)
		}
		respBytes, err := s.doJSON(ctx, http.MethodPost, "/"+s.knowledgeIndex+"/_delete_by_query?conflicts=proceed", "application/json", payload, true)
		if err != nil {
			return fmt.Errorf("opensearch delete knowledge records: %w", err)
		}
		if len(respBytes) == 0 {
			continue
		}
		var parsed openSearchDeleteByQueryResponse
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			return fmt.Errorf("decode opensearch delete knowledge response: %w", err)
		}
		if len(parsed.Failures) > 0 {
			return fmt.Errorf("opensearch delete knowledge records had %d failure(s)", len(parsed.Failures))
		}
	}
	return nil
}

// DeleteKnowledgeBase deletes all documents belonging to (tenantID,
// knowledgeBaseID) from both `<prefix>_chunks` and `<prefix>_knowledge` using
// `_delete_by_query?conflicts=proceed`. Both tenantID and knowledgeBaseID are
// strictly required (fail closed).
func (s *OpenSearchSearcher) DeleteKnowledgeBase(ctx context.Context, tenantID, knowledgeBaseID string) error {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return fmt.Errorf("opensearch delete knowledge base: tenant id is required")
	}
	knowledgeBaseID = strings.TrimSpace(knowledgeBaseID)
	if knowledgeBaseID == "" {
		return fmt.Errorf("opensearch delete knowledge base: knowledge base id is required")
	}
	payload, err := json.Marshal(map[string]any{
		"query": map[string]any{
			"bool": map[string]any{
				"filter": []map[string]any{
					{"term": map[string]any{"tenant_id": tenantID}},
					{"term": map[string]any{"knowledge_base_id": knowledgeBaseID}},
				},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("encode opensearch delete knowledge base: %w", err)
	}
	var errs []error
	for _, indexName := range []string{s.chunksIndex, s.knowledgeIndex} {
		respBytes, err := s.doJSON(ctx, http.MethodPost, "/"+indexName+"/_delete_by_query?conflicts=proceed", "application/json", payload, true)
		if err != nil {
			errs = append(errs, fmt.Errorf("opensearch delete knowledge base %s in %s: %w", knowledgeBaseID, indexName, err))
			continue
		}
		if len(respBytes) == 0 {
			continue
		}
		var parsed openSearchDeleteByQueryResponse
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			errs = append(errs, fmt.Errorf("decode opensearch delete knowledge base response in %s: %w", indexName, err))
			continue
		}
		if len(parsed.Failures) > 0 {
			errs = append(errs, fmt.Errorf("opensearch delete knowledge base %s in %s had %d failure(s)", knowledgeBaseID, indexName, len(parsed.Failures)))
		}
	}
	return errors.Join(errs...)
}

// UpdateFolderPathPrefix rewrites the leading folder_path prefix for every
// chunk under (tenantID, knowledgeBaseID, oldPrefix) in `<prefix>_chunks` using
// a single parameterized `_update_by_query?conflicts=proceed` call.
func (s *OpenSearchSearcher) UpdateFolderPathPrefix(ctx context.Context, tenantID, knowledgeBaseID, oldPrefix, newPrefix string) error {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return fmt.Errorf("opensearch update folder path prefix: tenant id is required")
	}
	knowledgeBaseID = strings.TrimSpace(knowledgeBaseID)
	if knowledgeBaseID == "" {
		return fmt.Errorf("opensearch update folder path prefix: knowledge base id is required")
	}
	oldPrefix = strings.TrimSpace(oldPrefix)
	if !strings.HasPrefix(oldPrefix, "/") || !strings.HasSuffix(oldPrefix, "/") || oldPrefix == "/" {
		return fmt.Errorf("opensearch update folder path prefix: old prefix %q must be a non-root slash-bounded folder path", oldPrefix)
	}
	newPrefix = strings.TrimSpace(newPrefix)
	if !strings.HasPrefix(newPrefix, "/") || !strings.HasSuffix(newPrefix, "/") {
		return fmt.Errorf("opensearch update folder path prefix: new prefix %q must be a slash-bounded folder path", newPrefix)
	}
	if oldPrefix == newPrefix {
		return nil
	}
	oldTrimmed := strings.TrimSuffix(oldPrefix, "/")
	newTrimmed := strings.TrimSuffix(newPrefix, "/")
	payload, err := json.Marshal(map[string]any{
		"query": map[string]any{
			"bool": map[string]any{
				"filter": []map[string]any{
					{"term": map[string]any{"tenant_id": tenantID}},
					{"term": map[string]any{"knowledge_base_id": knowledgeBaseID}},
					{
						"bool": map[string]any{
							"should": []map[string]any{
								{"term": map[string]any{"folder_path": oldTrimmed}},
								{"prefix": map[string]any{"folder_path": oldPrefix}},
							},
							"minimum_should_match": 1,
						},
					},
				},
			},
		},
		"script": map[string]any{
			"lang":   "painless",
			"source": "if (ctx._source.folder_path != null && ctx._source.folder_path.startsWith(params.old_prefix)) { ctx._source.folder_path = params.new_prefix + ctx._source.folder_path.substring(params.old_prefix.length()); } else if (ctx._source.folder_path != null && ctx._source.folder_path.equals(params.old_exact)) { ctx._source.folder_path = params.new_exact; } else { ctx.op = 'noop'; }",
			"params": map[string]any{
				"old_prefix": oldPrefix,
				"new_prefix": newPrefix,
				"old_exact":  oldTrimmed,
				"new_exact":  newTrimmed,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("encode opensearch update_by_query: %w", err)
	}
	respBytes, err := s.doJSON(ctx, http.MethodPost, "/"+s.chunksIndex+"/_update_by_query?conflicts=proceed", "application/json", payload, true)
	if err != nil {
		return fmt.Errorf("opensearch update folder path prefix: %w", err)
	}
	if len(respBytes) == 0 {
		return nil
	}
	var parsed openSearchUpdateByQueryResponse
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return fmt.Errorf("decode opensearch update_by_query response: %w", err)
	}
	if parsed.VersionConflicts > 0 {
		return fmt.Errorf("opensearch update folder path prefix had %d version conflict(s)", parsed.VersionConflicts)
	}
	if len(parsed.Failures) > 0 {
		return fmt.Errorf("opensearch update folder path prefix had %d failure(s)", len(parsed.Failures))
	}
	return nil
}

// EnsureIndexes idempotently creates `<prefix>_chunks` and `<prefix>_knowledge`
// with CJK-aware analysis settings and explicit keyword/text/boolean mappings.
func (s *OpenSearchSearcher) EnsureIndexes(ctx context.Context) error {
	cjkSettings := map[string]any{
		"analysis": map[string]any{
			"analyzer": map[string]any{
				"rag_cjk": map[string]any{
					"type":      "custom",
					"tokenizer": "standard",
					"filter":    []string{"cjk_width", "lowercase", "cjk_bigram"},
				},
			},
		},
	}
	chunksMapping := map[string]any{
		"settings": cjkSettings,
		"mappings": map[string]any{
			"properties": map[string]any{
				"chunk_id":            map[string]any{"type": "keyword"},
				"chunk_revision":      map[string]any{"type": "integer"},
				"tenant_id":           map[string]any{"type": "keyword"},
				"knowledge_base_id":   map[string]any{"type": "keyword"},
				"document_id":         map[string]any{"type": "keyword"},
				"document_version_id": map[string]any{"type": "keyword"},
				"parent_id":           map[string]any{"type": "keyword"},
				"ordinal":             map[string]any{"type": "integer"},
				"content":             map[string]any{"type": "text", "analyzer": "rag_cjk"},
				"content_hash":        map[string]any{"type": "keyword"},
				"heading_path":        map[string]any{"type": "text", "analyzer": "rag_cjk"},
				"page_number":         map[string]any{"type": "integer"},
				"source_path":         map[string]any{"type": "keyword"},
				"status":              map[string]any{"type": "keyword"},
				"folder_id":           map[string]any{"type": "keyword"},
				"folder_path":         map[string]any{"type": "keyword"},
				"tag_ids":             map[string]any{"type": "keyword"},
				"source_acl_enforced": map[string]any{"type": "boolean"},
				"allowed_principals":  map[string]any{"type": "keyword"},
			},
		},
	}
	knowledgeMapping := map[string]any{
		"settings": cjkSettings,
		"mappings": map[string]any{
			"properties": map[string]any{
				"page_id":           map[string]any{"type": "keyword"},
				"version_id":        map[string]any{"type": "keyword"},
				"tenant_id":         map[string]any{"type": "keyword"},
				"knowledge_base_id": map[string]any{"type": "keyword"},
				"title":             map[string]any{"type": "text", "analyzer": "rag_cjk"},
				"content":           map[string]any{"type": "text", "analyzer": "rag_cjk"},
				"acl_version":       map[string]any{"type": "long"},
				"status":            map[string]any{"type": "keyword"},
			},
		},
	}
	if err := s.ensureSingleIndex(ctx, s.chunksIndex, chunksMapping); err != nil {
		return err
	}
	return s.ensureSingleIndex(ctx, s.knowledgeIndex, knowledgeMapping)
}

func (s *OpenSearchSearcher) ensureSingleIndex(ctx context.Context, indexName string, mapping map[string]any) error {
	payload, err := json.Marshal(mapping)
	if err != nil {
		return fmt.Errorf("encode mapping for %s: %w", indexName, err)
	}
	return s.doRequest(ctx, http.MethodPut, "/"+indexName, "application/json", payload, "opensearch ensure index "+indexName, func(statusCode int, body []byte) error {
		if statusCode >= 200 && statusCode < 300 {
			return nil
		}
		if statusCode == http.StatusBadRequest && strings.Contains(string(body), "resource_already_exists_exception") {
			return nil
		}
		return resilience.ProviderStatusError(statusCode, truncateSnippet(body))
	})
}

func (s *OpenSearchSearcher) doJSON(ctx context.Context, method, path, contentType string, payload []byte, allowNotFound bool) ([]byte, error) {
	var result []byte
	err := s.doRequest(ctx, method, path, contentType, payload, "opensearch http request", func(statusCode int, body []byte) error {
		if allowNotFound && statusCode == http.StatusNotFound {
			result = nil
			return nil
		}
		if statusCode < 200 || statusCode >= 300 {
			return resilience.ProviderStatusError(statusCode, truncateSnippet(body))
		}
		result = body
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *OpenSearchSearcher) doRequest(
	ctx context.Context,
	method, path, contentType string,
	payload []byte,
	opLabel string,
	handle func(statusCode int, body []byte) error,
) error {
	return s.guard.Do(ctx, func(attemptCtx context.Context) error {
		endpoint := s.pickEndpoint()
		var bodyReader io.Reader
		if len(payload) > 0 {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(attemptCtx, method, endpoint+path, bodyReader)
		if err != nil {
			return fmt.Errorf("build %s: %w", opLabel, err)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		s.applyAuth(req)

		resp, err := s.client.Do(req)
		if err != nil {
			if attemptCtx.Err() != nil {
				return attemptCtx.Err()
			}
			if errors.Is(err, apperror.ErrEgressDenied) {
				return err
			}
			return resilience.Retryable(fmt.Errorf("%s: %w", opLabel, err))
		}
		defer resp.Body.Close()

		body, err := readBoundedOpenSearchBody(resp.Body)
		if err != nil {
			if attemptCtx.Err() != nil {
				return attemptCtx.Err()
			}
			if errors.Is(err, errOpenSearchResponseTooLarge) {
				return fmt.Errorf("read %s response: %w", opLabel, err)
			}
			return resilience.Retryable(fmt.Errorf("read %s response: %w", opLabel, err))
		}
		return handle(resp.StatusCode, body)
	})
}

func (s *OpenSearchSearcher) pickEndpoint() string {
	idx := s.nextEndpoint.Add(1) - 1
	return s.endpoints[int(idx%uint64(len(s.endpoints)))]
}

func (s *OpenSearchSearcher) applyAuth(req *http.Request) {
	if s.apiKey != "" {
		if strings.HasPrefix(s.apiKey, "ApiKey ") || strings.HasPrefix(s.apiKey, "Bearer ") {
			req.Header.Set("Authorization", s.apiKey)
		} else {
			req.Header.Set("Authorization", "ApiKey "+s.apiKey)
		}
		return
	}
	if s.username != "" || s.password != "" {
		req.SetBasicAuth(s.username, s.password)
	}
}

var errOpenSearchResponseTooLarge = errors.New("opensearch response exceeded size limit")

func readBoundedOpenSearchBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxOpenSearchResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxOpenSearchResponseBytes {
		return nil, fmt.Errorf("%w (%d bytes)", errOpenSearchResponseTooLarge, maxOpenSearchResponseBytes)
	}
	return body, nil
}

func truncateSnippet(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > maxOpenSearchErrorSnippet {
		return s[:maxOpenSearchErrorSnippet] + "..."
	}
	return s
}

type openSearchChunkSearchResponse struct {
	Hits struct {
		Hits []struct {
			ID     string         `json:"_id"`
			Score  float64        `json:"_score"`
			Source IndexableChunk `json:"_source"`
		} `json:"hits"`
	} `json:"hits"`
}

type openSearchKnowledgeSearchResponse struct {
	Hits struct {
		Hits []struct {
			ID     string                   `json:"_id"`
			Score  float64                  `json:"_score"`
			Source IndexableKnowledgeRecord `json:"_source"`
		} `json:"hits"`
	} `json:"hits"`
}

type openSearchBulkResponse struct {
	Errors bool                                  `json:"errors"`
	Items  []map[string]openSearchBulkItemResult `json:"items"`
}

type openSearchBulkItemResult struct {
	ID     string               `json:"_id"`
	Status int                  `json:"status"`
	Error  *openSearchItemError `json:"error,omitempty"`
}

type openSearchItemError struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
}

type openSearchDeleteByQueryResponse struct {
	Deleted  int64             `json:"deleted"`
	Failures []json.RawMessage `json:"failures"`
}

type openSearchUpdateByQueryResponse struct {
	Updated          int64             `json:"updated"`
	VersionConflicts int64             `json:"version_conflicts"`
	Failures         []json.RawMessage `json:"failures"`
}
