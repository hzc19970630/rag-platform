package ingestion

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/projectionintent"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	SchemaChunkRevisionPage = "ChunkRevisionPageV1"
	AuditActionChunkEdited  = "chunk_edited"
	AuditResourceChunk      = "chunk"
	maxChunkEditBytes       = 64 * 1024
	maxChunkEditReasonRunes = 500
)

// EditChunkInput updates one editable child chunk by appending a new immutable
// chunk_revisions row. ExpectedRevision prevents concurrent silent overwrites.
type EditChunkInput struct {
	Content          string `json:"content"`
	Reason           string `json:"reason"`
	ExpectedRevision *int   `json:"expectedRevision,omitempty"`
}

// ChunkRevisionView describes one immutable text snapshot of a child chunk.
type ChunkRevisionView struct {
	ID          string    `json:"id"`
	ChunkID     string    `json:"chunkId"`
	Revision    int       `json:"revision"`
	Content     string    `json:"content"`
	ContentHash string    `json:"contentHash"`
	Editor      string    `json:"editor"`
	Reason      string    `json:"reason"`
	Current     bool      `json:"current"`
	CreatedAt   time.Time `json:"createdAt"`
}

// ChunkRevisionPage lists every immutable revision stored for one chunk.
type ChunkRevisionPage struct {
	SchemaVersion   string              `json:"schemaVersion"`
	ChunkID         string              `json:"chunkId"`
	CurrentRevision int                 `json:"currentRevision"`
	Items           []ChunkRevisionView `json:"items"`
}

type chunkTarget struct {
	chunk    models.Chunk
	version  models.DocumentVersion
	document models.Document
}

func effectiveChunkRevision(revision int) int {
	if revision <= 0 {
		return 1
	}
	return revision
}

func chunkEditable(chunk models.Chunk) bool {
	if chunk.ParentID == "" || deref(chunk.TableAssetID) != "" {
		return false
	}
	return chunk.Status == StatusEvidenceReady
}

// ChunkDetailRevision resolves a single chunk on its current EVIDENCE_READY
// version and optionally substitutes the content recorded in an earlier
// immutable revision for citation lookup.
func (s *Service) ChunkDetailRevision(ctx context.Context, principal authz.Principal, chunkID string, revision int) (ChunkView, error) {
	if revision < 0 {
		return ChunkView{}, apperror.Invalidf("revision must be positive")
	}
	target, err := s.authorizeChunkAccess(ctx, principal, chunkID, "read")
	if err != nil {
		return ChunkView{}, err
	}
	view := chunkView(target.chunk, target.document.ID)
	if revision == 0 {
		return view, nil
	}
	if target.chunk.ParentID == "" {
		if revision == 1 {
			return view, nil
		}
		return ChunkView{}, apperror.ErrNotFound
	}
	var revRow models.ChunkRevision
	err = tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("chunk_id = ? AND revision = ?", target.chunk.ID, revision).First(&revRow).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if revision == effectiveChunkRevision(target.chunk.CurrentRevision) {
			return view, nil
		}
		return ChunkView{}, apperror.ErrNotFound
	}
	if err != nil {
		return ChunkView{}, fmt.Errorf("load chunk revision: %w", err)
	}
	view.Content = revRow.Content
	view.ContentHash = revRow.ContentHash
	view.ChunkRevision = revRow.Revision
	return view, nil
}

// ListChunkRevisions returns the immutable revision history for a readable
// chunk on the current EVIDENCE_READY document version, newest first.
func (s *Service) ListChunkRevisions(ctx context.Context, principal authz.Principal, chunkID string) (ChunkRevisionPage, error) {
	target, err := s.authorizeChunkAccess(ctx, principal, chunkID, "read")
	if err != nil {
		return ChunkRevisionPage{}, err
	}
	currentRevision := effectiveChunkRevision(target.chunk.CurrentRevision)
	page := ChunkRevisionPage{
		SchemaVersion:   SchemaChunkRevisionPage,
		ChunkID:         target.chunk.ID,
		CurrentRevision: currentRevision,
		Items:           []ChunkRevisionView{},
	}
	if target.chunk.ParentID == "" {
		return page, nil
	}
	var rows []models.ChunkRevision
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("chunk_id = ?", target.chunk.ID).
		Order("revision DESC").Find(&rows).Error; err != nil {
		return ChunkRevisionPage{}, fmt.Errorf("list chunk revisions: %w", err)
	}
	if len(rows) == 0 {
		page.Items = append(page.Items, ChunkRevisionView{
			ID:          target.chunk.ID + ":r1",
			ChunkID:     target.chunk.ID,
			Revision:    1,
			Content:     target.chunk.Content,
			ContentHash: target.chunk.ContentHash,
			Editor:      "system",
			Reason:      "initial",
			Current:     currentRevision == 1,
			CreatedAt:   target.chunk.CreatedAt,
		})
		return page, nil
	}
	for _, row := range rows {
		page.Items = append(page.Items, ChunkRevisionView{
			ID:          row.ID,
			ChunkID:     row.ChunkID,
			Revision:    row.Revision,
			Content:     row.Content,
			ContentHash: row.ContentHash,
			Editor:      row.Editor,
			Reason:      row.Reason,
			Current:     row.Revision == currentRevision,
			CreatedAt:   row.CreatedAt,
		})
	}
	return page, nil
}

// EditChunk creates an immutable revision with updated text, re-embeds only this
// chunk when vector-indexed, refreshes the published EvidencePackage snapshot,
// appends a projection update intent, and marks derived projections stale.
func (s *Service) EditChunk(ctx context.Context, principal authz.Principal, chunkID string, input EditChunkInput) (ChunkView, error) {
	if err := requireSessionPrincipal(principal); err != nil {
		return ChunkView{}, err
	}
	if strings.TrimSpace(input.Content) == "" {
		return ChunkView{}, apperror.Invalidf("chunk content must not be empty")
	}
	if len(input.Content) > maxChunkEditBytes {
		return ChunkView{}, apperror.Invalidf("chunk content exceeds maximum size (%d bytes)", maxChunkEditBytes)
	}
	if input.ExpectedRevision != nil && *input.ExpectedRevision <= 0 {
		return ChunkView{}, apperror.Invalidf("expectedRevision must be positive")
	}
	reason := strings.TrimSpace(input.Reason)
	if utf8.RuneCountInString(reason) > maxChunkEditReasonRunes {
		return ChunkView{}, apperror.Invalidf("edit reason exceeds maximum length (%d characters)", maxChunkEditReasonRunes)
	}
	if reason == "" {
		reason = "manual edit"
	}
	target, err := s.authorizeChunkForEdit(ctx, principal, chunkID)
	if err != nil {
		return ChunkView{}, err
	}
	if err := s.ensureNotUnderLegalHold(ctx, target.document, principal.SubjectID, "edit_chunk", principal.RequestID, principal.IPAddress, principal.UserAgent, "api"); err != nil {
		return ChunkView{}, err
	}
	currentRevision := effectiveChunkRevision(target.chunk.CurrentRevision)
	if input.ExpectedRevision != nil && *input.ExpectedRevision != currentRevision {
		return ChunkView{}, fmt.Errorf("%w: expected chunk revision %d, current is %d", apperror.ErrConflict, *input.ExpectedRevision, currentRevision)
	}
	if input.Content == target.chunk.Content {
		return ChunkView{}, apperror.Invalidf("chunk content is unchanged")
	}
	targetContent := input.Content
	if s.dlp != nil {
		cleaned, _, dlpErr := s.dlp.ProcessIngestBlocks(ctx, principal.TenantID, target.document.KnowledgeBaseID, principal.SubjectID, target.document.ID, []string{targetContent})
		if dlpErr != nil {
			return ChunkView{}, dlpErr
		}
		if len(cleaned) > 0 {
			targetContent = cleaned[0]
		}
		// If the caller attempted to re-introduce raw PII that DLP masked back
		// to the exact stored text, keep the chunk unchanged without writing a
		// duplicate revision (the dlp_masked audit row is already recorded).
		if targetContent == target.chunk.Content {
			return chunkView(target.chunk, target.document.ID), nil
		}
	}
	return s.commitChunkMutation(ctx, principal, target, chunkMutationSpec{
		targetContent:    targetContent,
		reason:           reason,
		expectedRevision: input.ExpectedRevision,
		appendNew:        true,
	})
}

// ActivateChunkRevision switches a chunk's live pointer back to an earlier
// immutable revision without inserting a duplicate revision row, re-embedding
// that revision's text and refreshing the evidence package and projections.
func (s *Service) ActivateChunkRevision(ctx context.Context, principal authz.Principal, chunkID string, revision int) (ChunkView, error) {
	if err := requireSessionPrincipal(principal); err != nil {
		return ChunkView{}, err
	}
	if revision <= 0 {
		return ChunkView{}, apperror.Invalidf("revision must be positive")
	}
	target, err := s.authorizeChunkForEdit(ctx, principal, chunkID)
	if err != nil {
		return ChunkView{}, err
	}
	if err := s.ensureNotUnderLegalHold(ctx, target.document, principal.SubjectID, "activate_chunk_revision", principal.RequestID, principal.IPAddress, principal.UserAgent, "api"); err != nil {
		return ChunkView{}, err
	}
	var revRow models.ChunkRevision
	err = tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("chunk_id = ? AND revision = ?", target.chunk.ID, revision).First(&revRow).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if revision == 1 {
			var existing int64
			if countErr := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
				Model(&models.ChunkRevision{}).Where("chunk_id = ?", target.chunk.ID).Count(&existing).Error; countErr != nil {
				return ChunkView{}, fmt.Errorf("check chunk revisions: %w", countErr)
			}
			if existing == 0 {
				revRow = models.ChunkRevision{
					ID:          target.chunk.ID + ":r1",
					ChunkID:     target.chunk.ID,
					Revision:    1,
					Content:     target.chunk.Content,
					ContentHash: target.chunk.ContentHash,
				}
			} else {
				return ChunkView{}, apperror.ErrNotFound
			}
		} else {
			return ChunkView{}, apperror.ErrNotFound
		}
	} else if err != nil {
		return ChunkView{}, fmt.Errorf("load chunk revision: %w", err)
	}
	currentRevision := effectiveChunkRevision(target.chunk.CurrentRevision)
	if revision == currentRevision && revRow.Content == target.chunk.Content {
		return chunkView(target.chunk, target.document.ID), nil
	}
	if s.dlp != nil && strings.TrimSpace(revRow.Content) != "" {
		cleaned, findings, dlpErr := s.dlp.ProcessIngestBlocks(ctx, principal.TenantID, target.document.KnowledgeBaseID, principal.SubjectID, target.document.ID, []string{revRow.Content})
		if dlpErr != nil {
			return ChunkView{}, dlpErr
		}
		if findings > 0 && len(cleaned) > 0 && cleaned[0] != revRow.Content {
			return ChunkView{}, fmt.Errorf("%w: historical revision %d contains unmasked sensitive data disallowed by active DLP policy", apperror.ErrDLPBlocked, revision)
		}
	}
	return s.commitChunkMutation(ctx, principal, target, chunkMutationSpec{
		targetRevision: revision,
		targetContent:  revRow.Content,
		reason:         fmt.Sprintf("rollback->r%d", revision),
		appendNew:      false,
	})
}

type chunkMutationSpec struct {
	targetRevision   int
	targetContent    string
	reason           string
	expectedRevision *int
	appendNew        bool
}

func (s *Service) authorizeChunkAccess(ctx context.Context, principal authz.Principal, chunkID, action string) (chunkTarget, error) {
	if strings.TrimSpace(chunkID) == "" {
		return chunkTarget{}, apperror.ErrNotFound
	}
	var chunk models.Chunk
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", chunkID).First(&chunk).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return chunkTarget{}, apperror.ErrNotFound
		}
		return chunkTarget{}, fmt.Errorf("load chunk: %w", err)
	}
	var version models.DocumentVersion
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).First(&version, "id = ?", chunk.DocumentVersionID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return chunkTarget{}, apperror.ErrNotFound
		}
		return chunkTarget{}, fmt.Errorf("load chunk version: %w", err)
	}
	var document models.Document
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ? AND deleted_at IS NULL", version.DocumentID).First(&document).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return chunkTarget{}, apperror.ErrNotFound
		}
		return chunkTarget{}, fmt.Errorf("load chunk document: %w", err)
	}
	if _, err := s.authorizedDocument(ctx, principal, document, action); err != nil {
		return chunkTarget{}, err
	}
	// Chunks outside the current EVIDENCE_READY version are unreachable even by
	// direct id lookup.
	if document.LatestVersionID != version.ID || version.Status != StatusEvidenceReady {
		return chunkTarget{}, apperror.ErrNotReady
	}
	if chunk.Status != StatusParent && chunk.Status != StatusEvidenceReady {
		return chunkTarget{}, apperror.ErrNotReady
	}
	return chunkTarget{chunk: chunk, version: version, document: document}, nil
}

func (s *Service) authorizeChunkForEdit(ctx context.Context, principal authz.Principal, chunkID string) (chunkTarget, error) {
	target, err := s.authorizeChunkAccess(ctx, principal, chunkID, "write")
	if err != nil {
		return chunkTarget{}, err
	}
	if err := validateEditableChunkTarget(ctx, s.db, principal.TenantID, target.chunk, target.version, target.document); err != nil {
		return chunkTarget{}, err
	}
	return target, nil
}

func validateEditableChunkTarget(ctx context.Context, db *gorm.DB, tenantID string, chunk models.Chunk, version models.DocumentVersion, document models.Document) error {
	if document.DeletedAt != nil {
		return apperror.ErrNotFound
	}
	if document.LatestVersionID != version.ID || version.Status != StatusEvidenceReady {
		return apperror.ErrNotReady
	}
	if chunk.ParentID == "" || chunk.Status == StatusParent {
		return apperror.Invalidf("parent chunks cannot be edited")
	}
	if deref(chunk.TableAssetID) != "" {
		return apperror.Invalidf("table row chunks cannot be edited")
	}
	if chunk.Status != StatusEvidenceReady {
		return apperror.ErrNotReady
	}
	return ensureDocumentIdleForMutation(ctx, db, tenantID, document.ID, document.KnowledgeBaseID, version.ID)
}

func (s *Service) commitChunkMutation(ctx context.Context, principal authz.Principal, target chunkTarget, spec chunkMutationSpec) (ChunkView, error) {
	var (
		modelName string
		vector    []float32
	)
	if target.chunk.IndexRole != IndexRoleKeyword {
		binding, adapter, err := s.embeddingFor(ctx, principal.TenantID, target.document.KnowledgeBaseID)
		if err != nil {
			return ChunkView{}, fmt.Errorf("resolve chunk embedding model: %w", err)
		}
		if adapter == nil {
			return ChunkView{}, fmt.Errorf("embedding adapter is not configured")
		}
		if s.index == nil {
			return ChunkView{}, fmt.Errorf("evidence index writer is not configured")
		}
		vectors, err := adapter.Embed(ctx, []string{spec.targetContent})
		if err != nil {
			return ChunkView{}, fmt.Errorf("embed edited chunk: %w", err)
		}
		if len(vectors) != 1 || len(vectors[0]) != binding.Dimension {
			return ChunkView{}, fmt.Errorf("embedding dimension mismatch")
		}
		modelName = binding.Model
		vector = vectors[0]
	}

	targetHash := hashString(spec.targetContent)
	txWriter, hasTxWriter := s.index.(TxEmbeddingWriter)
	now := time.Now().UTC()
	var (
		updatedChunk  models.Chunk
		auditReason   string
		noOp          bool
		blockedHold   *LegalHoldMatch
		blockedDoc    models.Document
		blockedAction string
	)
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		blockedHold = nil
		// Lock knowledge_bases FOR SHARE before locking documents/versions/chunks
		// (matching global lock order: knowledge_bases -> documents -> document_versions
		// -> chunks) so concurrent embedding migration cutovers cannot swap the KB
		// binding between validation and vector persistence.
		if modelName != "" {
			kbQuery := tenantdb.MustScoped(tx, principal.TenantID).Select("embedding_model, embedding_dimension")
			if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
				kbQuery = kbQuery.Clauses(clause.Locking{Strength: "SHARE"})
			}
			var kb models.KnowledgeBase
			if err := kbQuery.First(&kb, "id = ?", target.document.KnowledgeBaseID).Error; err != nil {
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					return fmt.Errorf("lock knowledge base embedding binding: %w", err)
				}
			} else if s.embeddings != nil && ((kb.EmbeddingModel != "" && kb.EmbeddingModel != modelName) || (kb.EmbeddingDimension > 0 && len(vector) > 0 && kb.EmbeddingDimension != len(vector))) {
				return fmt.Errorf("%w: knowledge base embedding model changed concurrently", apperror.ErrConflict)
			}
		}
		doc, lockErr := lockDocumentForUpdate(tx, principal.TenantID, target.document.ID)
		if lockErr != nil {
			if errors.Is(lockErr, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return lockErr
		}
		if doc.DeletedAt != nil {
			return apperror.ErrNotFound
		}
		// Re-check legal hold read-only inside tx (reusing tx connection) to
		// close the TOCTOU window across external embedding HTTP I/O, deferring
		// blocked-deletion audit logging until after InTx releases tx.
		holdAction := "activate_chunk_revision"
		if spec.appendNew {
			holdAction = "edit_chunk"
		}
		match, holdErr := s.checkLegalHoldTx(tenantdb.WithTx(ctx, tx), doc, []string{target.version.ID})
		if holdErr != nil {
			return holdErr
		}
		if match != nil {
			blockedHold = match
			blockedDoc = doc
			blockedAction = holdAction
			return fmt.Errorf("%w: hold=%s case=%s", apperror.ErrLegalHoldActive, match.HoldID, match.CaseNumber)
		}
		lockedVersion, writable, err := lockVersionForWrite(tx, principal.TenantID, target.version.ID)
		if err != nil {
			return err
		}
		if !writable {
			return apperror.ErrNotReady
		}
		chunkQuery := tenantdb.MustScoped(tx, principal.TenantID)
		if tx.Dialector.Name() == "postgres" {
			chunkQuery = chunkQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		var lockedChunk models.Chunk
		if err := chunkQuery.Where("id = ? AND document_version_id = ?", target.chunk.ID, lockedVersion.ID).First(&lockedChunk).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotReady
			}
			return err
		}
		if err := validateEditableChunkTarget(ctx, tx, principal.TenantID, lockedChunk, lockedVersion, doc); err != nil {
			return err
		}
		currentRevision := effectiveChunkRevision(lockedChunk.CurrentRevision)
		if spec.expectedRevision != nil && *spec.expectedRevision != currentRevision {
			return fmt.Errorf("%w: expected chunk revision %d, current is %d", apperror.ErrConflict, *spec.expectedRevision, currentRevision)
		}
		if spec.appendNew && spec.targetContent == lockedChunk.Content {
			return apperror.Invalidf("chunk content is unchanged")
		}
		if !spec.appendNew && spec.targetRevision == currentRevision && spec.targetContent == lockedChunk.Content {
			updatedChunk = lockedChunk
			noOp = true
			return nil
		}

		if err := ensureInitialChunkRevisionTx(tx, principal.TenantID, lockedChunk); err != nil {
			return err
		}

		appliedRevision := spec.targetRevision
		auditReason = spec.reason
		if spec.appendNew {
			var maxRevision int
			if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.ChunkRevision{}).
				Select("COALESCE(MAX(revision), 1)").
				Where("chunk_id = ?", lockedChunk.ID).Scan(&maxRevision).Error; err != nil {
				return fmt.Errorf("next chunk revision: %w", err)
			}
			appliedRevision = maxRevision + 1
			if err := tx.Create(&models.ChunkRevision{
				ID:              fmt.Sprintf("%s:r%d", lockedChunk.ID, appliedRevision),
				TenantID:        principal.TenantID,
				KnowledgeBaseID: lockedChunk.KnowledgeBaseID,
				ChunkID:         lockedChunk.ID,
				Revision:        appliedRevision,
				Content:         spec.targetContent,
				ContentHash:     targetHash,
				Editor:          principal.SubjectID,
				Reason:          spec.reason,
				CreatedAt:       now,
			}).Error; err != nil {
				return fmt.Errorf("create chunk revision: %w", err)
			}
			auditReason = fmt.Sprintf("revision=%d", appliedRevision)
			if strings.TrimSpace(spec.reason) != "" {
				auditReason += " " + strings.TrimSpace(spec.reason)
			}
		}

		updates := map[string]any{
			"content":          spec.targetContent,
			"content_hash":     targetHash,
			"current_revision": appliedRevision,
			"updated_at":       now,
		}
		result := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Chunk{}).
			Where("id = ? AND document_version_id = ?", lockedChunk.ID, lockedVersion.ID).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return apperror.ErrNotReady
		}
		if len(vector) > 0 && hasTxWriter {
			if err := txWriter.WriteChunkEmbeddingsTx(tx, modelName, []EmbeddingRecord{{ChunkID: lockedChunk.ID, Vector: vector}}); err != nil {
				return fmt.Errorf("write edited chunk embedding: %w", err)
			}
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", lockedChunk.ID).First(&updatedChunk).Error; err != nil {
			return err
		}
		pkgID, pkgDigest, err := refreshEditedPackageTx(ctx, tx, principal.TenantID, lockedVersion, now)
		if err != nil {
			return err
		}
		if pkgDigest == "" {
			pkgDigest = targetHash
		}
		intentKey, err := newID("edit")
		if err != nil {
			intentKey = fmt.Sprintf("chunk-edit:%s:r%d:%d", lockedChunk.ID, appliedRevision, now.UnixNano())
		} else {
			intentKey = fmt.Sprintf("chunk-edit:%s:r%d:%s", lockedChunk.ID, appliedRevision, intentKey)
		}
		if _, err := projectionintent.RecordTx(tx, projectionintent.Input{
			TenantID:          principal.TenantID,
			KnowledgeBaseID:   lockedVersion.KnowledgeBaseID,
			Kind:              projectionintent.KindUpdate,
			DocumentID:        doc.ID,
			DocumentVersionID: lockedVersion.ID,
			EvidencePackageID: pkgID,
			ContentHash:       pkgDigest,
			IdempotencyKey:    intentKey,
		}); err != nil {
			return err
		}
		return tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.SubjectID,
			Action:       AuditActionChunkEdited,
			ResourceType: AuditResourceChunk,
			ResourceID:   lockedChunk.ID,
			Allowed:      true,
			Reason:       auditReason,
			RequestID:    principal.RequestID,
			IPAddress:    principal.IPAddress,
			UserAgent:    principal.UserAgent,
		}).Error
	}); err != nil {
		if blockedHold != nil {
			s.RecordLegalHoldBlocked(ctx, blockedDoc, blockedHold, principal.SubjectID, blockedAction, principal.RequestID, principal.IPAddress, principal.UserAgent, "api")
		}
		return ChunkView{}, err
	}
	if noOp {
		return chunkView(updatedChunk, target.document.ID), nil
	}

	var postCommitErr error
	indexCtx := tenantdb.WithTenant(ctx, principal.TenantID)
	if len(vector) > 0 && !hasTxWriter && s.index != nil {
		if err := s.index.WriteEmbeddings(indexCtx, "", modelName, []EmbeddingRecord{{ChunkID: updatedChunk.ID, Vector: vector}}); err != nil {
			slog.Warn("chunk_revision_post_commit_embedding_failed",
				"tenant_id", principal.TenantID,
				"knowledge_base_id", target.document.KnowledgeBaseID,
				"document_id", target.document.ID,
				"document_version_id", updatedChunk.DocumentVersionID,
				"chunk_id", updatedChunk.ID,
				"revision", updatedChunk.CurrentRevision,
				"error", err,
			)
			if s.metrics != nil {
				s.metrics.Inc("ingestion_external_index_errors_total", metrics.Labels("stage", "chunk_revision", "op", "write_embeddings"))
			}
			postCommitErr = fmt.Errorf("write edited chunk embedding: %w", err)
		}
	}
	if postCommitErr == nil && s.index != nil {
		if err := s.index.IndexChunks(indexCtx, updatedChunk.DocumentVersionID, []ChunkDocument{{
			ID:          updatedChunk.ID,
			ParentID:    updatedChunk.ParentID,
			Ordinal:     updatedChunk.Ordinal,
			Content:     updatedChunk.Content,
			ContentHash: updatedChunk.ContentHash,
			HeadingPath: updatedChunk.HeadingPath,
			PageNumber:  updatedChunk.PageNumber,
			SourcePath:  updatedChunk.SourcePath,
			StartOffset: updatedChunk.StartOffset,
			EndOffset:   updatedChunk.EndOffset,
			Status:      updatedChunk.Status,
		}}); err != nil {
			slog.Warn("chunk_revision_post_commit_index_failed",
				"tenant_id", principal.TenantID,
				"knowledge_base_id", target.document.KnowledgeBaseID,
				"document_id", target.document.ID,
				"document_version_id", updatedChunk.DocumentVersionID,
				"chunk_id", updatedChunk.ID,
				"revision", updatedChunk.CurrentRevision,
				"error", err,
			)
			if s.metrics != nil {
				s.metrics.Inc("ingestion_external_index_errors_total", metrics.Labels("stage", "chunk_revision", "op", "index_chunks"))
			}
			postCommitErr = fmt.Errorf("index edited chunk: %w", err)
		}
	}
	// Always mark projections stale once PostgreSQL committed the chunk edit,
	// even if external index sync failed, so derived views do not silently stay fresh.
	if s.projection != nil {
		if err := s.projection.MarkDocumentStale(ctx, principal.TenantID, target.document.KnowledgeBaseID, target.document.ID, target.version.ID, auditReason); err != nil {
			slog.Warn("chunk_revision_mark_stale_failed",
				"tenant_id", principal.TenantID,
				"knowledge_base_id", target.document.KnowledgeBaseID,
				"document_id", target.document.ID,
				"document_version_id", target.version.ID,
				"chunk_id", updatedChunk.ID,
				"error", err,
			)
			if postCommitErr == nil {
				return ChunkView{}, fmt.Errorf("mark edited document projections stale: %w", err)
			}
		}
	}
	if postCommitErr != nil {
		return ChunkView{}, postCommitErr
	}
	return chunkView(updatedChunk, target.document.ID), nil
}

func ensureInitialChunkRevisionTx(tx *gorm.DB, tenantID string, chunk models.Chunk) error {
	var count int64
	if err := tenantdb.MustScoped(tx, tenantID).Model(&models.ChunkRevision{}).Where("chunk_id = ?", chunk.ID).Count(&count).Error; err != nil {
		return fmt.Errorf("count initial chunk revisions: %w", err)
	}
	if count > 0 {
		return nil
	}
	if err := tx.Create(&models.ChunkRevision{
		ID:              chunk.ID + ":r1",
		TenantID:        tenantID,
		KnowledgeBaseID: chunk.KnowledgeBaseID,
		ChunkID:         chunk.ID,
		Revision:        1,
		Content:         chunk.Content,
		ContentHash:     chunk.ContentHash,
		Editor:          "system",
		Reason:          "initial",
		CreatedAt:       chunk.CreatedAt,
	}).Error; err != nil {
		return fmt.Errorf("backfill initial chunk revision: %w", err)
	}
	return nil
}

func refreshEditedPackageTx(_ context.Context, tx *gorm.DB, tenantID string, version models.DocumentVersion, now time.Time) (string, string, error) {
	var pkg models.EvidencePackage
	err := tenantdb.MustScoped(tx, tenantID).Where("document_version_id = ? AND status = ?", version.ID, StatusEvidenceReady).First(&pkg).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("load evidence package for chunk edit: %w", err)
	}
	var rows []models.Chunk
	if err := tenantdb.MustScoped(tx, tenantID).
		Where("document_version_id = ? AND status IN ?", version.ID, []string{StatusParent, StatusEmbedded, StatusEvidenceReady}).
		Order("ordinal, id").Find(&rows).Error; err != nil {
		return "", "", fmt.Errorf("load package chunks for edit: %w", err)
	}
	chunks := projectChunks(rows)
	var value EvidencePackage
	if err := json.Unmarshal([]byte(pkg.PackageJSON), &value); err != nil {
		return "", "", fmt.Errorf("decode evidence package %s: %w", pkg.ID, err)
	}
	digest := revisedPackageDigest(version.ContentHash, chunks)
	value.Chunks = chunks
	value.ContentHash = digest
	data, err := json.Marshal(value)
	if err != nil {
		return "", "", fmt.Errorf("marshal edited evidence package %s: %w", pkg.ID, err)
	}
	if err := tenantdb.MustScoped(tx, tenantID).Model(&models.EvidencePackage{}).Where("id = ?", pkg.ID).
		Updates(map[string]any{"content_hash": digest, "package_json": string(data), "updated_at": now}).Error; err != nil {
		return "", "", fmt.Errorf("save edited evidence package %s: %w", pkg.ID, err)
	}
	return pkg.ID, digest, nil
}

func revisedPackageDigest(versionHash string, chunks []Chunk) string {
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "ver=%s\n", versionHash)
	for _, chunk := range chunks {
		_, _ = fmt.Fprintf(hash, "%s=%s:%d:%s\n", chunk.ID, chunk.ContentHash, chunk.EmbeddingDimension, chunk.ParentID)
	}
	return hex.EncodeToString(hash.Sum(nil))
}
