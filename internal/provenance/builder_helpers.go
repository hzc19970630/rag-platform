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

type chunkRevKey struct {
	chunkID  string
	revision int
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
		DigestAlg:     activeDigestAlg(),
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

func (s *Service) loadPipelineArtifacts(ctx context.Context, tenantID string, scoped func() *gorm.DB, verIDSet, docIDSet map[string]struct{}) (pipelineArtifactBundle, error) {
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
	if err := s.loadStageRuns(ctx, tenantID, &artifacts); err != nil {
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

func (s *Service) loadStageRuns(ctx context.Context, tenantID string, artifacts *pipelineArtifactBundle) error {
	if len(artifacts.runIDs) == 0 {
		return nil
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		if fromCtx, ok := tenantdb.TenantFrom(ctx); ok {
			tenantID = strings.TrimSpace(fromCtx)
		}
	}
	if tenantID != "" {
		ctx = tenantdb.WithTenant(ctx, tenantID)
	}
	var stageRows []models.StageRun
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return forEachBatch(artifacts.runIDs, maxBatchedINClauseSize, func(batch []string) error {
			var part []models.StageRun
			// stage_runs is a child table scoped via pipeline_run_id (already tenant-verified);
			// running inside tenantdb.InTx with WithTenant binds app.tenant_id so child-table
			// RLS never fails closed when invoked outside HTTP middleware.
			if err := tx.Where("pipeline_run_id IN ?", batch).Order("id ASC").Find(&part).Error; err != nil {
				return err
			}
			stageRows = append(stageRows, part...)
			return nil
		})
	})
	if err != nil {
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

func activeDigestAlg() string {
	return cryptoagile.DigestAlgorithm(cryptoagile.DefaultProfile())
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
