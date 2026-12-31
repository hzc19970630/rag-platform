package knowledgeprojection

import (
	"context"

	"github.com/hzc19970630/rag-platform/internal/contracts/model"
)

// Chatter is the shared generation port.
type Chatter = model.Chatter

// KnowledgeKeywordSearcher decouples Wiki keyword/BM25 recall from a specific
// full-text backend (such as ParadeDB), allowing pluggable search engines to
// serve Knowledge Index lexical recall.
type KnowledgeKeywordSearcher interface {
	SearchKnowledgeKeyword(ctx context.Context, tenantID, knowledgeBaseID, query string, limit int) ([]KnowledgeHit, error)
}

// KnowledgeIndexEntry is one published wiki page record mirrored into an
// external keyword search engine (such as OpenSearch).
type KnowledgeIndexEntry struct {
	PageID          string
	VersionID       string
	TenantID        string
	KnowledgeBaseID string
	Title           string
	Content         string
	ACLVersion      int64
	Status          string
}

// KnowledgeIndexWriter mirrors published wiki page lifecycle mutations
// (generation activation, single-page publish/rollback, archival, invalidation,
// and stale reconciliation) into an external keyword search index.
type KnowledgeIndexWriter interface {
	IndexKnowledgeRecords(ctx context.Context, records []KnowledgeIndexEntry) error
	DeleteKnowledgeRecords(ctx context.Context, tenantID string, pageIDs []string) error
}
