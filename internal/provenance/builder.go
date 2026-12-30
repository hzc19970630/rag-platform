package provenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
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

type answerCitationBundle struct {
	citations       []models.MessageCitation
	fallbackByChunk map[string]evidenceSetFallback
	fallbackByDoc   map[string]evidenceSetFallback
	docIDSet        map[string]struct{}
	verIDSet        map[string]struct{}
	docByVerFromCit map[string]string
	chunkIDSet      map[string]struct{}
	tableAssetIDSet map[string]struct{}
	tableAssetsByID map[string]models.TableAsset
	chunksByID      map[string]models.Chunk
	revsByChunkRev  map[chunkRevKey]models.ChunkRevision
	versByID        map[string]models.DocumentVersion
	docsByID        map[string]models.Document
}

type pipelineArtifactBundle struct {
	runsByVersion     map[string][]models.PipelineRun
	runIDs            []string
	packagesByVersion map[string]models.EvidencePackage
	stagesByRun       map[string][]models.StageRun
	connectorByDoc    map[string]models.ConnectorItem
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

	questionNode, err := s.loadPairedQuestion(scoped, answer, includeText)
	if err != nil {
		return AnswerProvenance{}, err
	}
	bundle, err := s.loadAnswerCitationsAndChunks(scoped, answer)
	if err != nil {
		return AnswerProvenance{}, err
	}
	restrictedDocs := s.resolveRestrictedDocs(ctx, principal, isAdmin, answer, bundle)

	artifacts, err := s.loadPipelineArtifacts(ctx, scoped, bundle.verIDSet, bundle.docIDSet)
	if err != nil {
		return AnswerProvenance{}, err
	}
	auditAnchors, err := s.loadAuditAnchors(ctx, tenantID, principal, isAdmin, answer, bundle.docIDSet, restrictedDocs)
	if err != nil {
		return AnswerProvenance{}, err
	}

	docNodes, docLifecycle := assembleDocumentNodes(answer, isAdmin, bundle, restrictedDocs)
	verNodes := assembleDocumentVersionNodes(answer, bundle, docLifecycle, restrictedDocs)
	pipelineNodes := assemblePipelineRunNodes(bundle.verIDSet, isAdmin, artifacts, restrictedDocs)
	pkgNodes := assembleEvidencePackageNodes(bundle.verIDSet, artifacts)
	connNodes := assembleConnectorSourceNodes(bundle.docIDSet, isAdmin, artifacts, restrictedDocs)
	citationNodes, chunkNodes, tableSpanNodes, drift := assembleCitationAndEvidenceNodes(answer, isAdmin, includeText, bundle, docLifecycle, restrictedDocs)
	ansNode, startedAt, endedAt := assembleAnswerNode(answer, includeText, drift, restrictedDocs)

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

func (s *Service) loadPairedQuestion(scoped func() *gorm.DB, answer models.Message, includeText bool) (*QuestionNode, error) {
	if strings.TrimSpace(answer.RequestID) == "" {
		return nil, nil
	}
	var qMsg models.Message
	err := scoped().Where("conversation_id = ? AND request_id = ? AND role = ?", answer.ConversationID, answer.RequestID, "user").
		Order("created_at ASC").First(&qMsg).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load paired question: %w", err)
	}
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
	return q, nil
}

func (s *Service) loadAnswerCitationsAndChunks(scoped func() *gorm.DB, answer models.Message) (answerCitationBundle, error) {
	var citations []models.MessageCitation
	if err := scoped().Where("message_id = ?", answer.ID).
		Order("citation_index ASC, id ASC").Find(&citations).Error; err != nil {
		return answerCitationBundle{}, fmt.Errorf("load message citations: %w", err)
	}
	fallbackByChunk, fallbackByDoc := parseEvidenceSetFallback(answer.EvidenceSet)
	bundle := answerCitationBundle{
		citations:       citations,
		fallbackByChunk: fallbackByChunk,
		fallbackByDoc:   fallbackByDoc,
		docIDSet:        make(map[string]struct{}, len(citations)),
		verIDSet:        make(map[string]struct{}, len(citations)),
		docByVerFromCit: make(map[string]string, len(citations)),
		chunkIDSet:      make(map[string]struct{}, len(citations)),
		tableAssetIDSet: make(map[string]struct{}, 4),
	}
	for _, cit := range citations {
		if cit.DocumentID != "" {
			bundle.docIDSet[cit.DocumentID] = struct{}{}
		}
		if cit.DocumentVersionID != nil && *cit.DocumentVersionID != "" {
			bundle.verIDSet[*cit.DocumentVersionID] = struct{}{}
			if cit.DocumentID != "" {
				bundle.docByVerFromCit[*cit.DocumentVersionID] = cit.DocumentID
			}
		}
		if cit.ChunkID != nil && *cit.ChunkID != "" {
			bundle.chunkIDSet[*cit.ChunkID] = struct{}{}
		}
		if cit.TableAssetID != "" {
			bundle.tableAssetIDSet[cit.TableAssetID] = struct{}{}
		}
	}
	if err := s.loadTableAssets(scoped, &bundle); err != nil {
		return answerCitationBundle{}, err
	}
	if err := s.loadChunksAndRevisions(scoped, &bundle); err != nil {
		return answerCitationBundle{}, err
	}
	if err := s.loadDocumentVersionsAndDocs(scoped, &bundle); err != nil {
		return answerCitationBundle{}, err
	}
	return bundle, nil
}

func (s *Service) loadTableAssets(scoped func() *gorm.DB, bundle *answerCitationBundle) error {
	bundle.tableAssetsByID = make(map[string]models.TableAsset, len(bundle.tableAssetIDSet))
	if len(bundle.tableAssetIDSet) == 0 {
		return nil
	}
	var rows []models.TableAsset
	if err := forEachBatch(sortedKeys(bundle.tableAssetIDSet), maxBatchedINClauseSize, func(batch []string) error {
		var part []models.TableAsset
		if err := scoped().Where("id IN ?", batch).Find(&part).Error; err != nil {
			return err
		}
		rows = append(rows, part...)
		return nil
	}); err != nil {
		return fmt.Errorf("load table assets: %w", err)
	}
	for _, ta := range rows {
		bundle.tableAssetsByID[ta.ID] = ta
		if ta.DocumentID != "" {
			bundle.docIDSet[ta.DocumentID] = struct{}{}
		}
		if ta.DocumentVersionID != "" {
			bundle.verIDSet[ta.DocumentVersionID] = struct{}{}
		}
	}
	return nil
}

func (s *Service) loadChunksAndRevisions(scoped func() *gorm.DB, bundle *answerCitationBundle) error {
	bundle.chunksByID = make(map[string]models.Chunk, len(bundle.chunkIDSet))
	bundle.revsByChunkRev = make(map[chunkRevKey]models.ChunkRevision, len(bundle.chunkIDSet))
	if len(bundle.chunkIDSet) == 0 {
		return nil
	}
	ids := sortedKeys(bundle.chunkIDSet)
	var chunkRows []models.Chunk
	if err := forEachBatch(ids, maxBatchedINClauseSize, func(batch []string) error {
		var part []models.Chunk
		if err := scoped().Where("id IN ?", batch).Find(&part).Error; err != nil {
			return err
		}
		chunkRows = append(chunkRows, part...)
		return nil
	}); err != nil {
		return fmt.Errorf("load chunks: %w", err)
	}
	for _, ch := range chunkRows {
		bundle.chunksByID[ch.ID] = ch
		if ch.DocumentVersionID != "" {
			bundle.verIDSet[ch.DocumentVersionID] = struct{}{}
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
		return fmt.Errorf("load chunk revisions: %w", err)
	}
	for _, rev := range revRows {
		bundle.revsByChunkRev[chunkRevKey{chunkID: rev.ChunkID, revision: rev.Revision}] = rev
	}
	return nil
}

func (s *Service) loadDocumentVersionsAndDocs(scoped func() *gorm.DB, bundle *answerCitationBundle) error {
	bundle.versByID = make(map[string]models.DocumentVersion, len(bundle.verIDSet))
	if len(bundle.verIDSet) > 0 {
		var rows []models.DocumentVersion
		if err := forEachBatch(sortedKeys(bundle.verIDSet), maxBatchedINClauseSize, func(batch []string) error {
			var part []models.DocumentVersion
			if err := scoped().Where("id IN ?", batch).Find(&part).Error; err != nil {
				return err
			}
			rows = append(rows, part...)
			return nil
		}); err != nil {
			return fmt.Errorf("load document versions: %w", err)
		}
		for _, ver := range rows {
			bundle.versByID[ver.ID] = ver
			if ver.DocumentID != "" {
				bundle.docIDSet[ver.DocumentID] = struct{}{}
			}
		}
	}
	bundle.docsByID = make(map[string]models.Document, len(bundle.docIDSet))
	if len(bundle.docIDSet) == 0 {
		return nil
	}
	var rows []models.Document
	if err := forEachBatch(sortedKeys(bundle.docIDSet), maxBatchedINClauseSize, func(batch []string) error {
		var part []models.Document
		if err := scoped().Where("id IN ?", batch).Find(&part).Error; err != nil {
			return err
		}
		rows = append(rows, part...)
		return nil
	}); err != nil {
		return fmt.Errorf("load documents: %w", err)
	}
	for _, doc := range rows {
		bundle.docsByID[doc.ID] = doc
	}
	return nil
}

// resolveRestrictedDocs enforces KB membership, folder-ACL, and D4 per-document
// source-ACL readability for non-admin callers across single-KB and multi-KB
// answers — including missing/hard-purged cited documents. It fails CLOSED on
// any authorization error so a transient lookup failure never leaks document
// text, quotes, or metadata.
func (s *Service) resolveRestrictedDocs(ctx context.Context, principal authz.Principal, isAdmin bool, answer models.Message, bundle answerCitationBundle) map[string]struct{} {
	restricted := make(map[string]struct{})
	if isAdmin || s.authz == nil || len(bundle.docIDSet) == 0 {
		return restricted
	}
	// QueryTarget{} builds the caller's full current authorization scope across
	// every readable KB, supporting both single-KB and multi-KB conversations.
	scope, scopeErr := s.authz.BuildScope(ctx, principal, authz.QueryTarget{})
	if scopeErr != nil {
		return markAllDocIDsRestricted(bundle.docIDSet)
	}
	docKB := collectDocKBs(answer.KnowledgeBaseID, bundle)
	allowedKBs := make(map[string]struct{}, len(scope.KnowledgeBaseIDs))
	for _, id := range scope.KnowledgeBaseIDs {
		allowedKBs[id] = struct{}{}
	}
	// Missing/hard-purged documents cannot be checked by FilterReadable; fail
	// closed if their KB is unknown/revoked or subject to folder/source-ACL
	// narrowing so EvidenceSet fallback metadata never leaks.
	for docID := range bundle.docIDSet {
		if _, exists := bundle.docsByID[docID]; exists {
			continue
		}
		kbID := docKB[docID]
		_, allowed := allowedKBs[kbID]
		_, folderRestricted := scope.FolderScopes[kbID]
		if kbID == "" || !allowed || folderRestricted || scope.HasSourceACLRestriction([]string{kbID}) {
			restricted[docID] = struct{}{}
		}
	}
	if len(bundle.docsByID) == 0 {
		return restricted
	}
	distinctKBs := collectDistinctDocKBs(answer.KnowledgeBaseID, bundle.docsByID)
	needsCheck := len(scope.FolderScopes) > 0 || scope.HasSourceACLRestriction(distinctKBs) || anyKBOutsideScope(distinctKBs, scope.KnowledgeBaseIDs)
	if !needsCheck {
		return restricted
	}
	refs := make([]authz.ResourceRef, 0, len(bundle.docsByID))
	for _, doc := range bundle.docsByID {
		refs = append(refs, authz.ResourceRef{
			TenantID:        principal.TenantID,
			KnowledgeBaseID: doc.KnowledgeBaseID,
			ResourceType:    "document",
			ResourceID:      doc.ID,
			FolderID:        doc.FolderID,
		})
	}
	readable, fErr := s.authz.FilterReadable(ctx, scope, refs)
	if fErr != nil {
		return markAllDocIDsRestricted(bundle.docIDSet)
	}
	allowedSet := make(map[string]struct{}, len(readable))
	for _, r := range readable {
		allowedSet[r.ResourceID] = struct{}{}
	}
	for docID := range bundle.docsByID {
		if _, ok := allowedSet[docID]; !ok {
			restricted[docID] = struct{}{}
		}
	}
	return restricted
}

func markAllDocIDsRestricted(docIDSet map[string]struct{}) map[string]struct{} {
	restricted := make(map[string]struct{}, len(docIDSet))
	for docID := range docIDSet {
		restricted[docID] = struct{}{}
	}
	return restricted
}

func collectDocKBs(answerKB string, bundle answerCitationBundle) map[string]string {
	docKB := make(map[string]string, len(bundle.docIDSet))
	for docID, doc := range bundle.docsByID {
		if kb := strings.TrimSpace(doc.KnowledgeBaseID); kb != "" {
			docKB[docID] = kb
		}
	}
	for _, cit := range bundle.citations {
		if cit.DocumentID == "" || docKB[cit.DocumentID] != "" {
			continue
		}
		if kb := strings.TrimSpace(cit.KnowledgeBaseID); kb != "" {
			docKB[cit.DocumentID] = kb
		}
	}
	fallbackKB := strings.TrimSpace(answerKB)
	if fallbackKB != "" {
		for docID := range bundle.docIDSet {
			if docKB[docID] == "" {
				docKB[docID] = fallbackKB
			}
		}
	}
	return docKB
}

func collectDistinctDocKBs(answerKB string, docsByID map[string]models.Document) []string {
	set := make(map[string]struct{}, len(docsByID)+1)
	if kb := strings.TrimSpace(answerKB); kb != "" {
		set[kb] = struct{}{}
	}
	for _, doc := range docsByID {
		if kb := strings.TrimSpace(doc.KnowledgeBaseID); kb != "" {
			set[kb] = struct{}{}
		}
	}
	return sortedKeys(set)
}

func anyKBOutsideScope(kbIDs, allowedKBs []string) bool {
	if len(kbIDs) == 0 {
		return false
	}
	allowed := make(map[string]struct{}, len(allowedKBs))
	for _, id := range allowedKBs {
		allowed[id] = struct{}{}
	}
	for _, id := range kbIDs {
		if _, ok := allowed[id]; !ok {
			return true
		}
	}
	return false
}

func (s *Service) loadPipelineArtifacts(ctx context.Context, scoped func() *gorm.DB, verIDSet, docIDSet map[string]struct{}) (pipelineArtifactBundle, error) {
	artifacts := pipelineArtifactBundle{
		runsByVersion:     make(map[string][]models.PipelineRun, len(verIDSet)),
		runIDs:            make([]string, 0, len(verIDSet)),
		packagesByVersion: make(map[string]models.EvidencePackage, len(verIDSet)),
		stagesByRun:       make(map[string][]models.StageRun),
		connectorByDoc:    make(map[string]models.ConnectorItem, len(docIDSet)),
	}
	if err := s.loadRunsAndPackages(scoped, verIDSet, &artifacts); err != nil {
		return pipelineArtifactBundle{}, err
	}
	if err := s.loadStageRuns(ctx, &artifacts); err != nil {
		return pipelineArtifactBundle{}, err
	}
	if err := s.loadConnectorItems(scoped, docIDSet, &artifacts); err != nil {
		return pipelineArtifactBundle{}, err
	}
	return artifacts, nil
}

func (s *Service) loadRunsAndPackages(scoped func() *gorm.DB, verIDSet map[string]struct{}, artifacts *pipelineArtifactBundle) error {
	if len(verIDSet) == 0 {
		return nil
	}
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
		return fmt.Errorf("load pipeline runs: %w", err)
	}
	for _, pr := range runRows {
		artifacts.runsByVersion[pr.DocumentVersionID] = append(artifacts.runsByVersion[pr.DocumentVersionID], pr)
		artifacts.runIDs = append(artifacts.runIDs, pr.ID)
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
		return fmt.Errorf("load evidence packages: %w", err)
	}
	for _, pkg := range pkgRows {
		artifacts.packagesByVersion[pkg.DocumentVersionID] = pkg
	}
	return nil
}

func (s *Service) loadStageRuns(ctx context.Context, artifacts *pipelineArtifactBundle) error {
	if len(artifacts.runIDs) == 0 {
		return nil
	}
	var stageRows []models.StageRun
	if err := forEachBatch(artifacts.runIDs, maxBatchedINClauseSize, func(batch []string) error {
		var part []models.StageRun
		// stage_runs is a child table scoped via pipeline_run_id (already tenant-verified).
		if err := s.db.WithContext(ctx).Where("pipeline_run_id IN ?", batch).Order("id ASC").Find(&part).Error; err != nil {
			return err
		}
		stageRows = append(stageRows, part...)
		return nil
	}); err != nil {
		return fmt.Errorf("load stage runs: %w", err)
	}
	for _, st := range stageRows {
		artifacts.stagesByRun[st.PipelineRunID] = append(artifacts.stagesByRun[st.PipelineRunID], st)
	}
	return nil
}

func (s *Service) loadConnectorItems(scoped func() *gorm.DB, docIDSet map[string]struct{}, artifacts *pipelineArtifactBundle) error {
	if len(docIDSet) == 0 {
		return nil
	}
	var connRows []models.ConnectorItem
	if err := forEachBatch(sortedKeys(docIDSet), maxBatchedINClauseSize, func(batch []string) error {
		var part []models.ConnectorItem
		if err := scoped().Where("document_id IN ?", batch).Order("updated_at DESC, id DESC").Find(&part).Error; err != nil {
			return err
		}
		connRows = append(connRows, part...)
		return nil
	}); err != nil {
		return fmt.Errorf("load connector items: %w", err)
	}
	for _, ci := range connRows {
		if ci.DocumentID != nil && *ci.DocumentID != "" {
			if _, exists := artifacts.connectorByDoc[*ci.DocumentID]; !exists {
				artifacts.connectorByDoc[*ci.DocumentID] = ci
			}
		}
	}
	return nil
}

func assembleDocumentNodes(answer models.Message, isAdmin bool, bundle answerCitationBundle, restrictedDocs map[string]struct{}) ([]DocumentNode, map[string]string) {
	docLifecycle := make(map[string]string, len(bundle.docIDSet))
	docNodes := make([]DocumentNode, 0, len(bundle.docIDSet))
	for _, docID := range sortedKeys(bundle.docIDSet) {
		doc, ok := bundle.docsByID[docID]
		if !ok {
			docLifecycle[docID] = LifecyclePurged
			fb := bundle.fallbackByDoc[docID]
			filename := fb.Filename
			if !isAdmin {
				if _, restricted := restrictedDocs[docID]; restricted {
					filename = ""
				}
			}
			docNodes = append(docNodes, DocumentNode{
				DocumentID:      docID,
				KnowledgeBaseID: answer.KnowledgeBaseID,
				Filename:        filename,
				Status:          "PURGED",
				LifecycleStatus: LifecyclePurged,
				Available:       false,
			})
			continue
		}
		lc := classifyDocumentLifecycle(doc)
		docLifecycle[docID] = lc
		created := doc.CreatedAt.UTC()
		_, restricted := restrictedDocs[docID]
		node := DocumentNode{
			DocumentID:      doc.ID,
			KnowledgeBaseID: doc.KnowledgeBaseID,
			Filename:        doc.Filename,
			MimeType:        doc.MimeType,
			FolderID:        doc.FolderID,
			OwnerID:         doc.OwnerID,
			LatestVersionID: doc.LatestVersionID,
			Status:          doc.Status,
			LifecycleStatus: lc,
			Available:       (lc == LifecycleActive || lc == LifecycleSoftDeleted) && !restricted,
			MetadataOnly:    doc.MetadataOnly,
			DeletedAt:       utcPtr(doc.DeletedAt),
			DeletedBy:       doc.DeletedBy,
			PurgeAfter:      utcPtr(doc.PurgeAfter),
			PurgedContentAt: utcPtr(doc.PurgedContentAt),
			CreatedAt:       &created,
		}
		if !isAdmin && restricted {
			node.Filename = ""
			node.FolderID = ""
			node.OwnerID = ""
			node.DeletedBy = ""
		}
		docNodes = append(docNodes, node)
	}
	return docNodes, docLifecycle
}

func assembleDocumentVersionNodes(answer models.Message, bundle answerCitationBundle, docLifecycle map[string]string, restrictedDocs map[string]struct{}) []DocumentVersionNode {
	verNodes := make([]DocumentVersionNode, 0, len(bundle.verIDSet))
	for _, verID := range sortedKeys(bundle.verIDSet) {
		ver, ok := bundle.versByID[verID]
		if !ok {
			verNodes = append(verNodes, DocumentVersionNode{
				DocumentVersionID: verID,
				DocumentID:        bundle.docByVerFromCit[verID],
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
		_, restricted := restrictedDocs[ver.DocumentID]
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
			Available:         lc != LifecycleMetadataOnly && lc != LifecyclePurged && !restricted,
			LifecycleStatus:   lc,
			CreatedAt:         ver.CreatedAt.UTC(),
		})
	}
	return verNodes
}

func assemblePipelineRunNodes(verIDSet map[string]struct{}, isAdmin bool, artifacts pipelineArtifactBundle, restrictedDocs map[string]struct{}) []PipelineRunNode {
	pipelineNodes := make([]PipelineRunNode, 0, len(artifacts.runIDs))
	for _, verID := range sortedKeys(verIDSet) {
		for _, pr := range artifacts.runsByVersion[verID] {
			_, restricted := restrictedDocs[pr.DocumentID]
			redact := !isAdmin && restricted
			var stageNodes []StageRunNode
			requestID := pr.RequestID
			traceID := pr.TraceID
			errorCode := pr.ErrorCode
			if redact {
				requestID = ""
				traceID = ""
				errorCode = ""
			} else {
				rawStages := artifacts.stagesByRun[pr.ID]
				stageNodes = make([]StageRunNode, 0, len(rawStages))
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
			}
			pipelineNodes = append(pipelineNodes, PipelineRunNode{
				PipelineRunID:     pr.ID,
				PipelineType:      pr.PipelineType,
				DocumentID:        pr.DocumentID,
				DocumentVersionID: pr.DocumentVersionID,
				RequestID:         requestID,
				TraceID:           traceID,
				Status:            pr.Status,
				ErrorCode:         errorCode,
				Stages:            stageNodes,
				CreatedAt:         pr.CreatedAt.UTC(),
				UpdatedAt:         pr.UpdatedAt.UTC(),
			})
		}
	}
	return pipelineNodes
}

func assembleEvidencePackageNodes(verIDSet map[string]struct{}, artifacts pipelineArtifactBundle) []EvidencePackageNode {
	pkgNodes := make([]EvidencePackageNode, 0, len(artifacts.packagesByVersion))
	for _, verID := range sortedKeys(verIDSet) {
		pkg, ok := artifacts.packagesByVersion[verID]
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
	return pkgNodes
}

func assembleConnectorSourceNodes(docIDSet map[string]struct{}, isAdmin bool, artifacts pipelineArtifactBundle, restrictedDocs map[string]struct{}) []ConnectorSourceNode {
	connNodes := make([]ConnectorSourceNode, 0, len(artifacts.connectorByDoc))
	for _, docID := range sortedKeys(docIDSet) {
		ci, ok := artifacts.connectorByDoc[docID]
		if !ok {
			continue
		}
		verID := ""
		if ci.DocumentVersionID != nil {
			verID = *ci.DocumentVersionID
		}
		externalID := ci.ExternalID
		remotePath := ci.RemotePath
		remoteVersion := ci.RemoteVersion
		contentHash := ci.ContentHash
		if !isAdmin {
			if _, restricted := restrictedDocs[docID]; restricted {
				externalID = ""
				remotePath = ""
				remoteVersion = ""
				contentHash = ""
			}
		}
		connNodes = append(connNodes, ConnectorSourceNode{
			ConnectorID:       ci.ConnectorID,
			DocumentID:        docID,
			DocumentVersionID: verID,
			ExternalID:        externalID,
			RemotePath:        remotePath,
			RemoteVersion:     remoteVersion,
			ContentHash:       contentHash,
			Status:            ci.Status,
			LastSyncedAt:      utcPtr(ci.LastSyncedAt),
		})
	}
	return connNodes
}

func assembleCitationAndEvidenceNodes(
	answer models.Message,
	isAdmin bool,
	includeText bool,
	bundle answerCitationBundle,
	docLifecycle map[string]string,
	restrictedDocs map[string]struct{},
) ([]CitationNode, []ChunkNode, []TableSpanNode, DriftSummary) {
	citationNodes := make([]CitationNode, 0, len(bundle.citations))
	chunkNodes := make([]ChunkNode, 0, len(bundle.chunkIDSet))
	tableSpanNodes := make([]TableSpanNode, 0, len(bundle.tableAssetIDSet))
	emittedChunks := make(map[string]struct{}, len(bundle.chunkIDSet))
	emittedTableSpans := make(map[string]struct{}, len(bundle.tableAssetIDSet))
	drift := DriftSummary{TotalCitations: len(bundle.citations)}

	for _, cit := range bundle.citations {
		lc := docLifecycle[cit.DocumentID]
		if lc == "" {
			lc = LifecyclePurged
		}
		doc, docExists := bundle.docsByID[cit.DocumentID]
		verID, chunkID, citedRev := resolveCitationRefs(cit, bundle)
		driftStatus := computeCitationDrift(lc, doc, docExists, verID, chunkID, citedRev, bundle.chunksByID, &drift)

		// Enforce B32 metadata_only redaction and ACL revocation: never leak
		// original text/quote or identifying metadata after content purge or
		// access revocation.
		_, docRestricted := restrictedDocs[cit.DocumentID]
		redactMetadata := !isAdmin && docRestricted
		contentPurged := lc == LifecycleMetadataOnly || lc == LifecyclePurged || docRestricted
		quote := cit.Quote
		quoteHash := ""
		if quote != "" {
			quoteHash = sha256Hex(quote)
		}
		if contentPurged {
			quote = ""
		}
		sheet := cit.Sheet
		if redactMetadata {
			sheet = ""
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
			Sheet:             sheet,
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
				chunkIncludeText := includeText && !docRestricted
				node := buildChunkNode(chunkID, cit.DocumentID, verID, citedRev, lc, driftStatus, chunkIncludeText, bundle.chunksByID, bundle.revsByChunkRev, bundle.fallbackByChunk, answer.CreatedAt)
				if docRestricted {
					node.ContentPurged = true
					node.Available = false
					node.Content = ""
				}
				if redactMetadata {
					node.HeadingPath = ""
					node.SourcePath = ""
					node.Editor = ""
					node.EditReason = ""
				}
				chunkNodes = append(chunkNodes, node)
			}
		}
		if cit.TableAssetID != "" {
			spanID := fmt.Sprintf("%s:%s:%d-%d", cit.TableAssetID, sheet, cit.RowStart, cit.RowEnd)
			if _, seen := emittedTableSpans[spanID]; !seen {
				emittedTableSpans[spanID] = struct{}{}
				tableSpanNodes = append(tableSpanNodes, buildTableSpanNode(spanID, cit, sheet, verID, lc, contentPurged, bundle.tableAssetsByID))
			}
		}
	}
	drift.HasDrift = drift.ChunkEditedCount > 0 || drift.NewVersionCount > 0 || drift.DeletedCount > 0 || drift.PurgedCount > 0
	return citationNodes, chunkNodes, tableSpanNodes, drift
}

func resolveCitationRefs(cit models.MessageCitation, bundle answerCitationBundle) (verID, chunkID string, citedRev int) {
	if cit.DocumentVersionID != nil {
		verID = *cit.DocumentVersionID
	}
	if verID == "" && cit.TableAssetID != "" {
		if ta, ok := bundle.tableAssetsByID[cit.TableAssetID]; ok {
			verID = ta.DocumentVersionID
		}
	}
	if cit.ChunkID != nil {
		chunkID = *cit.ChunkID
	}
	if cit.ChunkRevision != nil {
		citedRev = *cit.ChunkRevision
	}
	if chunkID != "" && verID == "" {
		if ch, ok := bundle.chunksByID[chunkID]; ok {
			verID = ch.DocumentVersionID
		}
	}
	return verID, chunkID, citedRev
}

func computeCitationDrift(lc string, doc models.Document, docExists bool, verID, chunkID string, citedRev int, chunksByID map[string]models.Chunk, drift *DriftSummary) string {
	switch lc {
	case LifecyclePurged:
		drift.PurgedCount++
		return DriftSourcePurged
	case LifecycleMetadataOnly:
		drift.PurgedCount++
		return DriftContentPurged
	case LifecycleSoftDeleted:
		drift.DeletedCount++
		return DriftDocumentDeleted
	default:
		if docExists && verID != "" && doc.LatestVersionID != "" && doc.LatestVersionID != verID {
			drift.NewVersionCount++
			return DriftNewVersion
		}
		if chunkID != "" {
			if ch, ok := chunksByID[chunkID]; ok && citedRev > 0 && ch.CurrentRevision > citedRev {
				drift.ChunkEditedCount++
				return DriftChunkEdited
			}
		}
		drift.UnchangedCount++
		return DriftUnchanged
	}
}

func buildTableSpanNode(spanID string, cit models.MessageCitation, sheet, verID, lc string, contentPurged bool, tableAssetsByID map[string]models.TableAsset) TableSpanNode {
	ta, taOK := tableAssetsByID[cit.TableAssetID]
	span := TableSpanNode{
		SpanID:            spanID,
		TableAssetID:      cit.TableAssetID,
		DocumentID:        cit.DocumentID,
		DocumentVersionID: verID,
		Sheet:             sheet,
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
	return span
}

func assembleAnswerNode(answer models.Message, includeText bool, drift DriftSummary, restrictedDocs map[string]struct{}) (AnswerNode, time.Time, time.Time) {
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
	// or access-restricted so extractive/quoted document text cannot leak
	// indirectly via includeText=true.
	if includeText && drift.PurgedCount == 0 && len(restrictedDocs) == 0 {
		ansNode.Content = answer.Content
	}
	return ansNode, startedAt, endedAt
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
	var (
		content           string
		contentHash       string
		editor            string
		editReason        string
		createdAt         = ch.CreatedAt.UTC()
		historicalMissing bool
	)
	if rev, ok := revsByKey[chunkRevKey{chunkID: chunkID, revision: effectiveRev}]; ok {
		content = rev.Content
		contentHash = rev.ContentHash
		editor = rev.Editor
		editReason = rev.Reason
		createdAt = rev.CreatedAt.UTC()
	} else if effectiveRev == ch.CurrentRevision || ch.CurrentRevision <= 1 {
		content = ch.Content
		contentHash = ch.ContentHash
	} else {
		// Historical revision snapshot is missing while ch has moved to a newer
		// revision: never fabricate historical evidence from post-edit ch.Content.
		historicalMissing = true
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
		Available:         !contentPurged && !historicalMissing,
		LifecycleStatus:   lifecycle,
		DriftStatus:       driftStatus,
		CreatedAt:         createdAt,
	}
	if includeText && !contentPurged && !historicalMissing {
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
			if query.IncludeText && !contentPurged && !historicalMissing {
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

func (s *Service) loadAuditAnchors(ctx context.Context, tenantID string, principal authz.Principal, isAdmin bool, answer models.Message, docIDSet, restrictedDocs map[string]struct{}) ([]AuditAnchorNode, error) {
	scoped := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID)
	resourceIDs := make([]string, 0, len(docIDSet)+2)
	resourceIDs = append(resourceIDs, answer.ID, answer.ConversationID)
	for _, docID := range sortedKeys(docIDSet) {
		if !isAdmin {
			if _, restricted := restrictedDocs[docID]; restricted {
				continue
			}
		}
		resourceIDs = append(resourceIDs, docID)
	}

	var rows []models.AuditLog
	q := scoped.Order("created_at ASC, id ASC").Limit(maxLinkedAuditAnchors)
	if !isAdmin {
		q = q.Where("actor_id = ?", principal.SubjectID)
	}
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
		if !isAdmin {
			if _, restricted := restrictedDocs[row.ResourceID]; restricted {
				continue
			}
		}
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
	return cryptoagile.DigestHex(cryptoagile.DefaultProfile(), []byte(s))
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
