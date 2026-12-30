package provenance

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

// buildPointInTimeSnapshot reconstructs the active documents, versions,
// evidence packages, pipeline runs, and (when documentID is specified) chunk
// revisions that were active at timestamp query.At in O(N) batched queries.
func (s *Service) buildPointInTimeSnapshot(ctx context.Context, tenantID string, kb models.KnowledgeBase, query PointInTimeQuery) (PointInTimeSnapshot, error) {
	at := query.At.UTC()
	limit := query.Limit
	if limit <= 0 {
		limit = defaultSnapshotLimit
	}
	if limit > maxSnapshotLimit {
		limit = maxSnapshotLimit
	}
	offset := query.Offset
	if offset < 0 {
		offset = 0
	}

	scoped := func() *gorm.DB {
		return tenantdb.MustScoped(s.db.WithContext(ctx), tenantID)
	}

	// 1. Query documents that existed and were not yet deleted at timestamp `at`.
	baseQ := scoped().Model(&models.Document{}).
		Where("knowledge_base_id = ? AND created_at <= ? AND (deleted_at IS NULL OR deleted_at > ?)", kb.ID, at, at)
	if strings.TrimSpace(query.DocumentID) != "" {
		baseQ = baseQ.Where("id = ?", strings.TrimSpace(query.DocumentID))
	}
	var total int64
	if err := baseQ.Count(&total).Error; err != nil {
		return PointInTimeSnapshot{}, fmt.Errorf("count snapshot documents: %w", err)
	}
	var docs []models.Document
	if total > 0 {
		if err := baseQ.Order("created_at ASC, id ASC").Limit(limit).Offset(offset).Find(&docs).Error; err != nil {
			return PointInTimeSnapshot{}, fmt.Errorf("list snapshot documents: %w", err)
		}
	}

	docIDs := make([]string, 0, len(docs))
	for _, doc := range docs {
		docIDs = append(docIDs, doc.ID)
	}

	// 2. Batch-load all versions created <= at for these documents, then pick the
	// latest valid version per document in single-pass O(V).
	activeVerByDoc := make(map[string]models.DocumentVersion, len(docs))
	if len(docIDs) > 0 {
		var verRows []models.DocumentVersion
		if err := forEachBatch(docIDs, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.DocumentVersion
			// Include superseded/deleted historical versions that were validly published
			// at `at`, while still excluding failed or operator-aborted runs.
			if err := scoped().Where("document_id IN ? AND created_at <= ? AND status <> ? AND (status <> ? OR error_code IN ?)", batch, at, "FAILED", "CANCELLED", []string{"superseded", "deleted"}).
				Order("document_id ASC, version DESC, created_at DESC").Find(&part).Error; err != nil {
				return err
			}
			verRows = append(verRows, part...)
			return nil
		}); err != nil {
			return PointInTimeSnapshot{}, fmt.Errorf("load snapshot versions: %w", err)
		}
		for _, ver := range verRows {
			if _, exists := activeVerByDoc[ver.DocumentID]; !exists {
				activeVerByDoc[ver.DocumentID] = ver
			}
		}
	}

	verIDs := make([]string, 0, len(activeVerByDoc))
	for _, ver := range activeVerByDoc {
		verIDs = append(verIDs, ver.ID)
	}
	sort.Strings(verIDs)

	// 3. Batch-load evidence packages and pipeline runs active at `at`.
	pkgByVer := make(map[string]models.EvidencePackage, len(verIDs))
	runByVer := make(map[string]models.PipelineRun, len(verIDs))
	if len(verIDs) > 0 {
		var pkgs []models.EvidencePackage
		if err := forEachBatch(verIDs, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.EvidencePackage
			if err := scoped().Where("document_version_id IN ? AND created_at <= ?", batch, at).
				Order("created_at DESC").Find(&part).Error; err != nil {
				return err
			}
			pkgs = append(pkgs, part...)
			return nil
		}); err != nil {
			return PointInTimeSnapshot{}, fmt.Errorf("load snapshot evidence packages: %w", err)
		}
		for _, pkg := range pkgs {
			if _, exists := pkgByVer[pkg.DocumentVersionID]; !exists {
				pkgByVer[pkg.DocumentVersionID] = pkg
			}
		}

		var runs []models.PipelineRun
		if err := forEachBatch(verIDs, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.PipelineRun
			if err := scoped().Where("document_version_id IN ? AND created_at <= ?", batch, at).
				Order("created_at DESC").Find(&part).Error; err != nil {
				return err
			}
			runs = append(runs, part...)
			return nil
		}); err != nil {
			return PointInTimeSnapshot{}, fmt.Errorf("load snapshot pipeline runs: %w", err)
		}
		for _, pr := range runs {
			if _, exists := runByVer[pr.DocumentVersionID]; !exists {
				runByVer[pr.DocumentVersionID] = pr
			}
		}
	}

	// 4. Assemble snapshot documents in O(D).
	snapDocs := make([]SnapshotDocument, 0, len(docs))
	for _, doc := range docs {
		lc := classifyDocumentLifecycle(doc)
		item := SnapshotDocument{
			DocumentID:             doc.ID,
			Filename:               doc.Filename,
			MimeType:               doc.MimeType,
			FolderID:               doc.FolderID,
			OwnerID:                doc.OwnerID,
			CurrentLatestVersionID: doc.LatestVersionID,
			CurrentLifecycleStatus: lc,
			MetadataOnly:           doc.MetadataOnly,
			DeletedAt:              utcPtr(doc.DeletedAt),
			PurgedContentAt:        utcPtr(doc.PurgedContentAt),
			CreatedAt:              doc.CreatedAt.UTC(),
		}
		if ver, ok := activeVerByDoc[doc.ID]; ok {
			verCreated := ver.CreatedAt.UTC()
			item.ActiveVersionID = ver.ID
			item.ActiveVersionNumber = ver.Version
			item.ActiveContentHash = ver.ContentHash
			item.ActiveSizeBytes = ver.SizeBytes
			item.ActiveACLVersion = ver.ACLVersion
			item.ActiveVersionCreatedAt = &verCreated
			if pkg, ok := pkgByVer[ver.ID]; ok {
				item.EvidencePackageID = pkg.ID
				item.EvidencePublishedAt = utcPtr(pkg.PublishedAt)
			}
			if pr, ok := runByVer[ver.ID]; ok {
				item.PipelineRunID = pr.ID
				item.PipelineStatus = pr.Status
			}
		}
		switch lc {
		case LifecycleMetadataOnly:
			item.DriftStatus = DriftContentPurged
		case LifecycleSoftDeleted:
			item.DriftStatus = DriftDocumentDeleted
		default:
			if item.ActiveVersionID != "" && doc.LatestVersionID != "" && doc.LatestVersionID != item.ActiveVersionID {
				item.DriftStatus = DriftNewVersion
			} else {
				item.DriftStatus = DriftUnchanged
			}
		}
		snapDocs = append(snapDocs, item)
	}

	// 5. Optional single-document chunk-level revision snapshot at timestamp `at`.
	var snapChunks []SnapshotChunk
	if strings.TrimSpace(query.DocumentID) != "" && len(snapDocs) == 1 && snapDocs[0].ActiveVersionID != "" {
		var err error
		snapChunks, err = loadSnapshotChunks(scoped, snapDocs[0], at, query.IncludeText)
		if err != nil {
			return PointInTimeSnapshot{}, err
		}
	}

	return PointInTimeSnapshot{
		TenantID:          tenantID,
		KnowledgeBaseID:   kb.ID,
		KnowledgeBaseName: kb.Name,
		SnapshotAt:        at,
		DocumentFilterID:  strings.TrimSpace(query.DocumentID),
		TextIncluded:      query.IncludeText,
		TotalDocuments:    total,
		Limit:             limit,
		Offset:            offset,
		Documents:         snapDocs,
		Chunks:            snapChunks,
		GeneratedAt:       time.Now().UTC(),
	}, nil
}

func loadSnapshotChunks(scoped func() *gorm.DB, doc SnapshotDocument, at time.Time, includeText bool) ([]SnapshotChunk, error) {
	var chunks []models.Chunk
	if err := scoped().Where("document_version_id = ? AND created_at <= ?", doc.ActiveVersionID, at).
		Order("ordinal ASC, id ASC").Find(&chunks).Error; err != nil {
		return nil, fmt.Errorf("load snapshot chunks: %w", err)
	}
	chunkIDs := make([]string, 0, len(chunks))
	for _, ch := range chunks {
		chunkIDs = append(chunkIDs, ch.ID)
	}
	latestRevAt := make(map[string]models.ChunkRevision, len(chunks))
	if len(chunkIDs) > 0 {
		var revs []models.ChunkRevision
		if err := forEachBatch(chunkIDs, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.ChunkRevision
			if err := scoped().Where("chunk_id IN ? AND created_at <= ?", batch, at).
				Order("chunk_id ASC, revision DESC").Find(&part).Error; err != nil {
				return err
			}
			revs = append(revs, part...)
			return nil
		}); err != nil {
			return nil, fmt.Errorf("load snapshot chunk revisions: %w", err)
		}
		for _, rev := range revs {
			if _, exists := latestRevAt[rev.ChunkID]; !exists {
				latestRevAt[rev.ChunkID] = rev
			}
		}
	}
	contentPurged := doc.MetadataOnly || doc.CurrentLifecycleStatus == LifecycleMetadataOnly
	snapChunks := make([]SnapshotChunk, 0, len(chunks))
	for _, ch := range chunks {
		activeRev := 1
		var (
			contentHash       string
			content           string
			editor            string
			revTime           = ch.CreatedAt.UTC()
			historicalMissing bool
		)
		if rev, ok := latestRevAt[ch.ID]; ok {
			activeRev = rev.Revision
			contentHash = rev.ContentHash
			content = rev.Content
			editor = rev.Editor
			revTime = rev.CreatedAt.UTC()
		} else if ch.CurrentRevision <= 1 {
			contentHash = ch.ContentHash
			content = ch.Content
		} else {
			// Rev-1 historical snapshot is missing and ch.Content reflects a
			// later edit: preserve explicit chunk_edited drift without
			// fabricating rev-1 content or digest from post-edit state.
			historicalMissing = true
		}
		driftStatus := DriftUnchanged
		if contentPurged {
			driftStatus = DriftContentPurged
		} else if ch.CurrentRevision > activeRev {
			driftStatus = DriftChunkEdited
		}
		sc := SnapshotChunk{
			ChunkID:           ch.ID,
			DocumentID:        doc.DocumentID,
			DocumentVersionID: ch.DocumentVersionID,
			Ordinal:           ch.Ordinal,
			ActiveRevision:    activeRev,
			CurrentRevision:   ch.CurrentRevision,
			ContentHash:       contentHash,
			HeadingPath:       ch.HeadingPath,
			PageNumber:        ch.PageNumber,
			SourcePath:        ch.SourcePath,
			Editor:            editor,
			ContentPurged:     contentPurged,
			DriftStatus:       driftStatus,
			RevisionCreatedAt: revTime,
		}
		if includeText && !contentPurged && !historicalMissing {
			sc.Content = content
		}
		snapChunks = append(snapChunks, sc)
	}
	return snapChunks, nil
}
