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
