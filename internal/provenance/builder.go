package provenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

type evidenceSetFallback struct {
	ChunkID           string `json:"chunkId"`
	DocumentID        string `json:"documentId"`
	DocumentVersionID string `json:"documentVersionId"`
	Filename          string `json:"filename"`
	HeadingPath       string `json:"headingPath"`
	PageNumber        int    `json:"pageNumber"`
	SourcePath        string `json:"sourcePath"`
	ChunkRevision     int    `json:"chunkRevision"`
}

// buildAnswerProvenance assembles the complete provenance graph for a single
// assistant message using strictly bounded batched IN queries (<= 10 queries,
// zero N+1) and single-pass O(n) in-memory joins.
func (s *Service) buildAnswerProvenance(ctx context.Context, principal authz.Principal, isAdmin bool, answer models.Message, includeText bool) (AnswerProvenance, error) {
	tenantID := principal.TenantID
	now := time.Now().UTC()
	scoped := func() *gorm.DB {
		return tenantdb.MustScoped(s.db.WithContext(ctx), tenantID)
	}

	// 1. Optional paired user question in the same conversation/request.
	var questionNode *QuestionNode
	if strings.TrimSpace(answer.RequestID) != "" {
		var qMsg models.Message
		if err := scoped().Where("conversation_id = ? AND request_id = ? AND role = ?", answer.ConversationID, answer.RequestID, "user").
			Order("created_at ASC").First(&qMsg).Error; err == nil {
			q := &QuestionNode{
				MessageID:     qMsg.ID,
				UserID:        qMsg.UserID,
				ContentSHA256: sha256Hex(qMsg.Content),
				ContentLength: len(qMsg.Content),
				CreatedAt:     qMsg.CreatedAt.UTC(),
			}
			if includeText {
				q.Content = qMsg.Content
			}
			questionNode = q
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return AnswerProvenance{}, fmt.Errorf("load paired question: %w", err)
		}
	}

	// 2. Load message citations ordered deterministically.
	var citations []models.MessageCitation
	if err := scoped().Where("message_id = ?", answer.ID).
		Order("citation_index ASC, id ASC").Find(&citations).Error; err != nil {
		return AnswerProvenance{}, fmt.Errorf("load message citations: %w", err)
	}

	// Parse evidence_set fallback metadata (helps reconstruct tombstoned stubs if
	// source rows were physically purged after retention expiry).
	fallbackByChunk, fallbackByDoc := parseEvidenceSetFallback(answer.EvidenceSet)

	docIDSet := make(map[string]struct{}, len(citations))
	verIDSet := make(map[string]struct{}, len(citations))
	docByVerFromCit := make(map[string]string, len(citations))
	chunkIDSet := make(map[string]struct{}, len(citations))
	tableAssetIDSet := make(map[string]struct{}, 4)

	for _, cit := range citations {
		if cit.DocumentID != "" {
			docIDSet[cit.DocumentID] = struct{}{}
		}
		if cit.DocumentVersionID != nil && *cit.DocumentVersionID != "" {
			verIDSet[*cit.DocumentVersionID] = struct{}{}
			if cit.DocumentID != "" {
				docByVerFromCit[*cit.DocumentVersionID] = cit.DocumentID
			}
		}
		if cit.ChunkID != nil && *cit.ChunkID != "" {
			chunkIDSet[*cit.ChunkID] = struct{}{}
		}
		if cit.TableAssetID != "" {
			tableAssetIDSet[cit.TableAssetID] = struct{}{}
		}
	}

	// 3. Batch-load table assets (if any table-row citations exist) so we also
	// learn their DocumentVersionIDs before loading versions & pipelines.
	tableAssetsByID := make(map[string]models.TableAsset, len(tableAssetIDSet))
	if len(tableAssetIDSet) > 0 {
		ids := sortedKeys(tableAssetIDSet)
		var rows []models.TableAsset
		if err := forEachBatch(ids, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.TableAsset
			if err := scoped().Where("id IN ?", batch).Find(&part).Error; err != nil {
				return err
			}
			rows = append(rows, part...)
			return nil
		}); err != nil {
			return AnswerProvenance{}, fmt.Errorf("load table assets: %w", err)
		}
		for _, ta := range rows {
			tableAssetsByID[ta.ID] = ta
			if ta.DocumentID != "" {
				docIDSet[ta.DocumentID] = struct{}{}
			}
			if ta.DocumentVersionID != "" {
				verIDSet[ta.DocumentVersionID] = struct{}{}
			}
		}
	}

	// 4. Batch-load chunks + chunk revisions.
	chunksByID := make(map[string]models.Chunk, len(chunkIDSet))
	revsByChunkRev := make(map[chunkRevKey]models.ChunkRevision, len(chunkIDSet))
	if len(chunkIDSet) > 0 {
		ids := sortedKeys(chunkIDSet)
		var chunkRows []models.Chunk
		if err := forEachBatch(ids, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.Chunk
			if err := scoped().Where("id IN ?", batch).Find(&part).Error; err != nil {
				return err
			}
			chunkRows = append(chunkRows, part...)
			return nil
		}); err != nil {
			return AnswerProvenance{}, fmt.Errorf("load chunks: %w", err)
		}
		for _, ch := range chunkRows {
			chunksByID[ch.ID] = ch
			if ch.DocumentVersionID != "" {
				verIDSet[ch.DocumentVersionID] = struct{}{}
			}
		}
		var revRows []models.ChunkRevision
		if err := forEachBatch(ids, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.ChunkRevision
			if err := scoped().Where("chunk_id IN ?", batch).Order("chunk_id ASC, revision ASC").Find(&part).Error; err != nil {
				return err
			}
			revRows = append(revRows, part...)
			return nil
		}); err != nil {
			return AnswerProvenance{}, fmt.Errorf("load chunk revisions: %w", err)
		}
		for _, rev := range revRows {
			revsByChunkRev[chunkRevKey{chunkID: rev.ChunkID, revision: rev.Revision}] = rev
		}
	}

	// 5. Batch-load document versions first so any DocumentID discovered through
	// chunks/versions is included in the single batched documents query.
	versByID := make(map[string]models.DocumentVersion, len(verIDSet))
	if len(verIDSet) > 0 {
		ids := sortedKeys(verIDSet)
		var rows []models.DocumentVersion
		if err := forEachBatch(ids, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.DocumentVersion
			if err := scoped().Where("id IN ?", batch).Find(&part).Error; err != nil {
				return err
			}
			rows = append(rows, part...)
			return nil
		}); err != nil {
			return AnswerProvenance{}, fmt.Errorf("load document versions: %w", err)
		}
		for _, ver := range rows {
			versByID[ver.ID] = ver
			if ver.DocumentID != "" {
				docIDSet[ver.DocumentID] = struct{}{}
			}
		}
	}

	docsByID := make(map[string]models.Document, len(docIDSet))
	if len(docIDSet) > 0 {
		ids := sortedKeys(docIDSet)
		var rows []models.Document
		if err := forEachBatch(ids, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.Document
			if err := scoped().Where("id IN ?", batch).Find(&part).Error; err != nil {
				return err
			}
			rows = append(rows, part...)
			return nil
		}); err != nil {
			return AnswerProvenance{}, fmt.Errorf("load documents: %w", err)
		}
		for _, doc := range rows {
			docsByID[doc.ID] = doc
		}
	}

	// For non-admin callers, enforce B6-c folder-ACL readability in a single
	// batched FilterReadable call so documents moved into restricted folders
	// cannot have their text/quote leaked via provenance export.
	folderRestrictedDocs := make(map[string]struct{})
	if !isAdmin && s.authz != nil && len(docsByID) > 0 {
		scope, scopeErr := s.authz.BuildScope(ctx, principal, authz.QueryTarget{KnowledgeBaseID: answer.KnowledgeBaseID})
		if scopeErr == nil && (len(scope.FolderScopes) > 0 || scope.HasSourceACLRestriction([]string{answer.KnowledgeBaseID})) {
			refs := make([]authz.ResourceRef, 0, len(docsByID))
			for _, doc := range docsByID {
				refs = append(refs, authz.ResourceRef{
					TenantID:        tenantID,
					KnowledgeBaseID: doc.KnowledgeBaseID,
					ResourceType:    "document",
					ResourceID:      doc.ID,
					FolderID:        doc.FolderID,
				})
			}
			if readable, fErr := s.authz.FilterReadable(ctx, scope, refs); fErr == nil {
				allowedSet := make(map[string]struct{}, len(readable))
				for _, r := range readable {
					allowedSet[r.ResourceID] = struct{}{}
				}
				for docID := range docsByID {
					if _, ok := allowedSet[docID]; !ok {
						folderRestrictedDocs[docID] = struct{}{}
					}
				}
			}
		}
	}

	// 6. Batch-load pipeline runs, stage runs, evidence packages, and connector items.
	runsByVersion := make(map[string][]models.PipelineRun, len(verIDSet))
	runIDs := make([]string, 0, len(verIDSet))
	packagesByVersion := make(map[string]models.EvidencePackage, len(verIDSet))
	if len(verIDSet) > 0 {
		verIDs := sortedKeys(verIDSet)
		var runRows []models.PipelineRun
		if err := forEachBatch(verIDs, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.PipelineRun
			if err := scoped().Where("document_version_id IN ?", batch).Order("created_at ASC, id ASC").Find(&part).Error; err != nil {
				return err
			}
			runRows = append(runRows, part...)
			return nil
		}); err != nil {
			return AnswerProvenance{}, fmt.Errorf("load pipeline runs: %w", err)
		}
		for _, pr := range runRows {
			runsByVersion[pr.DocumentVersionID] = append(runsByVersion[pr.DocumentVersionID], pr)
			runIDs = append(runIDs, pr.ID)
		}

		var pkgRows []models.EvidencePackage
		if err := forEachBatch(verIDs, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.EvidencePackage
			if err := scoped().Where("document_version_id IN ?", batch).Order("created_at ASC, id ASC").Find(&part).Error; err != nil {
				return err
			}
			pkgRows = append(pkgRows, part...)
			return nil
		}); err != nil {
			return AnswerProvenance{}, fmt.Errorf("load evidence packages: %w", err)
		}
		for _, pkg := range pkgRows {
			packagesByVersion[pkg.DocumentVersionID] = pkg
		}
	}

	stagesByRun := make(map[string][]models.StageRun, len(runIDs))
	if len(runIDs) > 0 {
		var stageRows []models.StageRun
		if err := forEachBatch(runIDs, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.StageRun
			// stage_runs is a child table scoped via pipeline_run_id (already tenant-verified).
			if err := s.db.WithContext(ctx).Where("pipeline_run_id IN ?", batch).Order("id ASC").Find(&part).Error; err != nil {
				return err
			}
			stageRows = append(stageRows, part...)
			return nil
		}); err != nil {
			return AnswerProvenance{}, fmt.Errorf("load stage runs: %w", err)
		}
		for _, st := range stageRows {
			stagesByRun[st.PipelineRunID] = append(stagesByRun[st.PipelineRunID], st)
		}
	}

	connectorByDoc := make(map[string]models.ConnectorItem, len(docIDSet))
	if len(docIDSet) > 0 {
		docIDs := sortedKeys(docIDSet)
		var connRows []models.ConnectorItem
		if err := forEachBatch(docIDs, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.ConnectorItem
			if err := scoped().Where("document_id IN ?", batch).Order("updated_at DESC, id DESC").Find(&part).Error; err != nil {
				return err
			}
			connRows = append(connRows, part...)
			return nil
		}); err != nil {
			return AnswerProvenance{}, fmt.Errorf("load connector items: %w", err)
		}
		for _, ci := range connRows {
			if ci.DocumentID != nil && *ci.DocumentID != "" {
				if _, exists := connectorByDoc[*ci.DocumentID]; !exists {
					connectorByDoc[*ci.DocumentID] = ci
				}
			}
		}
	}

	// 7. Load related B8 audit anchors (by request_id or resource_id in answer/docs).
	auditAnchors, err := s.loadAuditAnchors(ctx, tenantID, answer, sortedKeys(docIDSet))
	if err != nil {
		return AnswerProvenance{}, err
	}

	// 8. Assemble nodes in deterministic single-pass O(n) order.
	docLifecycle := make(map[string]string, len(docIDSet))
	docNodes := make([]DocumentNode, 0, len(docIDSet))
	for _, docID := range sortedKeys(docIDSet) {
		doc, ok := docsByID[docID]
		if !ok {
			docLifecycle[docID] = LifecyclePurged
			fb := fallbackByDoc[docID]
			docNodes = append(docNodes, DocumentNode{
				DocumentID:      docID,
				KnowledgeBaseID: answer.KnowledgeBaseID,
				Filename:        fb.Filename,
				Status:          "PURGED",
				LifecycleStatus: LifecyclePurged,
				Available:       false,
			})
			continue
		}
		lc := classifyDocumentLifecycle(doc)
		docLifecycle[docID] = lc
		created := doc.CreatedAt.UTC()
		docNodes = append(docNodes, DocumentNode{
			DocumentID:      doc.ID,
			KnowledgeBaseID: doc.KnowledgeBaseID,
			Filename:        doc.Filename,
			MimeType:        doc.MimeType,
			FolderID:        doc.FolderID,
			OwnerID:         doc.OwnerID,
			LatestVersionID: doc.LatestVersionID,
			Status:          doc.Status,
			LifecycleStatus: lc,
			Available:       lc == LifecycleActive || lc == LifecycleSoftDeleted,
			MetadataOnly:    doc.MetadataOnly,
			DeletedAt:       utcPtr(doc.DeletedAt),
			DeletedBy:       doc.DeletedBy,
			PurgeAfter:      utcPtr(doc.PurgeAfter),
			PurgedContentAt: utcPtr(doc.PurgedContentAt),
			CreatedAt:       &created,
		})
	}

	verNodes := make([]DocumentVersionNode, 0, len(verIDSet))
	for _, verID := range sortedKeys(verIDSet) {
		ver, ok := versByID[verID]
		if !ok {
			verNodes = append(verNodes, DocumentVersionNode{
				DocumentVersionID: verID,
				DocumentID:        docByVerFromCit[verID],
				Status:            "PURGED",
				Available:         false,
				LifecycleStatus:   LifecyclePurged,
				CreatedAt:         answer.CreatedAt.UTC(),
			})
			continue
		}
		lc := docLifecycle[ver.DocumentID]
		if lc == "" {
			lc = LifecycleActive
		}
		verNodes = append(verNodes, DocumentVersionNode{
			DocumentVersionID: ver.ID,
			DocumentID:        ver.DocumentID,
			Version:           ver.Version,
			ContentHash:       ver.ContentHash,
			SizeBytes:         ver.SizeBytes,
			ACLVersion:        ver.ACLVersion,
			Status:            ver.Status,
			IndexMode:         ver.IndexMode,
			StorageMode:       ver.StorageMode,
			ParseStatus:       ver.ParseStatus,
			Available:         lc != LifecycleMetadataOnly && lc != LifecyclePurged,
			LifecycleStatus:   lc,
			CreatedAt:         ver.CreatedAt.UTC(),
		})
	}

	pipelineNodes := make([]PipelineRunNode, 0, len(runIDs))
	for _, verID := range sortedKeys(verIDSet) {
		for _, pr := range runsByVersion[verID] {
			rawStages := stagesByRun[pr.ID]
			stageNodes := make([]StageRunNode, 0, len(rawStages))
			for _, st := range rawStages {
				stageNodes = append(stageNodes, StageRunNode{
					Stage:       st.Stage,
					Status:      st.Status,
					Attempts:    st.Attempts,
					ErrorCode:   st.ErrorCode,
					StartedAt:   utcPtr(st.StartedAt),
					CompletedAt: utcPtr(st.CompletedAt),
				})
			}
			pipelineNodes = append(pipelineNodes, PipelineRunNode{
				PipelineRunID:     pr.ID,
				PipelineType:      pr.PipelineType,
				DocumentID:        pr.DocumentID,
				DocumentVersionID: pr.DocumentVersionID,
				RequestID:         pr.RequestID,
				TraceID:           pr.TraceID,
				Status:            pr.Status,
				ErrorCode:         pr.ErrorCode,
				Stages:            stageNodes,
				CreatedAt:         pr.CreatedAt.UTC(),
				UpdatedAt:         pr.UpdatedAt.UTC(),
			})
		}
	}

	pkgNodes := make([]EvidencePackageNode, 0, len(packagesByVersion))
	for _, verID := range sortedKeys(verIDSet) {
		pkg, ok := packagesByVersion[verID]
		if !ok {
			continue
		}
		pkgNodes = append(pkgNodes, EvidencePackageNode{
			PackageID:         pkg.ID,
			DocumentVersionID: pkg.DocumentVersionID,
			ContentHash:       pkg.ContentHash,
			ACLVersion:        pkg.ACLVersion,
			Status:            pkg.Status,
			PublishedAt:       utcPtr(pkg.PublishedAt),
			CreatedAt:         pkg.CreatedAt.UTC(),
		})
	}

	connNodes := make([]ConnectorSourceNode, 0, len(connectorByDoc))
	for _, docID := range sortedKeys(docIDSet) {
		ci, ok := connectorByDoc[docID]
		if !ok {
			continue
		}
		verID := ""
		if ci.DocumentVersionID != nil {
			verID = *ci.DocumentVersionID
		}
		connNodes = append(connNodes, ConnectorSourceNode{
			ConnectorID:       ci.ConnectorID,
			DocumentID:        docID,
			DocumentVersionID: verID,
			ExternalID:        ci.ExternalID,
			RemotePath:        ci.RemotePath,
			RemoteVersion:     ci.RemoteVersion,
			ContentHash:       ci.ContentHash,
			Status:            ci.Status,
			LastSyncedAt:      utcPtr(ci.LastSyncedAt),
		})
	}

	citationNodes := make([]CitationNode, 0, len(citations))
	chunkNodes := make([]ChunkNode, 0, len(chunkIDSet))
	tableSpanNodes := make([]TableSpanNode, 0, len(tableAssetIDSet))
	emittedChunks := make(map[string]struct{}, len(chunkIDSet))
	emittedTableSpans := make(map[string]struct{}, len(tableAssetIDSet))
	drift := DriftSummary{TotalCitations: len(citations)}

	for _, cit := range citations {
		lc := docLifecycle[cit.DocumentID]
		if lc == "" {
			lc = LifecyclePurged
		}
		doc, docExists := docsByID[cit.DocumentID]
		verID := ""
		if cit.DocumentVersionID != nil {
			verID = *cit.DocumentVersionID
		}
		if verID == "" && cit.TableAssetID != "" {
			if ta, ok := tableAssetsByID[cit.TableAssetID]; ok {
				verID = ta.DocumentVersionID
			}
		}
		chunkID := ""
		if cit.ChunkID != nil {
			chunkID = *cit.ChunkID
		}
		citedRev := 0
		if cit.ChunkRevision != nil {
			citedRev = *cit.ChunkRevision
		}
		if chunkID != "" && verID == "" {
			if ch, ok := chunksByID[chunkID]; ok {
				verID = ch.DocumentVersionID
			}
		}

		// Compute drift status for this citation.
		driftStatus := DriftUnchanged
		switch lc {
		case LifecyclePurged:
			driftStatus = DriftSourcePurged
			drift.PurgedCount++
		case LifecycleMetadataOnly:
			driftStatus = DriftContentPurged
			drift.PurgedCount++
		case LifecycleSoftDeleted:
			driftStatus = DriftDocumentDeleted
			drift.DeletedCount++
		default:
			if docExists && verID != "" && doc.LatestVersionID != "" && doc.LatestVersionID != verID {
				driftStatus = DriftNewVersion
				drift.NewVersionCount++
			} else if chunkID != "" {
				if ch, ok := chunksByID[chunkID]; ok && citedRev > 0 && ch.CurrentRevision > citedRev {
					driftStatus = DriftChunkEdited
					drift.ChunkEditedCount++
				} else {
					drift.UnchangedCount++
				}
			} else {
				drift.UnchangedCount++
			}
		}

		// Enforce B32 metadata_only redaction and B6-c folder-ACL revocation:
		// never leak original text/quote after content purge or folder revocation.
		_, folderRestricted := folderRestrictedDocs[cit.DocumentID]
		contentPurged := lc == LifecycleMetadataOnly || lc == LifecyclePurged || folderRestricted
		quote := cit.Quote
		quoteHash := ""
		if quote != "" {
			quoteHash = sha256Hex(quote)
		}
		if contentPurged {
			quote = ""
		}

		citationNodes = append(citationNodes, CitationNode{
			CitationID:        cit.ID,
			CitationIndex:     cit.CitationIndex,
			Rank:              cit.Rank,
			Score:             cit.Score,
			DocumentID:        cit.DocumentID,
			DocumentVersionID: verID,
			ChunkID:           chunkID,
			ChunkRevision:     citedRev,
			TableAssetID:      cit.TableAssetID,
			Sheet:             cit.Sheet,
			RowStart:          cit.RowStart,
			RowEnd:            cit.RowEnd,
			Quote:             quote,
			QuoteSHA256:       quoteHash,
			ContentPurged:     contentPurged,
			LifecycleStatus:   lc,
			DriftStatus:       driftStatus,
			CreatedAt:         cit.CreatedAt.UTC(),
		})

		if chunkID != "" {
			if _, seen := emittedChunks[chunkID]; !seen {
				emittedChunks[chunkID] = struct{}{}
				chunkIncludeText := includeText && !folderRestricted
				chunkNodes = append(chunkNodes, buildChunkNode(chunkID, cit.DocumentID, verID, citedRev, lc, driftStatus, chunkIncludeText, chunksByID, revsByChunkRev, fallbackByChunk, answer.CreatedAt))
			}
		}
		if cit.TableAssetID != "" {
			spanID := fmt.Sprintf("%s:%s:%d-%d", cit.TableAssetID, cit.Sheet, cit.RowStart, cit.RowEnd)
			if _, seen := emittedTableSpans[spanID]; !seen {
				emittedTableSpans[spanID] = struct{}{}
				ta, taOK := tableAssetsByID[cit.TableAssetID]
				span := TableSpanNode{
					SpanID:            spanID,
					TableAssetID:      cit.TableAssetID,
					DocumentID:        cit.DocumentID,
					DocumentVersionID: verID,
					Sheet:             cit.Sheet,
					RowStart:          cit.RowStart,
					RowEnd:            cit.RowEnd,
					Available:         taOK && !contentPurged,
					LifecycleStatus:   lc,
					CreatedAt:         cit.CreatedAt.UTC(),
				}
				if taOK {
					span.RowCount = int64(ta.RowCount)
					span.StorageMode = ta.StorageMode
					if span.DocumentVersionID == "" {
						span.DocumentVersionID = ta.DocumentVersionID
					}
				}
				tableSpanNodes = append(tableSpanNodes, span)
			}
		}
	}
	drift.HasDrift = drift.ChunkEditedCount > 0 || drift.NewVersionCount > 0 || drift.DeletedCount > 0 || drift.PurgedCount > 0

	endedAt := answer.CreatedAt.UTC()
	startedAt := endedAt
	if answer.LatencyMS > 0 {
		startedAt = endedAt.Add(-time.Duration(answer.LatencyMS) * time.Millisecond)
	}
	ansNode := AnswerNode{
		MessageID:                 answer.ID,
		UserID:                    answer.UserID,
		Status:                    answer.Status,
		ContentSHA256:             sha256Hex(answer.Content),
		ContentLength:             len(answer.Content),
		AuthorizationScopeVersion: answer.AuthorizationScopeVersion,
		ErrorCode:                 answer.ErrorCode,
		CreatedAt:                 endedAt,
	}
	// Redact answer body when any cited source was content-purged, hard-purged,
	// or folder-ACL restricted so extractive/quoted document text cannot leak
	// indirectly via includeText=true.
	if includeText && drift.PurgedCount == 0 && len(folderRestrictedDocs) == 0 {
		ansNode.Content = answer.Content
	}

	return AnswerProvenance{
		TenantID:        tenantID,
		KnowledgeBaseID: answer.KnowledgeBaseID,
		ConversationID:  answer.ConversationID,
		TextIncluded:    includeText,
		GeneratedAt:     now,
		Answer:          ansNode,
		Question:        questionNode,
		Generation: GenerationActivity{
			ActivityID:         "gen-" + answer.ID,
			RequestID:          answer.RequestID,
			UserID:             answer.UserID,
			Model:              answer.Model,
			LatencyMS:          answer.LatencyMS,
			Status:             answer.Status,
			StartedAt:          startedAt,
			EndedAt:            endedAt,
			QueryPlan:          rawJSONPtr(answer.QueryPlan),
			CitationValidation: rawJSONPtr(answer.CitationValidation),
			TokenUsage:         rawJSONPtr(answer.TokenUsage),
		},
		Citations:        citationNodes,
		Chunks:           chunkNodes,
		TableSpans:       tableSpanNodes,
		DocumentVersions: verNodes,
		PipelineRuns:     pipelineNodes,
		EvidencePackages: pkgNodes,
		Documents:        docNodes,
		ConnectorSources: connNodes,
		AuditAnchors:     auditAnchors,
		Drift:            drift,
	}, nil
}

func buildChunkNode(
	chunkID, docID, verID string,
	citedRev int,
	lifecycle, driftStatus string,
	includeText bool,
	chunksByID map[string]models.Chunk,
	revsByKey map[chunkRevKey]models.ChunkRevision,
	fallbackByChunk map[string]evidenceSetFallback,
	fallbackTime time.Time,
) ChunkNode {
	contentPurged := lifecycle == LifecycleMetadataOnly || lifecycle == LifecyclePurged
	ch, exists := chunksByID[chunkID]
	if !exists {
		fb := fallbackByChunk[chunkID]
		return ChunkNode{
			ChunkID:           chunkID,
			DocumentID:        docID,
			DocumentVersionID: firstNonEmpty(verID, fb.DocumentVersionID),
			CitedRevision:     citedRev,
			HeadingPath:       fb.HeadingPath,
			PageNumber:        fb.PageNumber,
			SourcePath:        fb.SourcePath,
			ContentPurged:     true,
			Available:         false,
			LifecycleStatus:   LifecyclePurged,
			DriftStatus:       driftStatus,
			CreatedAt:         fallbackTime.UTC(),
		}
	}
	effectiveRev := citedRev
	if effectiveRev <= 0 {
		effectiveRev = ch.CurrentRevision
	}
	content := ch.Content
	contentHash := ch.ContentHash
	editor := ""
	editReason := ""
	createdAt := ch.CreatedAt.UTC()
	if rev, ok := revsByKey[chunkRevKey{chunkID: chunkID, revision: effectiveRev}]; ok {
		content = rev.Content
		contentHash = rev.ContentHash
		editor = rev.Editor
		editReason = rev.Reason
		createdAt = rev.CreatedAt.UTC()
	}
	node := ChunkNode{
		ChunkID:           ch.ID,
		DocumentID:        docID,
		DocumentVersionID: firstNonEmpty(verID, ch.DocumentVersionID),
		Ordinal:           ch.Ordinal,
		CitedRevision:     effectiveRev,
		CurrentRevision:   ch.CurrentRevision,
		ContentHash:       contentHash,
		HeadingPath:       ch.HeadingPath,
		PageNumber:        ch.PageNumber,
		SourcePath:        ch.SourcePath,
		StartOffset:       ch.StartOffset,
		EndOffset:         ch.EndOffset,
		Editor:            editor,
		EditReason:        editReason,
		ContentPurged:     contentPurged,
		Available:         !contentPurged,
		LifecycleStatus:   lifecycle,
		DriftStatus:       driftStatus,
		CreatedAt:         createdAt,
	}
	if includeText && !contentPurged {
		node.Content = content
	}
	return node
}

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
		doc := snapDocs[0]
		var chunks []models.Chunk
		if err := scoped().Where("document_version_id = ? AND created_at <= ?", doc.ActiveVersionID, at).
			Order("ordinal ASC, id ASC").Find(&chunks).Error; err != nil {
			return PointInTimeSnapshot{}, fmt.Errorf("load snapshot chunks: %w", err)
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
				return PointInTimeSnapshot{}, fmt.Errorf("load snapshot chunk revisions: %w", err)
			}
			for _, rev := range revs {
				if _, exists := latestRevAt[rev.ChunkID]; !exists {
					latestRevAt[rev.ChunkID] = rev
				}
			}
		}
		contentPurged := doc.MetadataOnly || doc.CurrentLifecycleStatus == LifecycleMetadataOnly
		snapChunks = make([]SnapshotChunk, 0, len(chunks))
		for _, ch := range chunks {
			activeRev := 1
			contentHash := ch.ContentHash
			content := ch.Content
			editor := ""
			revTime := ch.CreatedAt.UTC()
			if rev, ok := latestRevAt[ch.ID]; ok {
				activeRev = rev.Revision
				contentHash = rev.ContentHash
				content = rev.Content
				editor = rev.Editor
				revTime = rev.CreatedAt.UTC()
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
			if query.IncludeText && !contentPurged {
				sc.Content = content
			}
			snapChunks = append(snapChunks, sc)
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

func (s *Service) loadAuditAnchors(ctx context.Context, tenantID string, answer models.Message, docIDs []string) ([]AuditAnchorNode, error) {
	scoped := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID)
	resourceIDs := make([]string, 0, len(docIDs)+2)
	resourceIDs = append(resourceIDs, answer.ID, answer.ConversationID)
	resourceIDs = append(resourceIDs, docIDs...)

	var rows []models.AuditLog
	q := scoped.Order("created_at ASC, id ASC").Limit(maxLinkedAuditAnchors)
	if strings.TrimSpace(answer.RequestID) != "" {
		q = q.Where("request_id = ? OR resource_id IN ?", answer.RequestID, resourceIDs)
	} else {
		q = q.Where("resource_id IN ?", resourceIDs)
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("load audit anchors: %w", err)
	}
	anchors := make([]AuditAnchorNode, 0, len(rows))
	for _, row := range rows {
		anchors = append(anchors, AuditAnchorNode{
			AuditID:      row.ID,
			ActorID:      row.ActorID,
			Action:       row.Action,
			ResourceType: row.ResourceType,
			ResourceID:   row.ResourceID,
			Allowed:      row.Allowed,
			ChainSeq:     row.ChainSeq,
			EntryHash:    row.EntryHash,
			HashAlg:      row.HashAlg,
			HashKID:      row.HashKID,
			CreatedAt:    row.CreatedAt.UTC(),
		})
	}
	return anchors, nil
}

type chunkRevKey struct {
	chunkID  string
	revision int
}

func classifyDocumentLifecycle(doc models.Document) string {
	if doc.MetadataOnly || doc.PurgedContentAt != nil {
		return LifecycleMetadataOnly
	}
	if doc.DeletedAt != nil {
		return LifecycleSoftDeleted
	}
	return LifecycleActive
}

func parseEvidenceSetFallback(raw *string) (map[string]evidenceSetFallback, map[string]evidenceSetFallback) {
	byChunk := map[string]evidenceSetFallback{}
	byDoc := map[string]evidenceSetFallback{}
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return byChunk, byDoc
	}
	var items []evidenceSetFallback
	if err := json.Unmarshal([]byte(*raw), &items); err != nil {
		var wrapper struct {
			Items []evidenceSetFallback `json:"items"`
		}
		if err2 := json.Unmarshal([]byte(*raw), &wrapper); err2 == nil {
			items = wrapper.Items
		}
	}
	for _, it := range items {
		if it.ChunkID != "" {
			byChunk[it.ChunkID] = it
		}
		if it.DocumentID != "" {
			if _, exists := byDoc[it.DocumentID]; !exists {
				byDoc[it.DocumentID] = it
			}
		}
	}
	return byChunk, byDoc
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func rawJSONPtr(s *string) json.RawMessage {
	if s == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*s)
	if trimmed == "" || !json.Valid([]byte(trimmed)) {
		return nil
	}
	return json.RawMessage(trimmed)
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func forEachBatch(items []string, batchSize int, fn func([]string) error) error {
	if batchSize <= 0 {
		batchSize = maxBatchedINClauseSize
	}
	for start := 0; start < len(items); start += batchSize {
		end := start + batchSize
		if end > len(items) {
			end = len(items)
		}
		if err := fn(items[start:end]); err != nil {
			return err
		}
	}
	return nil
}
