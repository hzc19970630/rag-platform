package ports

import (
	"context"
	"math"
	"sort"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/authz"
)

const (
	// Channel labels recorded on candidates for diagnostics and evaluation.
	ChannelVector   = "vector"
	ChannelKeyword  = "keyword"
	ChannelParent   = "parent"
	ChannelNeighbor = "neighbor"
	ChannelReranked = "reranked"
)

// RecallRequest is the scope-bearing recall query. Authorization filters are
// part of the request, not a post-processing step, so a recall query can never
// return rows outside the caller's scope.
type RecallRequest struct {
	TenantID         string
	KnowledgeBaseIDs []string
	Scope            authz.AuthorizationScope
	Query            string
	// TagIDs restricts recall to documents carrying every listed tag.
	TagIDs []string
	// EmbeddingModel is the model that produced the query vector. Vector recall
	// filters on it so a chunk embedded by another model is never compared.
	EmbeddingModel string
	TopK           int
	Threshold      float64
	// EFSearch, Oversample and IterativeScan are vector-adapter hints. Other
	// recall adapters may ignore them; the vector adapter applies them to
	// pgvector.
	EFSearch      int
	Oversample    int
	IterativeScan bool
}

// Hit is a single recall result as returned by a search adapter.
type Hit struct {
	ChunkID           string
	ChunkRevision     int
	DocumentID        string
	DocumentVersionID string
	KnowledgeBaseID   string
	ParentID          string
	Ordinal           int
	Content           string
	ContentHash       string
	HeadingPath       string
	PageNumber        int
	SourcePath        string
	Score             float64
	Rank              int
	Channel           string
	// FusionKey optionally distinguishes derived recall hits (such as wiki pages
	// or relation edges) from their underlying evidence ChunkID during RRF fusion
	// and deduplication, preventing derived summaries from overwriting full chunk
	// content while preserving the real ChunkID for authorization and citations.
	FusionKey string
	// SourceChunkIDs optionally lists every backing evidence chunk for a derived
	// hit (such as a wiki page or relation edge synthesized from multiple chunks)
	// so post-recall authorization re-checks enforce the intersection of all
	// source permissions.
	SourceChunkIDs []string
}

// Candidate is a fused evidence candidate with per-channel provenance.
type Candidate struct {
	ChunkID           string   `json:"chunkId"`
	FusionKey         string   `json:"-"`
	SourceChunkIDs    []string `json:"sourceChunkIds,omitempty"`
	ChunkRevision     int      `json:"chunkRevision,omitempty"`
	DocumentID        string   `json:"documentId"`
	DocumentVersionID string   `json:"documentVersionId"`
	KnowledgeBaseID   string   `json:"knowledgeBaseId"`
	ParentID          string   `json:"parentId,omitempty"`
	Ordinal           int      `json:"ordinal"`
	Content           string   `json:"content"`
	ContentHash       string   `json:"contentHash"`
	HeadingPath       string   `json:"headingPath"`
	PageNumber        int      `json:"pageNumber"`
	SourcePath        string   `json:"sourcePath"`
	Score             float64  `json:"score"`
	VectorRank        int      `json:"vectorRank,omitempty"`
	KeywordRank       int      `json:"keywordRank,omitempty"`
	VectorScore       float64  `json:"vectorScore,omitempty"`
	KeywordScore      float64  `json:"keywordScore,omitempty"`
	Channels          []string `json:"channels"`
	RerankScore       *float64 `json:"rerankScore,omitempty"`
	// EvidenceKind distinguishes exact table rows from table summaries and
	// coverage markers. Summaries help locate a sheet but are not row evidence.
	EvidenceKind string `json:"evidenceKind,omitempty"`
	// TableAssetID/Sheet/RowStart/RowEnd identify tool-derived row evidence.
	// The tool executor already enforced KB access, so citation re-checks skip
	// chunk-level authorization for these candidates.
	TableAssetID string `json:"tableAssetId,omitempty"`
	Sheet        string `json:"sheet,omitempty"`
	RowStart     int    `json:"rowStart,omitempty"`
	RowEnd       int    `json:"rowEnd,omitempty"`
}

// ExpansionOptions is the resolved expansion policy for one query. Parents are
// always completed when an expander is wired; the counters bound sibling
// neighbours only.
type ExpansionOptions struct {
	// PerSide is how many sibling neighbours are added on each side of a
	// selected chunk.
	PerSide int
	// MaxTotal caps how many neighbour chunks may be added in total, across all
	// documents. Zero or less disables neighbours entirely, which is the
	// explicit way to keep parent completion while turning sibling expansion off.
	MaxTotal int
	// ScoreFactor discounts the anchor score an expanded chunk inherits, so
	// expanded context never outranks the chunk that pulled it in.
	ScoreFactor float64
}

// KeywordSearcher performs BM25 recall over the Evidence Index.
type KeywordSearcher interface {
	SearchKeyword(ctx context.Context, request RecallRequest) ([]Hit, error)
}

// VectorSearcher performs cosine recall over the Evidence Index.
type VectorSearcher interface {
	SearchVector(ctx context.Context, request RecallRequest, embedding []float32) ([]Hit, error)
}

// ChunkExpander loads parent chunks and sibling neighbours for context
// completion. Implementations must apply the same scope filtering as recall.
type ChunkExpander interface {
	Expand(ctx context.Context, request RecallRequest, selected []Candidate, options ExpansionOptions) ([]Candidate, error)
}

// Reranker reorders candidates. The default implementation is a pass-through so
// rerank stays a configurable capability rather than a required dependency.
type Reranker interface {
	Rerank(ctx context.Context, query string, candidates []Candidate) ([]Candidate, error)
	Name() string
}

// ModelReranker is implemented by rerankers that can call a model selected at
// request time. Adapters that ignore the model (offline lexical) implement only
// Reranker; retrieval then falls back to Rerank.
type ModelReranker interface {
	Reranker
	RerankWithModel(ctx context.Context, model, query string, candidates []Candidate) ([]Candidate, error)
}

func candidateOrderScore(candidate Candidate) float64 {
	if candidate.RerankScore != nil {
		return *candidate.RerankScore
	}
	return candidate.Score
}

// SortCandidates orders candidates by the single ranking key: a reranker's
// score when it has one, the fused score otherwise. Scored candidates always
// rank above unscored ones so negative reranker logits cannot be outranked by
// RRF-scale fallback scores.
func SortCandidates(candidates []Candidate) {
	sort.SliceStable(candidates, func(i, j int) bool {
		leftScored, rightScored := candidates[i].RerankScore != nil, candidates[j].RerankScore != nil
		if leftScored != rightScored {
			return leftScored
		}
		left, right := candidateOrderScore(candidates[i]), candidateOrderScore(candidates[j])
		leftNaN, rightNaN := math.IsNaN(left), math.IsNaN(right)
		if leftNaN != rightNaN {
			return !leftNaN
		}
		if !leftNaN && left != right {
			return left > right
		}
		if candidates[i].ChunkID != candidates[j].ChunkID {
			return candidates[i].ChunkID < candidates[j].ChunkID
		}
		return candidates[i].FusionKey < candidates[j].FusionKey
	})
}

// FolderSQLFilter returns a parameterized SQL predicate narrowing document rows
// (identified by tableAlias) to folders and D4 per-document source ACLs
// readable in scope. When scope places neither folder nor source-ACL
// restrictions on any target knowledge base, it returns empty strings and
// denyAll=false so callers incur zero overhead.
func FolderSQLFilter(tableAlias string, knowledgeBaseIDs []string, scope authz.AuthorizationScope) (clause string, args []any, denyAll bool) {
	if len(knowledgeBaseIDs) == 0 {
		return "", nil, false
	}
	hasFolderRestricted := false
	hasSourceRestricted := false
	for _, kbID := range knowledgeBaseIDs {
		if _, restricted := scope.FolderScopes[kbID]; restricted {
			hasFolderRestricted = true
		}
		if !scope.BypassSourceACL && (scope.SourceACLRestrictedKBs[kbID] || scope.SourceACLOnlyKBs[kbID]) {
			hasSourceRestricted = true
		}
	}
	if !hasFolderRestricted && !hasSourceRestricted {
		return "", nil, false
	}
	var (
		fullKBs   []string
		predParts []string
	)
	for _, kbID := range knowledgeBaseIDs {
		kbSourceRestricted := !scope.BypassSourceACL && (scope.SourceACLRestrictedKBs[kbID] || scope.SourceACLOnlyKBs[kbID])
		_, kbFolderRestricted := scope.FolderScopes[kbID]
		if kbSourceRestricted {
			subClause, subArgs, subDeny := scope.SingleKBDocumentAccessSQL(tableAlias, kbID)
			if subDeny {
				continue
			}
			predParts = append(predParts, "("+tableAlias+".knowledge_base_id = ? AND "+subClause+")")
			args = append(args, kbID)
			args = append(args, subArgs...)
			continue
		}
		if kbFolderRestricted {
			access := scope.FolderScopes[kbID]
			if len(access.FolderIDs) == 0 {
				continue
			}
			predParts = append(predParts, "("+tableAlias+".knowledge_base_id = ? AND "+tableAlias+".folder_id IN ?)")
			args = append(args, kbID, access.FolderIDs)
			continue
		}
		fullKBs = append(fullKBs, kbID)
	}
	if len(fullKBs) > 0 {
		predParts = append([]string{tableAlias + ".knowledge_base_id IN ?"}, predParts...)
		args = append([]any{fullKBs}, args...)
	}
	if len(predParts) == 0 {
		return "", nil, true
	}
	return "(" + strings.Join(predParts, " OR ") + ")", args, false
}

// HasRestrictedFolders reports whether any requested knowledge base is subject
// to folder-level or D4 per-document source-ACL narrowing in scope.
func HasRestrictedFolders(knowledgeBaseIDs []string, scope authz.AuthorizationScope) bool {
	if scope.HasSourceACLRestriction(knowledgeBaseIDs) {
		return true
	}
	if len(scope.FolderScopes) == 0 {
		return false
	}
	for _, kbID := range knowledgeBaseIDs {
		if _, restricted := scope.FolderScopes[kbID]; restricted {
			return true
		}
	}
	return false
}
