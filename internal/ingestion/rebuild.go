package ingestion

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

// activeChildChunkStatuses are the child-chunk states that belong to the
// searchable set. PARENT chunks carry no vector, and STALE chunks are on their
// way out, so neither is expected to hold a current embedding.
var activeChildChunkStatuses = []string{StatusEmbedded, StatusEvidenceReady}

// RebuildResult reports what a legacy global rebuild pass touched. Scanned
// counts every active child chunk seen; Reembedded counts the ones that
// received a new vector; Versions counts document versions whose evidence
// package was refreshed.
//
// Deprecated: Legacy global in-place re-embedding via cmd/embedctl is
// deprecated. Use managed per-KB embedding migrations in
// internal/embeddingmigration (POST /api/v1/knowledge-bases/:id/embedding-migrations)
// for dual-write shadow indexing and zero-downtime cutover.
type RebuildResult struct {
	Scanned    int64
	Reembedded int64
	Versions   int
}

type chunkToEmbed struct {
	ID                string
	DocumentVersionID string
	Content           string
}

// RebuildEmbeddings re-embeds every active child chunk whose stored vector does
// not match the configured model and dimension. It is the data half of the
// legacy global dimension switch: the matching halfvec(N) index is created
// first, then this runs, then VerifyEmbeddings confirms no old-dimension chunks
// remain.
//
// Chunk status is preserved so a rebuilt chunk stays part of the same published
// set; the affected evidence packages are refreshed in place so their
// embedding_dimension metadata matches the new vectors.
//
// Deprecated: Global in-place re-embedding via cmd/embedctl is deprecated in
// favor of managed per-KB embedding migrations in internal/embeddingmigration
// (POST /api/v1/knowledge-bases/:id/embedding-migrations), which support
// shadow vector indexing, resumable batching, and atomic cutover.
func RebuildEmbeddings(ctx context.Context, db *gorm.DB, writer EvidenceIndexWriter, embedder Embedder, batchSize int) (RebuildResult, error) {
	if embedder == nil {
		return RebuildResult{}, fmt.Errorf("embedder is required")
	}
	if writer == nil {
		return RebuildResult{}, fmt.Errorf("evidence index writer is required")
	}
	if batchSize <= 0 {
		batchSize = 32
	}
	dimension := embedder.Dimension()
	model := embedder.Name()
	slog.Warn("legacy_global_reembed_deprecated",
		"operation", "RebuildEmbeddings",
		"model", model,
		"dimension", dimension,
		"replacement_endpoint", "POST /api/v1/knowledge-bases/:id/embedding-migrations",
		"replacement_package", "internal/embeddingmigration",
	)
	result := RebuildResult{}
	if err := db.WithContext(ctx).Table("chunks").
		Where("parent_id IS NOT NULL AND status IN ? AND COALESCE(index_role, '') <> ?", activeChildChunkStatuses, IndexRoleKeyword).
		Count(&result.Scanned).Error; err != nil {
		return result, fmt.Errorf("count active chunks: %w", err)
	}
	targets, err := knowledgeBasesNeedingRebuild(ctx, db, model, dimension)
	if err != nil {
		return result, err
	}
	for _, knowledgeBaseID := range targets {
		affected, reembedded, err := rebuildKnowledgeBaseEmbeddings(ctx, db, writer, embedder, knowledgeBaseID, batchSize)
		if err != nil {
			return result, err
		}
		result.Reembedded += reembedded
		result.Versions += len(affected)
		// A knowledge base switches only after every one of its chunks is on the
		// new vector and its evidence packages are refreshed. An interruption
		// leaves the remaining KBs on their old binding, and the old binding
		// keeps their old vectors searchable; no KB is left with mixed bindings.
		if err := db.WithContext(ctx).Model(&models.KnowledgeBase{}).Where("id = ?", knowledgeBaseID).
			Updates(map[string]any{"embedding_model": model, "embedding_dimension": dimension, "updated_at": time.Now()}).Error; err != nil {
			return result, fmt.Errorf("rebind knowledge base %s: %w", knowledgeBaseID, err)
		}
	}
	return result, nil
}

// knowledgeBasesNeedingRebuild includes KBs with stale chunks and KBs whose
// binding is stale but whose chunks already finished (for example, an
// interruption between the vector writes and the binding update).
func knowledgeBasesNeedingRebuild(ctx context.Context, db *gorm.DB, model string, dimension int) ([]string, error) {
	seen := make(map[string]struct{})
	var ids []string
	appendIDs := func(values []string) {
		for _, id := range values {
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	var staleChunks []string
	if err := db.WithContext(ctx).Table("chunks").
		Where("parent_id IS NOT NULL AND status IN ? AND COALESCE(index_role, '') <> ? AND (embedding_dimension <> ? OR embedding_model <> ?)", activeChildChunkStatuses, IndexRoleKeyword, dimension, model).
		Distinct().Pluck("knowledge_base_id", &staleChunks).Error; err != nil {
		return nil, fmt.Errorf("list knowledge bases with stale chunks: %w", err)
	}
	appendIDs(staleChunks)
	var staleBindings []string
	if err := db.WithContext(ctx).Model(&models.KnowledgeBase{}).
		Where("embedding_model <> ? OR embedding_dimension <> ?", model, dimension).
		Pluck("id", &staleBindings).Error; err != nil {
		return nil, fmt.Errorf("list knowledge bases with stale embedding bindings: %w", err)
	}
	appendIDs(staleBindings)
	return ids, nil
}

func rebuildKnowledgeBaseEmbeddings(ctx context.Context, db *gorm.DB, writer EvidenceIndexWriter, embedder Embedder, knowledgeBaseID string, batchSize int) (map[string]struct{}, int64, error) {
	dimension := embedder.Dimension()
	model := embedder.Name()
	affected := make(map[string]struct{})
	var reembedded int64
	for {
		// Each pass re-queries this KB's mismatched set instead of tracking an
		// offset: updated rows drop out of the predicate, so the next pass sees
		// the rest and an interrupted run resumes at the same predicate.
		var chunks []chunkToEmbed
		if err := db.WithContext(ctx).Table("chunks").
			Select("id, document_version_id, content").
			Where("knowledge_base_id = ? AND parent_id IS NOT NULL AND status IN ? AND COALESCE(index_role, '') <> ? AND (embedding_dimension <> ? OR embedding_model <> ?)", knowledgeBaseID, activeChildChunkStatuses, IndexRoleKeyword, dimension, model).
			Order("id").Limit(batchSize).Scan(&chunks).Error; err != nil {
			return nil, 0, fmt.Errorf("load chunks needing re-embedding for KB %s: %w", knowledgeBaseID, err)
		}
		if len(chunks) == 0 {
			break
		}
		texts := make([]string, len(chunks))
		for i := range chunks {
			texts[i] = chunks[i].Content
		}
		vectors, err := embedder.Embed(ctx, texts)
		if err != nil {
			return nil, 0, fmt.Errorf("embedding_error: %w", err)
		}
		if len(vectors) != len(chunks) {
			return nil, 0, fmt.Errorf("embedding_error: vector count mismatch")
		}
		records := make([]EmbeddingRecord, len(chunks))
		for i := range chunks {
			if len(vectors[i]) != dimension {
				return nil, 0, fmt.Errorf("embedding_error: vector dimension mismatch for chunk %s: got %d, want %d", chunks[i].ID, len(vectors[i]), dimension)
			}
			records[i] = EmbeddingRecord{ChunkID: chunks[i].ID, Vector: vectors[i]}
			affected[chunks[i].DocumentVersionID] = struct{}{}
		}
		// An empty version id tells the writer to update vectors without changing
		// the published status of each version.
		if err := writer.WriteEmbeddings(ctx, "", model, records); err != nil {
			return nil, 0, err
		}
		reembedded += int64(len(chunks))
	}
	if len(affected) == 0 {
		// The vectors already finished in an earlier interrupted run; refresh
		// every published version in this KB before flipping the binding.
		var versions []string
		if err := db.WithContext(ctx).Table("chunks").
			Where("knowledge_base_id = ? AND parent_id IS NOT NULL AND status IN ? AND COALESCE(index_role, '') <> ?", knowledgeBaseID, activeChildChunkStatuses, IndexRoleKeyword).
			Distinct().Pluck("document_version_id", &versions).Error; err != nil {
			return nil, 0, fmt.Errorf("load versions for KB %s: %w", knowledgeBaseID, err)
		}
		for _, versionID := range versions {
			affected[versionID] = struct{}{}
		}
	}
	if err := refreshEvidencePackages(ctx, db, affected); err != nil {
		return nil, 0, err
	}
	return affected, reembedded, nil
}

// VerifyEmbeddings counts active child chunks that still carry a vector from a
// different model or dimension. A non-zero result means retrieval would mix
// incomparable vectors and the switch must not be completed.
//
// Deprecated: Legacy global embedding verification via cmd/embedctl is
// deprecated. Use per-KB embedding migration verification via
// internal/embeddingmigration (POST /api/v1/knowledge-bases/:id/embedding-migrations).
func VerifyEmbeddings(ctx context.Context, db *gorm.DB, model string, dimension int) (int64, error) {
	if dimension <= 0 {
		return 0, fmt.Errorf("vector dimension must be a positive integer, got %d", dimension)
	}
	var leftover int64
	if err := db.WithContext(ctx).Table("chunks").
		Where("parent_id IS NOT NULL AND status IN ? AND COALESCE(index_role, '') <> ? AND (embedding_dimension <> ? OR embedding_model <> ?)", activeChildChunkStatuses, IndexRoleKeyword, dimension, model).
		Count(&leftover).Error; err != nil {
		return 0, fmt.Errorf("count chunks with stale embeddings: %w", err)
	}
	return leftover, nil
}

func refreshEvidencePackages(ctx context.Context, db *gorm.DB, versions map[string]struct{}) error {
	if len(versions) == 0 {
		return nil
	}
	versionIDs := make([]string, 0, len(versions))
	for id := range versions {
		versionIDs = append(versionIDs, id)
	}
	var packages []models.EvidencePackage
	if err := db.WithContext(ctx).Where("document_version_id IN ? AND status = ?", versionIDs, StatusEvidenceReady).Find(&packages).Error; err != nil {
		return fmt.Errorf("load evidence packages to refresh: %w", err)
	}
	for _, pkg := range packages {
		var value EvidencePackage
		if err := json.Unmarshal([]byte(pkg.PackageJSON), &value); err != nil {
			return fmt.Errorf("decode evidence package %s: %w", pkg.ID, err)
		}
		chunks, err := loadPackageChunks(ctx, db, pkg.DocumentVersionID)
		if err != nil {
			return err
		}
		value.Chunks = chunks
		data, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("marshal evidence package %s: %w", pkg.ID, err)
		}
		if err := db.WithContext(ctx).Model(&models.EvidencePackage{}).Where("id = ?", pkg.ID).
			Updates(map[string]any{"package_json": string(data), "updated_at": time.Now()}).Error; err != nil {
			return fmt.Errorf("refresh evidence package %s: %w", pkg.ID, err)
		}
	}
	return nil
}

func loadPackageChunks(ctx context.Context, db *gorm.DB, documentVersionID string) ([]Chunk, error) {
	var rows []models.Chunk
	if err := db.WithContext(ctx).
		Where("document_version_id = ? AND status IN ?", documentVersionID, []string{StatusParent, StatusEmbedded, StatusEvidenceReady}).
		Order("ordinal, id").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("load package chunks: %w", err)
	}
	return projectChunks(rows), nil
}

// projectChunks maps stored chunk rows to the package projection. It is shared
// with the pipeline index stage so a rebuilt package matches what ingestion
// would have published.
func projectChunks(rows []models.Chunk) []Chunk {
	result := make([]Chunk, 0, len(rows))
	for _, item := range rows {
		result = append(result, Chunk{ID: item.ID, ParentID: item.ParentID, Ordinal: item.Ordinal, Content: item.Content, ContentHash: item.ContentHash, HeadingPath: item.HeadingPath, PageNumber: item.PageNumber, SourcePath: item.SourcePath, StartOffset: item.StartOffset, EndOffset: item.EndOffset, EmbeddingDimension: item.EmbeddingDimension})
	}
	return result
}

// BackfillEmbeddingVariants copies the legacy chunk vectors into the variant
// table. It is idempotent and batched: the upgrade sequence runs it once before
// the new read path starts, and a resumed run skips rows already copied.
//
// Deprecated: Legacy global backfill via cmd/embedctl is retained only for
// historical single-column upgrades. New embedding model transitions should use
// per-KB embedding migrations in internal/embeddingmigration
// (POST /api/v1/knowledge-bases/:id/embedding-migrations).
func BackfillEmbeddingVariants(ctx context.Context, db *gorm.DB, batchSize int) (int64, error) {
	slog.Warn("legacy_global_reembed_deprecated",
		"operation", "BackfillEmbeddingVariants",
		"replacement_endpoint", "POST /api/v1/knowledge-bases/:id/embedding-migrations",
		"replacement_package", "internal/embeddingmigration",
	)
	if batchSize <= 0 {
		batchSize = 1000
	}
	const statement = `INSERT INTO chunk_embeddings
		(chunk_id, tenant_id, knowledge_base_id, model, dimension, embedding, created_at, updated_at)
		SELECT c.id, c.tenant_id, c.knowledge_base_id, c.embedding_model, c.embedding_dimension,
		       c.embedding, NOW(), NOW()
		FROM chunks c
		WHERE c.parent_id IS NOT NULL
		  AND c.status IN ?
		  AND COALESCE(c.index_role, '') <> 'keyword'
		  AND c.embedding IS NOT NULL
		  AND c.embedding_model <> ''
		  AND c.embedding_dimension > 0
		  AND NOT EXISTS (
		    SELECT 1 FROM chunk_embeddings e
		    WHERE e.chunk_id = c.id AND e.model = c.embedding_model
		  )
		ORDER BY c.id
		LIMIT ?`
	var total int64
	for {
		result := db.WithContext(ctx).Exec(statement, activeChildChunkStatuses, batchSize)
		if result.Error != nil {
			return total, fmt.Errorf("backfill chunk embeddings: %w", result.Error)
		}
		total += result.RowsAffected
		if result.RowsAffected < int64(batchSize) {
			return total, nil
		}
	}
}
