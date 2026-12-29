package views

import (
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/provenance"
)

func TestProvenanceViewsRoundTrip(t *testing.T) {
	now := time.Now().UTC()
	ans := AnswerProvenance(provenance.AnswerProvenance{
		TenantID: "t1", KnowledgeBaseID: "kb1", ConversationID: "c1", GeneratedAt: now,
		Answer:           provenance.AnswerNode{MessageID: "m1", UserID: "u1", Status: "COMPLETED", ContentSHA256: "abc", CreatedAt: now},
		Question:         &provenance.QuestionNode{MessageID: "q1", UserID: "u1", ContentSHA256: "def", CreatedAt: now},
		Generation:       provenance.GenerationActivity{ActivityID: "gen-m1", RequestID: "r1", Model: "m", StartedAt: now, EndedAt: now},
		Citations:        []provenance.CitationNode{{CitationID: "cit-1", CitationIndex: 1, DocumentID: "d1", LifecycleStatus: "active", DriftStatus: "unchanged", CreatedAt: now}},
		Chunks:           []provenance.ChunkNode{{ChunkID: "ch-1", DocumentID: "d1", DocumentVersionID: "v1", CitedRevision: 1, CurrentRevision: 1, Available: true, CreatedAt: now}},
		TableSpans:       []provenance.TableSpanNode{{SpanID: "t1:s:1-2", TableAssetID: "t1", DocumentID: "d1", Sheet: "s", RowStart: 1, RowEnd: 2, CreatedAt: now}},
		DocumentVersions: []provenance.DocumentVersionNode{{DocumentVersionID: "v1", DocumentID: "d1", Version: 1, Status: "EVIDENCE_READY", Available: true, CreatedAt: now}},
		PipelineRuns:     []provenance.PipelineRunNode{{PipelineRunID: "p1", DocumentID: "d1", DocumentVersionID: "v1", Status: "SUCCEEDED", Stages: []provenance.StageRunNode{{Stage: "parse", Status: "SUCCEEDED"}}, CreatedAt: now, UpdatedAt: now}},
		EvidencePackages: []provenance.EvidencePackageNode{{PackageID: "pkg-1", DocumentVersionID: "v1", ContentHash: "h", Status: "READY", CreatedAt: now}},
		Documents:        []provenance.DocumentNode{{DocumentID: "d1", KnowledgeBaseID: "kb1", Filename: "a.md", LifecycleStatus: "active", Available: true, CreatedAt: &now}},
		ConnectorSources: []provenance.ConnectorSourceNode{{ConnectorID: "conn-1", DocumentID: "d1", ExternalID: "e1", Status: "ACTIVE"}},
		AuditAnchors:     []provenance.AuditAnchorNode{{AuditID: 1, ActorID: "u1", Action: "ask", ResourceType: "conversation", ResourceID: "c1", Allowed: true, ChainSeq: 1, CreatedAt: now}},
		Drift:            provenance.DriftSummary{TotalCitations: 1, UnchangedCount: 1},
	})
	if ans.Answer.MessageID != "m1" || ans.Question == nil || len(ans.Citations) != 1 || len(ans.PipelineRuns[0].Stages) != 1 || len(ans.AuditAnchors) != 1 {
		t.Fatalf("unexpected AnswerProvenance view: %+v", ans)
	}

	snap := PointInTimeSnapshot(provenance.PointInTimeSnapshot{
		TenantID: "t1", KnowledgeBaseID: "kb1", KnowledgeBaseName: "KB", SnapshotAt: now, TotalDocuments: 1, Limit: 50,
		Documents:   []provenance.SnapshotDocument{{DocumentID: "d1", Filename: "a.md", ActiveVersionID: "v1", CurrentLifecycleStatus: "active", DriftStatus: "unchanged", CreatedAt: now}},
		Chunks:      []provenance.SnapshotChunk{{ChunkID: "ch-1", DocumentID: "d1", DocumentVersionID: "v1", ActiveRevision: 1, CurrentRevision: 1, ContentHash: "h", DriftStatus: "unchanged", RevisionCreatedAt: now}},
		GeneratedAt: now,
	})
	if snap.TotalDocuments != 1 || len(snap.Documents) != 1 || len(snap.Chunks) != 1 {
		t.Fatalf("unexpected PointInTimeSnapshot view: %+v", snap)
	}
}
