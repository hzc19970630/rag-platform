package views

import (
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/provenance"
)

func AnswerProvenance(src provenance.AnswerProvenance) httpapi.AnswerProvenance {
	out := httpapi.AnswerProvenance{
		TenantID:        src.TenantID,
		KnowledgeBaseID: src.KnowledgeBaseID,
		ConversationID:  src.ConversationID,
		TextIncluded:    src.TextIncluded,
		GeneratedAt:     src.GeneratedAt,
		Answer: httpapi.ProvenanceAnswerNode{
			MessageID:                 src.Answer.MessageID,
			UserID:                    src.Answer.UserID,
			Status:                    src.Answer.Status,
			ContentSHA256:             src.Answer.ContentSHA256,
			ContentLength:             src.Answer.ContentLength,
			Content:                   src.Answer.Content,
			AuthorizationScopeVersion: src.Answer.AuthorizationScopeVersion,
			ErrorCode:                 src.Answer.ErrorCode,
			CreatedAt:                 src.Answer.CreatedAt,
		},
		Generation: httpapi.ProvenanceGenerationActivity{
			ActivityID:         src.Generation.ActivityID,
			RequestID:          src.Generation.RequestID,
			UserID:             src.Generation.UserID,
			Model:              src.Generation.Model,
			LatencyMS:          src.Generation.LatencyMS,
			Status:             src.Generation.Status,
			StartedAt:          src.Generation.StartedAt,
			EndedAt:            src.Generation.EndedAt,
			QueryPlan:          src.Generation.QueryPlan,
			CitationValidation: src.Generation.CitationValidation,
			TokenUsage:         src.Generation.TokenUsage,
		},
		Citations:        make([]httpapi.ProvenanceCitationNode, 0, len(src.Citations)),
		Chunks:           make([]httpapi.ProvenanceChunkNode, 0, len(src.Chunks)),
		TableSpans:       make([]httpapi.ProvenanceTableSpanNode, 0, len(src.TableSpans)),
		DocumentVersions: make([]httpapi.ProvenanceDocumentVersionNode, 0, len(src.DocumentVersions)),
		PipelineRuns:     make([]httpapi.ProvenancePipelineRunNode, 0, len(src.PipelineRuns)),
		EvidencePackages: make([]httpapi.ProvenanceEvidencePackageNode, 0, len(src.EvidencePackages)),
		Documents:        make([]httpapi.ProvenanceDocumentNode, 0, len(src.Documents)),
		ConnectorSources: make([]httpapi.ProvenanceConnectorSourceNode, 0, len(src.ConnectorSources)),
		AuditAnchors:     make([]httpapi.ProvenanceAuditAnchorNode, 0, len(src.AuditAnchors)),
		Drift: httpapi.ProvenanceDriftSummary{
			HasDrift:         src.Drift.HasDrift,
			TotalCitations:   src.Drift.TotalCitations,
			UnchangedCount:   src.Drift.UnchangedCount,
			ChunkEditedCount: src.Drift.ChunkEditedCount,
			NewVersionCount:  src.Drift.NewVersionCount,
			DeletedCount:     src.Drift.DeletedCount,
			PurgedCount:      src.Drift.PurgedCount,
		},
	}
	if src.Question != nil {
		out.Question = &httpapi.ProvenanceQuestionNode{
			MessageID:     src.Question.MessageID,
			UserID:        src.Question.UserID,
			ContentSHA256: src.Question.ContentSHA256,
			ContentLength: src.Question.ContentLength,
			Content:       src.Question.Content,
			CreatedAt:     src.Question.CreatedAt,
		}
	}
	for _, c := range src.Citations {
		out.Citations = append(out.Citations, httpapi.ProvenanceCitationNode{
			CitationID: c.CitationID, CitationIndex: c.CitationIndex, Rank: c.Rank, Score: c.Score,
			DocumentID: c.DocumentID, DocumentVersionID: c.DocumentVersionID, ChunkID: c.ChunkID,
			ChunkRevision: c.ChunkRevision, TableAssetID: c.TableAssetID, Sheet: c.Sheet,
			RowStart: c.RowStart, RowEnd: c.RowEnd, Quote: c.Quote, QuoteSHA256: c.QuoteSHA256,
			ContentPurged: c.ContentPurged, LifecycleStatus: c.LifecycleStatus, DriftStatus: c.DriftStatus,
			CreatedAt: c.CreatedAt,
		})
	}
	for _, ch := range src.Chunks {
		out.Chunks = append(out.Chunks, httpapi.ProvenanceChunkNode{
			ChunkID: ch.ChunkID, DocumentID: ch.DocumentID, DocumentVersionID: ch.DocumentVersionID,
			Ordinal: ch.Ordinal, CitedRevision: ch.CitedRevision, CurrentRevision: ch.CurrentRevision,
			ContentHash: ch.ContentHash, HeadingPath: ch.HeadingPath, PageNumber: ch.PageNumber,
			SourcePath: ch.SourcePath, StartOffset: ch.StartOffset, EndOffset: ch.EndOffset,
			Editor: ch.Editor, EditReason: ch.EditReason, Content: ch.Content,
			ContentPurged: ch.ContentPurged, Available: ch.Available,
			LifecycleStatus: ch.LifecycleStatus, DriftStatus: ch.DriftStatus, CreatedAt: ch.CreatedAt,
		})
	}
	for _, ts := range src.TableSpans {
		out.TableSpans = append(out.TableSpans, httpapi.ProvenanceTableSpanNode{
			SpanID: ts.SpanID, TableAssetID: ts.TableAssetID, DocumentID: ts.DocumentID,
			DocumentVersionID: ts.DocumentVersionID, Sheet: ts.Sheet, RowStart: ts.RowStart,
			RowEnd: ts.RowEnd, RowCount: ts.RowCount, StorageMode: ts.StorageMode,
			Available: ts.Available, LifecycleStatus: ts.LifecycleStatus, CreatedAt: ts.CreatedAt,
		})
	}
	for _, v := range src.DocumentVersions {
		out.DocumentVersions = append(out.DocumentVersions, httpapi.ProvenanceDocumentVersionNode{
			DocumentVersionID: v.DocumentVersionID, DocumentID: v.DocumentID, Version: v.Version,
			ContentHash: v.ContentHash, SizeBytes: v.SizeBytes, ACLVersion: v.ACLVersion,
			Status: v.Status, IndexMode: v.IndexMode, StorageMode: v.StorageMode,
			ParseStatus: v.ParseStatus, Available: v.Available,
			LifecycleStatus: v.LifecycleStatus, CreatedAt: v.CreatedAt,
		})
	}
	for _, pr := range src.PipelineRuns {
		stages := make([]httpapi.ProvenanceStageRunNode, 0, len(pr.Stages))
		for _, st := range pr.Stages {
			stages = append(stages, httpapi.ProvenanceStageRunNode{
				Stage: st.Stage, Status: st.Status, Attempts: st.Attempts,
				ErrorCode: st.ErrorCode, StartedAt: st.StartedAt, CompletedAt: st.CompletedAt,
			})
		}
		out.PipelineRuns = append(out.PipelineRuns, httpapi.ProvenancePipelineRunNode{
			PipelineRunID: pr.PipelineRunID, PipelineType: pr.PipelineType, DocumentID: pr.DocumentID,
			DocumentVersionID: pr.DocumentVersionID, RequestID: pr.RequestID, TraceID: pr.TraceID,
			Status: pr.Status, ErrorCode: pr.ErrorCode, Stages: stages,
			CreatedAt: pr.CreatedAt, UpdatedAt: pr.UpdatedAt,
		})
	}
	for _, pkg := range src.EvidencePackages {
		out.EvidencePackages = append(out.EvidencePackages, httpapi.ProvenanceEvidencePackageNode{
			PackageID: pkg.PackageID, DocumentVersionID: pkg.DocumentVersionID,
			ContentHash: pkg.ContentHash, ACLVersion: pkg.ACLVersion, Status: pkg.Status,
			PublishedAt: pkg.PublishedAt, CreatedAt: pkg.CreatedAt,
		})
	}
	for _, doc := range src.Documents {
		out.Documents = append(out.Documents, httpapi.ProvenanceDocumentNode{
			DocumentID: doc.DocumentID, KnowledgeBaseID: doc.KnowledgeBaseID, Filename: doc.Filename,
			MimeType: doc.MimeType, FolderID: doc.FolderID, OwnerID: doc.OwnerID,
			LatestVersionID: doc.LatestVersionID, Status: doc.Status, LifecycleStatus: doc.LifecycleStatus,
			Available: doc.Available, MetadataOnly: doc.MetadataOnly, DeletedAt: doc.DeletedAt,
			DeletedBy: doc.DeletedBy, PurgeAfter: doc.PurgeAfter, PurgedContentAt: doc.PurgedContentAt,
			CreatedAt: doc.CreatedAt,
		})
	}
	for _, cs := range src.ConnectorSources {
		out.ConnectorSources = append(out.ConnectorSources, httpapi.ProvenanceConnectorSourceNode{
			ConnectorID: cs.ConnectorID, DocumentID: cs.DocumentID, DocumentVersionID: cs.DocumentVersionID,
			ExternalID: cs.ExternalID, RemotePath: cs.RemotePath, RemoteVersion: cs.RemoteVersion,
			ContentHash: cs.ContentHash, Status: cs.Status, LastSyncedAt: cs.LastSyncedAt,
		})
	}
	for _, a := range src.AuditAnchors {
		out.AuditAnchors = append(out.AuditAnchors, httpapi.ProvenanceAuditAnchorNode{
			AuditID: a.AuditID, ActorID: a.ActorID, Action: a.Action,
			ResourceType: a.ResourceType, ResourceID: a.ResourceID, Allowed: a.Allowed,
			ChainSeq: a.ChainSeq, EntryHash: a.EntryHash, HashAlg: a.HashAlg,
			HashKID: a.HashKID, CreatedAt: a.CreatedAt,
		})
	}
	return out
}

func PointInTimeSnapshot(src provenance.PointInTimeSnapshot) httpapi.PointInTimeSnapshot {
	out := httpapi.PointInTimeSnapshot{
		TenantID:          src.TenantID,
		KnowledgeBaseID:   src.KnowledgeBaseID,
		KnowledgeBaseName: src.KnowledgeBaseName,
		SnapshotAt:        src.SnapshotAt,
		DocumentFilterID:  src.DocumentFilterID,
		TextIncluded:      src.TextIncluded,
		TotalDocuments:    src.TotalDocuments,
		Limit:             src.Limit,
		Offset:            src.Offset,
		Documents:         make([]httpapi.ProvenanceSnapshotDocument, 0, len(src.Documents)),
		GeneratedAt:       src.GeneratedAt,
	}
	for _, d := range src.Documents {
		out.Documents = append(out.Documents, httpapi.ProvenanceSnapshotDocument{
			DocumentID: d.DocumentID, Filename: d.Filename, MimeType: d.MimeType, FolderID: d.FolderID,
			OwnerID: d.OwnerID, ActiveVersionID: d.ActiveVersionID, ActiveVersionNumber: d.ActiveVersionNumber,
			ActiveContentHash: d.ActiveContentHash, ActiveSizeBytes: d.ActiveSizeBytes,
			ActiveACLVersion: d.ActiveACLVersion, ActiveVersionCreatedAt: d.ActiveVersionCreatedAt,
			EvidencePackageID: d.EvidencePackageID, EvidencePublishedAt: d.EvidencePublishedAt,
			PipelineRunID: d.PipelineRunID, PipelineStatus: d.PipelineStatus,
			CurrentLatestVersionID: d.CurrentLatestVersionID, CurrentLifecycleStatus: d.CurrentLifecycleStatus,
			DriftStatus: d.DriftStatus, MetadataOnly: d.MetadataOnly, DeletedAt: d.DeletedAt,
			PurgedContentAt: d.PurgedContentAt, CreatedAt: d.CreatedAt,
		})
	}
	if len(src.Chunks) > 0 {
		out.Chunks = make([]httpapi.ProvenanceSnapshotChunk, 0, len(src.Chunks))
		for _, ch := range src.Chunks {
			out.Chunks = append(out.Chunks, httpapi.ProvenanceSnapshotChunk{
				ChunkID: ch.ChunkID, DocumentID: ch.DocumentID, DocumentVersionID: ch.DocumentVersionID,
				Ordinal: ch.Ordinal, ActiveRevision: ch.ActiveRevision, CurrentRevision: ch.CurrentRevision,
				ContentHash: ch.ContentHash, HeadingPath: ch.HeadingPath, PageNumber: ch.PageNumber,
				SourcePath: ch.SourcePath, Editor: ch.Editor, Content: ch.Content,
				ContentPurged: ch.ContentPurged, DriftStatus: ch.DriftStatus,
				RevisionCreatedAt: ch.RevisionCreatedAt,
			})
		}
	}
	return out
}
