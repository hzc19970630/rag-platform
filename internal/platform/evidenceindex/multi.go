package evidenceindex

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/search"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
)

// ExternalSearchSink receives mirrored chunk documents and version deletions
// after PostgreSQL commits succeed (for example *search.OpenSearchSearcher).
type ExternalSearchSink interface {
	IndexChunks(ctx context.Context, chunks []search.IndexableChunk) error
	DeleteDocumentVersion(ctx context.Context, tenantID, versionID string) error
}

type folderPathUpdater interface {
	UpdateFolderPathPrefix(ctx context.Context, tenantID, knowledgeBaseID, oldPrefix, newPrefix string) error
}

// MultiWriter composes the primary PostgreSQL Evidence Index writer with an
// optional ExternalSearchSink. PostgreSQL remains the source of truth: every
// method executes against Postgres first and forwards to the external sink only
// after Postgres succeeds.
type MultiWriter struct {
	pg            *Writer
	external      ExternalSearchSink
	maintenanceDB *gorm.DB
	tableMu       sync.RWMutex
	tableCache    map[string]bool
}

func NewMultiWriter(pg *Writer, external ExternalSearchSink) *MultiWriter {
	return &MultiWriter{pg: pg, external: external, tableCache: make(map[string]bool, 8)}
}

// SetMaintenanceDB configures the BYPASSRLS handle used only when a caller
// omits tenant context and MultiWriter must resolve a version's tenant_id.
func (w *MultiWriter) SetMaintenanceDB(db *gorm.DB) {
	if w != nil {
		w.maintenanceDB = db
	}
}

func (w *MultiWriter) maintDB() *gorm.DB {
	if w != nil && w.maintenanceDB != nil {
		return w.maintenanceDB
	}
	if w != nil && w.pg != nil {
		return w.pg.db
	}
	return nil
}

func (w *MultiWriter) hasTable(tx *gorm.DB, name string) bool {
	w.tableMu.RLock()
	exists, ok := w.tableCache[name]
	w.tableMu.RUnlock()
	if ok {
		return exists
	}
	exists = tx.Migrator().HasTable(name)
	w.tableMu.Lock()
	if w.tableCache == nil {
		w.tableCache = make(map[string]bool, 8)
	}
	w.tableCache[name] = exists
	w.tableMu.Unlock()
	return exists
}

var _ ports.EvidenceIndexWriter = (*MultiWriter)(nil)

func (w *MultiWriter) WriteEmbeddings(ctx context.Context, versionID, model string, records []ports.EmbeddingRecord) error {
	if w.pg == nil {
		return fmt.Errorf("postgres evidence index writer is not configured")
	}
	return w.pg.WriteEmbeddings(ctx, versionID, model, records)
}

func (w *MultiWriter) WriteEmbeddingsTx(tx *gorm.DB, versionID, model string, records []ports.EmbeddingRecord) error {
	if w.pg == nil {
		return fmt.Errorf("postgres evidence index writer is not configured")
	}
	return w.pg.WriteEmbeddingsTx(tx, versionID, model, records)
}

func (w *MultiWriter) WriteChunkEmbeddingsTx(tx *gorm.DB, model string, records []ports.EmbeddingRecord) error {
	if w.pg == nil {
		return fmt.Errorf("postgres evidence index writer is not configured")
	}
	return w.pg.WriteChunkEmbeddingsTx(tx, model, records)
}

func (w *MultiWriter) WriteVariants(ctx context.Context, model string, records []VariantRecord) error {
	if w.pg == nil {
		return fmt.Errorf("postgres evidence index writer is not configured")
	}
	return w.pg.WriteVariants(ctx, model, records)
}

// IndexChunks runs the PostgreSQL hook first and then mirrors child chunks
// (enriched with tenant, KB, document, folder, tag, and D4 ACL metadata) to the
// optional external search sink.
func (w *MultiWriter) IndexChunks(ctx context.Context, versionID string, chunks []ports.ChunkDocument) error {
	if w.pg != nil {
		if err := w.pg.IndexChunks(ctx, versionID, chunks); err != nil {
			return err
		}
	}
	if w.external == nil || len(chunks) == 0 {
		return nil
	}

	childDocs := make([]ports.ChunkDocument, 0, len(chunks))
	for _, chunk := range chunks {
		if chunk.ParentID == "" || chunk.Status == status.Parent {
			continue
		}
		childDocs = append(childDocs, chunk)
	}
	if len(childDocs) == 0 {
		return nil
	}

	meta, revisions, err := w.loadVersionMetadata(ctx, versionID, chunkDocumentIDs(childDocs))
	if err != nil {
		return fmt.Errorf("load metadata for external index version %s: %w", versionID, err)
	}

	indexable := make([]search.IndexableChunk, 0, len(childDocs))
	for _, chunk := range childDocs {
		rev := revisions[chunk.ID]
		if rev <= 0 {
			rev = 1
		}
		chunkStatus := chunk.Status
		if chunkStatus == "" {
			chunkStatus = meta.versionStatus
		}
		indexable = append(indexable, search.IndexableChunk{
			ChunkID:           chunk.ID,
			ChunkRevision:     rev,
			TenantID:          meta.tenantID,
			KnowledgeBaseID:   meta.knowledgeBaseID,
			DocumentID:        meta.documentID,
			DocumentVersionID: versionID,
			ParentID:          chunk.ParentID,
			Ordinal:           chunk.Ordinal,
			Content:           chunk.Content,
			ContentHash:       chunk.ContentHash,
			HeadingPath:       chunk.HeadingPath,
			PageNumber:        chunk.PageNumber,
			SourcePath:        chunk.SourcePath,
			Status:            chunkStatus,
			FolderID:          meta.folderID,
			FolderPath:        meta.folderPath,
			TagIDs:            append([]string(nil), meta.tagIDs...),
			SourceACLEnforced: meta.sourceACLEnforced,
			AllowedPrincipals: append([]string(nil), meta.allowedPrincipals...),
		})
	}
	return w.external.IndexChunks(ctx, indexable)
}

// IndexVersion verifies PostgreSQL embedded chunks and promotes the version's
// child chunks to EVIDENCE_READY in the optional external search sink.
func (w *MultiWriter) IndexVersion(ctx context.Context, versionID string) error {
	tenantCtx := ctx
	if tenantID, ok := tenantdb.TenantFrom(ctx); !ok || strings.TrimSpace(tenantID) == "" {
		if resolved, err := w.resolveTenantID(ctx, versionID); err == nil && strings.TrimSpace(resolved) != "" {
			tenantCtx = tenantdb.WithTenant(ctx, resolved)
		}
	}
	if w.pg != nil {
		if err := w.pg.IndexVersion(tenantCtx, versionID); err != nil {
			return err
		}
	}
	if w.external == nil {
		return nil
	}

	meta, _, err := w.loadVersionMetadata(tenantCtx, versionID, nil)
	if err != nil {
		return fmt.Errorf("load metadata for publish version %s: %w", versionID, err)
	}
	isLatest, err := w.isDocumentLatestVersion(ctx, meta.tenantID, meta.documentID, versionID)
	if err != nil {
		return fmt.Errorf("check latest version for publish %s: %w", versionID, err)
	}
	if !isLatest {
		// Another version became latest (for example via rollback or a newer
		// upload) before this post-commit external index call ran; skip writing
		// stale chunks and never delete the newly active version.
		return nil
	}
	rows, err := w.loadPublishableChunks(ctx, meta.tenantID, versionID)
	if err != nil {
		return fmt.Errorf("load publishable chunks for version %s: %w", versionID, err)
	}
	if len(rows) == 0 {
		return nil
	}

	buildIndexable := func(current versionIndexMetadata) []search.IndexableChunk {
		out := make([]search.IndexableChunk, 0, len(rows))
		for _, row := range rows {
			rev := row.CurrentRevision
			if rev <= 0 {
				rev = 1
			}
			out = append(out, search.IndexableChunk{
				ChunkID:           row.ID,
				ChunkRevision:     rev,
				TenantID:          current.tenantID,
				KnowledgeBaseID:   current.knowledgeBaseID,
				DocumentID:        current.documentID,
				DocumentVersionID: versionID,
				ParentID:          row.ParentID,
				Ordinal:           row.Ordinal,
				Content:           row.Content,
				ContentHash:       row.ContentHash,
				HeadingPath:       row.HeadingPath,
				PageNumber:        row.PageNumber,
				SourcePath:        row.SourcePath,
				Status:            status.EvidenceReady,
				FolderID:          current.folderID,
				FolderPath:        current.folderPath,
				TagIDs:            append([]string(nil), current.tagIDs...),
				SourceACLEnforced: current.sourceACLEnforced,
				AllowedPrincipals: append([]string(nil), current.allowedPrincipals...),
			})
		}
		return out
	}

	// Guard against concurrent ACL revocations, folder/tag changes, or version
	// rollbacks that commit while w.external.IndexChunks is in flight over HTTP.
	// Re-verify metadata after indexing and refresh with bounded retries so a
	// stale snapshot never overwrites a newer revocation in OpenSearch.
	const maxACLRefreshRetries = 2
	currentMeta := meta
	for attempt := 0; ; attempt++ {
		if err := w.external.IndexChunks(ctx, buildIndexable(currentMeta)); err != nil {
			return err
		}
		stillLatest, err := w.isDocumentLatestVersion(ctx, currentMeta.tenantID, currentMeta.documentID, versionID)
		if err != nil {
			return fmt.Errorf("recheck latest version after publish %s: %w", versionID, err)
		}
		if !stillLatest {
			if delErr := w.external.DeleteDocumentVersion(ctx, currentMeta.tenantID, versionID); delErr != nil {
				return fmt.Errorf("delete superseded external version %s after concurrent cutover: %w", versionID, delErr)
			}
			return nil
		}
		freshMeta, _, err := w.loadVersionMetadata(tenantCtx, versionID, nil)
		if err != nil {
			return fmt.Errorf("reload metadata after publish version %s: %w", versionID, err)
		}
		if !versionIndexMetadataChanged(currentMeta, freshMeta) {
			currentMeta = freshMeta
			break
		}
		if attempt >= maxACLRefreshRetries {
			return fmt.Errorf("external index metadata changed concurrently during publish of version %s after %d refresh(es)", versionID, maxACLRefreshRetries)
		}
		currentMeta = freshMeta
	}
	// Remove any prior superseded versions of the same document from the
	// external index after the new version is indexed so keyword recall never
	// returns stale chunks (PostgreSQL joins d.latest_version_id, whereas
	// external indexes filter on chunk status alone).
	priorVersions, err := w.loadSupersededVersionIDs(ctx, currentMeta.tenantID, currentMeta.documentID, versionID)
	if err != nil {
		return fmt.Errorf("load superseded versions for document %s: %w", currentMeta.documentID, err)
	}
	for _, oldVersionID := range priorVersions {
		if err := w.external.DeleteDocumentVersion(ctx, currentMeta.tenantID, oldVersionID); err != nil {
			return fmt.Errorf("delete superseded external version %s: %w", oldVersionID, err)
		}
	}
	return nil
}

// DeleteVersion removes versionID from PostgreSQL (no-op) and then removes its
// chunks from the optional external search sink scoped by tenantID.
func (w *MultiWriter) DeleteVersion(ctx context.Context, versionID string) error {
	if w.pg != nil {
		if err := w.pg.DeleteVersion(ctx, versionID); err != nil {
			return err
		}
	}
	if w.external == nil {
		return nil
	}
	tenantID, err := w.resolveTenantID(ctx, versionID)
	if err != nil {
		return err
	}
	return w.external.DeleteDocumentVersion(ctx, tenantID, versionID)
}

// UpdateFolderPathPrefix executes the PostgreSQL hook (no-op) and forwards to
// the optional external search sink when it supports bulk prefix rewrites.
func (w *MultiWriter) UpdateFolderPathPrefix(ctx context.Context, tenantID, knowledgeBaseID, oldPrefix, newPrefix string) error {
	if w.pg != nil {
		if err := w.pg.UpdateFolderPathPrefix(ctx, tenantID, knowledgeBaseID, oldPrefix, newPrefix); err != nil {
			return err
		}
	}
	if w.external == nil {
		return nil
	}
	if updater, ok := w.external.(folderPathUpdater); ok {
		return updater.UpdateFolderPathPrefix(ctx, tenantID, knowledgeBaseID, oldPrefix, newPrefix)
	}
	return fmt.Errorf("external search sink does not support folder path prefix updates")
}

type versionIndexMetadata struct {
	tenantID          string
	knowledgeBaseID   string
	documentID        string
	versionStatus     string
	aclVersion        int64
	kbACLVersion      int64
	folderID          string
	folderPath        string
	tagIDs            []string
	sourceACLEnforced bool
	allowedPrincipals []string
}

func versionIndexMetadataChanged(before, after versionIndexMetadata) bool {
	return before.aclVersion != after.aclVersion ||
		before.kbACLVersion != after.kbACLVersion ||
		before.sourceACLEnforced != after.sourceACLEnforced ||
		before.folderID != after.folderID ||
		before.folderPath != after.folderPath ||
		!slices.Equal(before.allowedPrincipals, after.allowedPrincipals) ||
		!slices.Equal(before.tagIDs, after.tagIDs)
}

func (w *MultiWriter) resolveTenantID(ctx context.Context, versionID string) (string, error) {
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok && strings.TrimSpace(tenantID) != "" {
		return tenantID, nil
	}
	db := w.maintDB()
	if db == nil {
		return "", fmt.Errorf("delete external version %s: tenant id is required", versionID)
	}
	var version models.DocumentVersion
	if err := tenantdb.Unscoped(db.WithContext(ctx), "evidenceindex multiwriter: resolve version tenant when caller omitted tenant context").
		Model(&models.DocumentVersion{}).
		Select("tenant_id").
		Where("id = ?", versionID).
		First(&version).Error; err != nil {
		return "", fmt.Errorf("resolve tenant for version %s: %w", versionID, err)
	}
	if strings.TrimSpace(version.TenantID) == "" {
		return "", fmt.Errorf("delete external version %s: tenant id is required", versionID)
	}
	return version.TenantID, nil
}

func (w *MultiWriter) loadVersionMetadata(ctx context.Context, versionID string, chunkIDs []string) (versionIndexMetadata, map[string]int, error) {
	if w.pg == nil || w.pg.db == nil {
		return versionIndexMetadata{}, nil, fmt.Errorf("postgres database is not configured")
	}

	var version models.DocumentVersion
	if ctxTenant, ok := tenantdb.TenantFrom(ctx); ok && strings.TrimSpace(ctxTenant) != "" {
		err := tenantdb.InTx(ctx, w.pg.db, ctxTenant, func(tx *gorm.DB) error {
			return tenantdb.MustScoped(tx, ctxTenant).Model(&models.DocumentVersion{}).
				Where("id = ?", versionID).
				First(&version).Error
		})
		if err != nil {
			return versionIndexMetadata{}, nil, fmt.Errorf("load document version %s: %w", versionID, err)
		}
	} else {
		db := w.maintDB()
		if db == nil {
			return versionIndexMetadata{}, nil, fmt.Errorf("postgres database is not configured")
		}
		if err := tenantdb.Unscoped(db.WithContext(ctx), "evidenceindex multiwriter: resolve version tenant when caller omitted tenant context").
			Model(&models.DocumentVersion{}).
			Where("id = ?", versionID).
			First(&version).Error; err != nil {
			return versionIndexMetadata{}, nil, fmt.Errorf("load document version %s: %w", versionID, err)
		}
	}

	meta := versionIndexMetadata{
		tenantID:        version.TenantID,
		knowledgeBaseID: version.KnowledgeBaseID,
		documentID:      version.DocumentID,
		versionStatus:   version.Status,
		aclVersion:      version.ACLVersion,
	}
	revisions := make(map[string]int, len(chunkIDs))

	err := tenantdb.InTx(ctx, w.pg.db, version.TenantID, func(tx *gorm.DB) error {
		if version.KnowledgeBaseID != "" && w.hasTable(tx, "knowledge_bases") {
			var kb models.KnowledgeBase
			if err := tenantdb.MustScoped(tx, version.TenantID).Model(&models.KnowledgeBase{}).
				Select("acl_version").
				Where("id = ?", version.KnowledgeBaseID).
				First(&kb).Error; err == nil {
				meta.kbACLVersion = kb.ACLVersion
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("load knowledge base %s: %w", version.KnowledgeBaseID, err)
			}
		}

		if w.hasTable(tx, "documents") {
			var doc models.Document
			if err := tenantdb.MustScoped(tx, version.TenantID).Model(&models.Document{}).
				Where("id = ?", version.DocumentID).
				First(&doc).Error; err == nil {
				meta.folderID = doc.FolderID
				meta.sourceACLEnforced = doc.SourceACLEnforced
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("load document %s: %w", version.DocumentID, err)
			}
		}

		if meta.folderID != "" && w.hasTable(tx, "folders") {
			var folder models.Folder
			if err := tenantdb.MustScoped(tx, version.TenantID).Model(&models.Folder{}).
				Where("id = ?", meta.folderID).
				First(&folder).Error; err == nil {
				meta.folderPath = folder.Path
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("load folder %s: %w", meta.folderID, err)
			}
		}

		if w.hasTable(tx, "document_tags") {
			var tagIDs []string
			if err := tenantdb.MustScoped(tx, version.TenantID).Model(&models.DocumentTag{}).
				Where("document_id = ?", version.DocumentID).
				Order("tag_id").
				Pluck("tag_id", &tagIDs).Error; err != nil {
				return fmt.Errorf("load document tags for %s: %w", version.DocumentID, err)
			}
			meta.tagIDs = tagIDs
		}

		if meta.sourceACLEnforced && w.hasTable(tx, "document_source_acls") {
			var aclRows []struct {
				PrincipalType string
				PrincipalID   string
			}
			if err := tenantdb.MustScoped(tx, version.TenantID).Table("document_source_acls").
				Select("principal_type, principal_id").
				Where("tenant_id = ? AND document_id = ?", version.TenantID, version.DocumentID).
				Scan(&aclRows).Error; err != nil {
				return fmt.Errorf("load source acls for %s: %w", version.DocumentID, err)
			}
			seen := make(map[string]struct{}, len(aclRows))
			principals := make([]string, 0, len(aclRows))
			for _, row := range aclRows {
				if row.PrincipalType == "" || row.PrincipalID == "" {
					continue
				}
				token := row.PrincipalType + ":" + row.PrincipalID
				if _, dup := seen[token]; dup {
					continue
				}
				seen[token] = struct{}{}
				principals = append(principals, token)
			}
			sort.Strings(principals)
			meta.allowedPrincipals = principals
		}

		if len(chunkIDs) > 0 && w.hasTable(tx, "chunks") {
			const chunkIDBatchSize = 500
			for start := 0; start < len(chunkIDs); start += chunkIDBatchSize {
				end := min(start+chunkIDBatchSize, len(chunkIDs))
				var revRows []struct {
					ID              string
					CurrentRevision int
				}
				if err := tenantdb.MustScoped(tx, version.TenantID).Model(&models.Chunk{}).
					Select("id, current_revision").
					Where("id IN ?", chunkIDs[start:end]).
					Scan(&revRows).Error; err != nil {
					return fmt.Errorf("load chunk revisions: %w", err)
				}
				for _, row := range revRows {
					revisions[row.ID] = row.CurrentRevision
				}
			}
		}
		return nil
	})
	if err != nil {
		return versionIndexMetadata{}, nil, err
	}
	return meta, revisions, nil
}

func (w *MultiWriter) isDocumentLatestVersion(ctx context.Context, tenantID, documentID, versionID string) (bool, error) {
	if w.pg == nil || w.pg.db == nil || strings.TrimSpace(documentID) == "" {
		return true, nil
	}
	var doc models.Document
	err := tenantdb.InTx(ctx, w.pg.db, tenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, tenantID).Select("latest_version_id, deleted_at").Where("id = ?", documentID).First(&doc).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return doc.DeletedAt == nil && doc.LatestVersionID == versionID, nil
}

func (w *MultiWriter) loadSupersededVersionIDs(ctx context.Context, tenantID, documentID, currentVersionID string) ([]string, error) {
	if w.pg == nil || w.pg.db == nil || strings.TrimSpace(documentID) == "" {
		return nil, nil
	}
	var ids []string
	err := tenantdb.InTx(ctx, w.pg.db, tenantID, func(tx *gorm.DB) error {
		var doc models.Document
		if err := tenantdb.MustScoped(tx, tenantID).Select("latest_version_id, deleted_at").Where("id = ?", documentID).First(&doc).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if doc.DeletedAt != nil || doc.LatestVersionID != currentVersionID {
			return nil
		}
		return tenantdb.MustScoped(tx, tenantID).Model(&models.DocumentVersion{}).
			Where("document_id = ? AND id <> ?", documentID, currentVersionID).
			Order("id").
			Pluck("id", &ids).Error
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

func (w *MultiWriter) loadPublishableChunks(ctx context.Context, tenantID, versionID string) ([]models.Chunk, error) {
	var rows []models.Chunk
	err := tenantdb.InTx(ctx, w.pg.db, tenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, tenantID).Model(&models.Chunk{}).
			Where("document_version_id = ? AND parent_id IS NOT NULL AND status IN ?", versionID, []string{ports.StatusEmbedded, status.EvidenceReady}).
			Order("ordinal, id").
			Find(&rows).Error
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func chunkDocumentIDs(chunks []ports.ChunkDocument) []string {
	ids := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		if chunk.ID != "" {
			ids = append(ids, chunk.ID)
		}
	}
	return ids
}
