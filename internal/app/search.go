package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/evidenceindex"
	"github.com/hzc19970630/rag-platform/internal/platform/search"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"gorm.io/gorm"
)

// evidenceIndexStore combines the ingestion write port, transactional chunk
// embedding writes, and managed embedding migration variant writes. Both the
// primary PostgreSQL writer and the OpenSearch MultiWriter satisfy it.
type evidenceIndexStore interface {
	ingestion.EvidenceIndexWriter
	ingestion.TxEmbeddingWriter
	variantSink
}

var (
	_ evidenceIndexStore                           = (*evidenceindex.Writer)(nil)
	_ evidenceIndexStore                           = (*evidenceindex.MultiWriter)(nil)
	_ knowledgeprojection.KnowledgeKeywordSearcher = knowledgeSearchAdapter{}
	_ knowledgeprojection.KnowledgeIndexWriter     = knowledgeIndexWriterAdapter{}
)

type searchWiring struct {
	backend         string
	keyword         retrieval.KeywordSearcher
	knowledge       knowledgeprojection.KnowledgeKeywordSearcher
	knowledgeWriter knowledgeprojection.KnowledgeIndexWriter
	index           evidenceIndexStore
	openSearch      *search.OpenSearchSearcher
}

// knowledgeIndexWriterAdapter bridges knowledgeprojection wiki lifecycle
// mutations into OpenSearch's `<prefix>_knowledge` index so platform search
// adapters never import internal/knowledgeprojection.
type knowledgeIndexWriterAdapter struct {
	inner *search.OpenSearchSearcher
}

func (a knowledgeIndexWriterAdapter) IndexKnowledgeRecords(ctx context.Context, records []knowledgeprojection.KnowledgeIndexEntry) error {
	if a.inner == nil || len(records) == 0 {
		return nil
	}
	converted := make([]search.IndexableKnowledgeRecord, len(records))
	for i, rec := range records {
		converted[i] = search.IndexableKnowledgeRecord{
			PageID:          rec.PageID,
			VersionID:       rec.VersionID,
			TenantID:        rec.TenantID,
			KnowledgeBaseID: rec.KnowledgeBaseID,
			Title:           rec.Title,
			Content:         rec.Content,
			ACLVersion:      rec.ACLVersion,
			Status:          rec.Status,
		}
	}
	return a.inner.IndexKnowledgeRecords(ctx, converted)
}

func (a knowledgeIndexWriterAdapter) DeleteKnowledgeRecords(ctx context.Context, tenantID string, pageIDs []string) error {
	if a.inner == nil || len(pageIDs) == 0 {
		return nil
	}
	return a.inner.DeleteKnowledgeRecords(ctx, tenantID, pageIDs)
}

// knowledgeSearchAdapter bridges search.KnowledgeKeywordSearcher hits into the
// knowledgeprojection domain type so platform search adapters stay decoupled
// from internal/knowledgeprojection.
type knowledgeSearchAdapter struct {
	inner search.KnowledgeKeywordSearcher
}

func (a knowledgeSearchAdapter) SearchKnowledgeKeyword(ctx context.Context, tenantID, knowledgeBaseID, query string, limit int) ([]knowledgeprojection.KnowledgeHit, error) {
	if a.inner == nil {
		return nil, nil
	}
	hits, err := a.inner.SearchKnowledgeKeyword(ctx, tenantID, knowledgeBaseID, query, limit)
	if err != nil {
		return nil, err
	}
	result := make([]knowledgeprojection.KnowledgeHit, len(hits))
	for i, hit := range hits {
		result[i] = knowledgeprojection.KnowledgeHit{
			PageID:          hit.PageID,
			VersionID:       hit.VersionID,
			KnowledgeBaseID: hit.KnowledgeBaseID,
			Title:           hit.Title,
			Content:         hit.Content,
			Score:           hit.Score,
		}
	}
	return result, nil
}

func buildSearchBackendConfig(cfg config.SearchConfig, guard *egress.Guard) search.BackendConfig {
	backend := cfg.NormalizedBackend()
	timeout := time.Duration(cfg.OpenSearchTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(config.DefaultOpenSearchTimeoutSec) * time.Second
	}
	prefix := strings.TrimSpace(cfg.OpenSearchIndexPrefix)
	if prefix == "" {
		prefix = config.DefaultOpenSearchIndexPrefix
	}
	searchCfg := search.BackendConfig{
		Backend: backend,
		OpenSearch: search.OpenSearchOptions{
			Endpoints:   append([]string(nil), cfg.OpenSearchEndpoints...),
			IndexPrefix: prefix,
			Username:    cfg.OpenSearchUsername,
			Password:    cfg.OpenSearchPassword,
			APIKey:      cfg.OpenSearchAPIKey,
			Timeout:     timeout,
		},
	}
	if backend == search.BackendOpenSearch && guard != nil {
		searchCfg.OpenSearch.HTTPClient = guard.HTTPClient(timeout)
	}
	return searchCfg
}

// buildKeywordSearchers wires Pillar B pluggable keyword searchers for both
// Evidence retrieval and Knowledge Index recall, and wraps the PostgreSQL
// evidence index writer in MultiWriter when OpenSearch is active.
func buildKeywordSearchers(cfg config.SearchConfig, db *gorm.DB, guard *egress.Guard) (searchWiring, error) {
	searchCfg := buildSearchBackendConfig(cfg, guard)
	if searchCfg.Backend == search.BackendOpenSearch && db != nil {
		searchCfg.OpenSearch.AllowedDocumentIDsFunc = newOpenSearchAllowedDocumentsFunc(db)
		searchCfg.OpenSearch.KnowledgeACLVersionFunc = newOpenSearchKnowledgeACLVersionFunc(db)
	}
	keywordSearcher, err := search.NewKeywordSearcher(searchCfg, db)
	if err != nil {
		return searchWiring{}, fmt.Errorf("initialize keyword searcher (%s): %w", searchCfg.Backend, err)
	}
	var knowledgeRaw search.KnowledgeKeywordSearcher
	var openSearchClient *search.OpenSearchSearcher
	if client, ok := keywordSearcher.(*search.OpenSearchSearcher); ok {
		openSearchClient = client
		knowledgeRaw = client
	} else {
		knowledgeRaw, err = search.NewKnowledgeKeywordSearcher(searchCfg, db)
		if err != nil {
			return searchWiring{}, fmt.Errorf("initialize knowledge keyword searcher (%s): %w", searchCfg.Backend, err)
		}
	}
	pgWriter := evidenceindex.New(db)
	var indexStore evidenceIndexStore = pgWriter
	var knowledgeWriter knowledgeprojection.KnowledgeIndexWriter
	if searchCfg.Backend == search.BackendOpenSearch && openSearchClient != nil {
		indexStore = evidenceindex.NewMultiWriter(pgWriter, openSearchClient)
		knowledgeWriter = knowledgeIndexWriterAdapter{inner: openSearchClient}
	}
	return searchWiring{
		backend:         searchCfg.Backend,
		keyword:         keywordSearcher,
		knowledge:       knowledgeSearchAdapter{inner: knowledgeRaw},
		knowledgeWriter: knowledgeWriter,
		index:           indexStore,
		openSearch:      openSearchClient,
	}, nil
}

// ensureOpenSearchIndexes creates the chunks and knowledge indexes on startup
// when SEARCH_BACKEND=opensearch so misconfigured clusters fail fast.
func ensureOpenSearchIndexes(ctx context.Context, wiring searchWiring) error {
	if wiring.backend != search.BackendOpenSearch || wiring.openSearch == nil {
		return nil
	}
	if err := wiring.openSearch.EnsureIndexes(ctx); err != nil {
		return fmt.Errorf("ensure opensearch indexes: %w", err)
	}
	return nil
}

// newOpenSearchAllowedDocumentsFunc resolves live D4 source-ACL-enforced
// document IDs from PostgreSQL so OpenSearch recall never relies on stale
// denormalized ACL tokens after membership or group changes.
func newOpenSearchAllowedDocumentsFunc(db *gorm.DB) search.OpenSearchAllowedDocumentsFunc {
	if db == nil {
		return nil
	}
	return func(ctx context.Context, tenantID string, kbIDs []string, subjectID string, departmentIDs, groupIDs []string) ([]string, error) {
		tenantID = strings.TrimSpace(tenantID)
		if tenantID == "" || len(kbIDs) == 0 {
			return nil, nil
		}
		var clauses []string
		var args []any
		if trimmed := strings.TrimSpace(subjectID); trimmed != "" {
			clauses = append(clauses, "(dsa.principal_type = 'user' AND dsa.principal_id = ?)")
			args = append(args, trimmed)
		}
		if len(departmentIDs) > 0 {
			clauses = append(clauses, "(dsa.principal_type = 'department' AND dsa.principal_id IN ?)")
			args = append(args, departmentIDs)
		}
		if len(groupIDs) > 0 {
			clauses = append(clauses, "(dsa.principal_type = 'group' AND dsa.principal_id IN ?)")
			args = append(args, groupIDs)
		}
		if len(clauses) == 0 {
			return nil, nil
		}
		query := `SELECT DISTINCT dsa.document_id
FROM document_source_acls dsa
JOIN documents d ON d.id = dsa.document_id AND d.tenant_id = dsa.tenant_id
WHERE dsa.tenant_id = ?
  AND d.knowledge_base_id IN ?
  AND d.deleted_at IS NULL
  AND d.source_acl_enforced = ?
  AND (` + strings.Join(clauses, " OR ") + `)`
		fullArgs := make([]any, 0, 3+len(args))
		fullArgs = append(fullArgs, tenantID, kbIDs, true)
		fullArgs = append(fullArgs, args...)
		var docIDs []string
		if err := tenantdb.InTx(ctx, db, tenantID, func(tx *gorm.DB) error {
			return tx.Raw(query, fullArgs...).Scan(&docIDs).Error
		}); err != nil {
			return nil, fmt.Errorf("resolve opensearch allowed documents: %w", err)
		}
		return docIDs, nil
	}
}

// newOpenSearchKnowledgeACLVersionFunc resolves the live knowledge_bases.acl_version
// from PostgreSQL so OpenSearch wiki keyword search never returns stale ACL documents
// or queries OpenSearch for missing/deleted knowledge bases.
func newOpenSearchKnowledgeACLVersionFunc(db *gorm.DB) search.OpenSearchKnowledgeACLVersionFunc {
	if db == nil {
		return nil
	}
	return func(ctx context.Context, tenantID, kbID string) (int64, bool, error) {
		tenantID = strings.TrimSpace(tenantID)
		kbID = strings.TrimSpace(kbID)
		if tenantID == "" || kbID == "" {
			return 0, false, nil
		}
		var aclVersion int64
		var found bool
		if err := tenantdb.InTx(ctx, db, tenantID, func(tx *gorm.DB) error {
			res := tx.Raw(
				`SELECT COALESCE(acl_version, 0) FROM knowledge_bases WHERE tenant_id = ? AND id = ? LIMIT 1`,
				tenantID, kbID,
			).Scan(&aclVersion)
			if res.Error != nil {
				return res.Error
			}
			found = res.RowsAffected > 0
			return nil
		}); err != nil {
			return 0, false, fmt.Errorf("resolve opensearch knowledge acl version: %w", err)
		}
		if !found {
			return 0, false, nil
		}
		return aclVersion, true, nil
	}
}
