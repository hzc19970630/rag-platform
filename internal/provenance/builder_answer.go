package provenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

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

	artifacts, err := s.loadPipelineArtifacts(ctx, tenantID, scoped, bundle.verIDSet, bundle.docIDSet)
	if err != nil {
		return AnswerProvenance{}, err
	}
	auditAnchors, err := s.loadAuditAnchors(ctx, tenantID, principal, isAdmin, answer, bundle.docIDSet, restrictedDocs)
	if err != nil {
		return AnswerProvenance{}, err
	}

	docNodes, docLifecycle := assembleDocumentNodes(answer, isAdmin, bundle, restrictedDocs)
	verNodes := assembleDocumentVersionNodes(answer, isAdmin, bundle, docLifecycle, restrictedDocs)
	pipelineNodes := assemblePipelineRunNodes(bundle.verIDSet, isAdmin, artifacts, restrictedDocs)
	pkgNodes := assembleEvidencePackageNodes(bundle, isAdmin, artifacts, restrictedDocs)
	connNodes := assembleConnectorSourceNodes(bundle.docIDSet, isAdmin, artifacts, restrictedDocs)
	citationNodes, chunkNodes, tableSpanNodes, drift := assembleCitationAndEvidenceNodes(answer, isAdmin, includeText, bundle, docLifecycle, restrictedDocs)
	ansNode, startedAt, endedAt := assembleAnswerNode(answer, includeText, drift, restrictedDocs)

	var queryPlan, citationValidation json.RawMessage
	if len(restrictedDocs) == 0 && drift.PurgedCount == 0 {
		queryPlan = rawJSONPtr(answer.QueryPlan)
		citationValidation = rawJSONPtr(answer.CitationValidation)
	}

	return AnswerProvenance{
		TenantID:        tenantID,
		KnowledgeBaseID: answer.KnowledgeBaseID,
		ConversationID:  answer.ConversationID,
		DigestAlg:       activeDigestAlg(),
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
			QueryPlan:          queryPlan,
			CitationValidation: citationValidation,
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
			node.MimeType = ""
			node.FolderID = ""
			node.OwnerID = ""
			node.LatestVersionID = ""
			node.MetadataOnly = false
			node.DeletedAt = nil
			node.DeletedBy = ""
			node.PurgeAfter = nil
			node.PurgedContentAt = nil
		}
		docNodes = append(docNodes, node)
	}
	return docNodes, docLifecycle
}

func assembleDocumentVersionNodes(answer models.Message, isAdmin bool, bundle answerCitationBundle, docLifecycle map[string]string, restrictedDocs map[string]struct{}) []DocumentVersionNode {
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
		node := DocumentVersionNode{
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
		}
		if !isAdmin && restricted {
			node.Version = 0
			node.ContentHash = ""
			node.SizeBytes = 0
			node.ACLVersion = 0
			node.IndexMode = ""
			node.StorageMode = ""
			node.ParseStatus = ""
		}
		verNodes = append(verNodes, node)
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

func resolveVersionDocID(verID string, bundle answerCitationBundle) string {
	if ver, ok := bundle.versByID[verID]; ok && ver.DocumentID != "" {
		return ver.DocumentID
	}
	if docID := bundle.docByVerFromCit[verID]; docID != "" {
		return docID
	}
	for _, ta := range bundle.tableAssetsByID {
		if ta.DocumentVersionID == verID && ta.DocumentID != "" {
			return ta.DocumentID
		}
	}
	return ""
}

func assembleEvidencePackageNodes(bundle answerCitationBundle, isAdmin bool, artifacts pipelineArtifactBundle, restrictedDocs map[string]struct{}) []EvidencePackageNode {
	pkgNodes := make([]EvidencePackageNode, 0, len(artifacts.packagesByVersion))
	for _, verID := range sortedKeys(bundle.verIDSet) {
		pkg, ok := artifacts.packagesByVersion[verID]
		if !ok {
			continue
		}
		if !isAdmin {
			docID := resolveVersionDocID(verID, bundle)
			if _, restricted := restrictedDocs[docID]; restricted || (docID == "" && len(restrictedDocs) > 0) {
				continue
			}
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
		// Enforce B32 metadata_only redaction and ACL revocation: never leak
		// original text/quote, identifying metadata, or post-revocation drift
		// signals after content purge or access revocation.
		_, docRestricted := restrictedDocs[cit.DocumentID]
		redactMetadata := !isAdmin && docRestricted
		driftStatus := DriftUnchanged
		if redactMetadata {
			drift.UnchangedCount++
		} else {
			driftStatus = computeCitationDrift(lc, doc, docExists, verID, chunkID, citedRev, bundle.chunksByID, &drift)
		}
		contentPurged := lc == LifecycleMetadataOnly || lc == LifecyclePurged || docRestricted
		quote := cit.Quote
		quoteHash := ""
		quoteDigestAlg := ""
		if quote != "" && !redactMetadata {
			quoteHash = sha256Hex(quote)
			quoteDigestAlg = activeDigestAlg()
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
			DigestAlg:         quoteDigestAlg,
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
					node.ContentHash = ""
					node.HeadingPath = ""
					node.SourcePath = ""
					node.Editor = ""
					node.EditReason = ""
					node.PageNumber = 0
					node.CurrentRevision = 0
					node.StartOffset = 0
					node.EndOffset = 0
					node.Ordinal = 0
				}
				chunkNodes = append(chunkNodes, node)
			}
		}
		if cit.TableAssetID != "" {
			spanID := fmt.Sprintf("%s:%s:%d-%d", cit.TableAssetID, sheet, cit.RowStart, cit.RowEnd)
			if _, seen := emittedTableSpans[spanID]; !seen {
				emittedTableSpans[spanID] = struct{}{}
				tableSpanNodes = append(tableSpanNodes, buildTableSpanNode(spanID, cit, sheet, verID, lc, contentPurged, redactMetadata, bundle.tableAssetsByID))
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

func buildTableSpanNode(spanID string, cit models.MessageCitation, sheet, verID, lc string, contentPurged, redactMetadata bool, tableAssetsByID map[string]models.TableAsset) TableSpanNode {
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
		if !redactMetadata {
			span.RowCount = int64(ta.RowCount)
			span.StorageMode = ta.StorageMode
		}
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
		DigestAlg:                 activeDigestAlg(),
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
