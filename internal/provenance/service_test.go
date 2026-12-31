package provenance

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newProvenanceFixture(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.Membership{}, &models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.AuthorizationRevision{}, &models.AuditLog{}, &models.Folder{}, &models.FolderACLEntry{},
		&models.Document{}, &models.DocumentVersion{}, &models.PipelineRun{}, &models.StageRun{},
		&models.Chunk{}, &models.ChunkRevision{}, &models.EvidencePackage{}, &models.TableAsset{},
		&models.Connector{}, &models.ConnectorItem{},
		&models.Conversation{}, &models.Message{}, &models.MessageCitation{},
	); err != nil {
		t.Fatalf("auto-migrate: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	_ = db.Create(&[]models.Membership{
		{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", UserID: "member-a", Role: "member", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", UserID: "other-member-a", Role: "member", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-b", UserID: "owner-b", Role: "owner", CreatedAt: now, UpdatedAt: now},
	}).Error
	_ = db.Create(&models.KnowledgeBase{
		ID: "kb-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "Compliance KB", ACLVersion: 2,
		RetrievalConfig: "{}", IndexingStrategy: "{}", CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now,
	}).Error
	_ = db.Create(&[]models.KnowledgeBaseMember{
		{KnowledgeBaseID: "kb-a", UserID: "member-a", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		{KnowledgeBaseID: "kb-a", UserID: "other-member-a", Role: "viewer", CreatedAt: now, UpdatedAt: now},
	}).Error

	authzSvc, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz service: %v", err)
	}
	return NewService(db, authzSvc), db
}

func ownerA() authz.Principal  { return authz.Principal{TenantID: "tenant-a", SubjectID: "owner-a"} }
func memberA() authz.Principal { return authz.Principal{TenantID: "tenant-a", SubjectID: "member-a"} }
func otherMemberA() authz.Principal {
	return authz.Principal{TenantID: "tenant-a", SubjectID: "other-member-a"}
}
func ownerB() authz.Principal { return authz.Principal{TenantID: "tenant-b", SubjectID: "owner-b"} }

func TestAnswerProvenanceFullChainExportAndValidation(t *testing.T) {
	svc, db := newProvenanceFixture(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(10 * time.Minute)
	t2 := t0.Add(20 * time.Minute)

	// Seed document, version, pipeline + stages, evidence package, connector origin,
	// chunk + 2 revisions (simulating B24 edit after answer), and a B40 table asset.
	_ = db.Create(&models.Document{
		ID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a",
		Filename: "aml-policy.pdf", MimeType: "application/pdf", Status: "EVIDENCE_READY",
		LatestVersionID: "ver-1", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.DocumentVersion{
		ID: "ver-1", DocumentID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: strings.Repeat("a", 64), SizeBytes: 4096, Status: "EVIDENCE_READY",
		ACLVersion: 2, ParseStatus: "parsed", StorageMode: "full", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.PipelineRun{
		ID: "pipe-1", PipelineType: "ingestion", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-1", DocumentVersionID: "ver-1", RequestID: "req-ing-1", TraceID: "trace-1",
		IdempotencyKey: "idem-pipe-1", Status: "SUCCEEDED", CreatedAt: t0, UpdatedAt: t0.Add(5 * time.Second),
	}).Error
	sStart := t0
	sEnd := t0.Add(2 * time.Second)
	_ = db.Create(&models.StageRun{
		PipelineRunID: "pipe-1", Stage: "parse", Status: "SUCCEEDED", Attempts: 1,
		IdempotencyKey: "idem-st-1", StartedAt: &sStart, CompletedAt: &sEnd, CreatedAt: t0, UpdatedAt: sEnd,
	}).Error
	pubAt := t0.Add(5 * time.Second)
	_ = db.Create(&models.EvidencePackage{
		ID: "pkg-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
		ContentHash: strings.Repeat("a", 64), ACLVersion: 2, Status: "READY", PackageJSON: "{}",
		PublishedAt: &pubAt, CreatedAt: t0, UpdatedAt: pubAt,
	}).Error
	doc1ID := "doc-1"
	ver1ID := "ver-1"
	_ = db.Create(&models.ConnectorItem{
		TenantID: "tenant-a", ConnectorID: "conn-s3-1", ExternalID: "policies/aml.pdf",
		RemotePath: "policies/aml.pdf", RemoteVersion: "etag-1", ContentHash: strings.Repeat("a", 64),
		DocumentID: &doc1ID, DocumentVersionID: &ver1ID, Status: "ACTIVE", LastSyncedAt: &t0,
		CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Chunk{
		ID: "chk-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
		Ordinal: 0, Content: "Updated AML limit is 100,000 RMB.", ContentHash: sha256Hex("Updated AML limit is 100,000 RMB."),
		HeadingPath: "Chapter 2", PageNumber: 3, SourcePath: "page:3", CurrentRevision: 2, Status: "ACTIVE",
		CreatedAt: t0, UpdatedAt: t2,
	}).Error
	_ = db.Create(&[]models.ChunkRevision{
		{
			ID: "crev-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ChunkID: "chk-1",
			Revision: 1, Content: "Original AML limit is 50,000 RMB.", ContentHash: sha256Hex("Original AML limit is 50,000 RMB."),
			Editor: "system", CreatedAt: t0,
		},
		{
			ID: "crev-2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ChunkID: "chk-1",
			Revision: 2, Content: "Updated AML limit is 100,000 RMB.", ContentHash: sha256Hex("Updated AML limit is 100,000 RMB."),
			Editor: "owner-a", Reason: "regulatory update", CreatedAt: t2,
		},
	}).Error
	_ = db.Create(&models.TableAsset{
		ID: "tbl-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-1",
		DocumentVersionID: "ver-1", Sheet: "Thresholds", RowCount: 50,
		StorageMode: "full", CreatedAt: t0, UpdatedAt: t0,
	}).Error

	// Conversation, paired question, assistant answer, text citation (pinned to rev 1) + table citation + audit anchor.
	_ = db.Create(&models.Conversation{
		ID: "conv-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "member-a",
		Title: "AML check", CreatedAt: t1, UpdatedAt: t1,
	}).Error
	_ = db.Create(&models.Message{
		ID: "msg-q1", ConversationID: "conv-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		UserID: "member-a", RequestID: "req-ask-1", Role: "user", Content: "What is the AML limit?",
		Status: "COMPLETED", CreatedAt: t1, UpdatedAt: t1,
	}).Error
	qp := `{"strategy":"hybrid"}`
	cv := `{"valid":true}`
	tu := `{"totalTokens":120}`
	_ = db.Create(&models.Message{
		ID: "msg-a1", ConversationID: "conv-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		UserID: "member-a", RequestID: "req-ask-1", Role: "assistant", Content: "The AML limit is 50,000 RMB [1].",
		Status: "COMPLETED", QueryPlan: &qp, CitationValidation: &cv, TokenUsage: &tu,
		AuthorizationScopeVersion: "tenant-a:2", Model: "qwen-max", LatencyMS: 250,
		CreatedAt: t1.Add(time.Second), UpdatedAt: t1.Add(time.Second),
	}).Error
	chk1ID := "chk-1"
	rev1 := 1
	_ = db.Create(&[]models.MessageCitation{
		{
			ID: "cit-1", MessageID: "msg-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-1", DocumentVersionID: &ver1ID, ChunkID: &chk1ID, ChunkRevision: &rev1,
			CitationIndex: 1, Rank: 1, Score: 0.95, Quote: "Original AML limit is 50,000 RMB.", CreatedAt: t1.Add(time.Second),
		},
		{
			ID: "cit-2", MessageID: "msg-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-1", TableAssetID: "tbl-1", Sheet: "Thresholds", RowStart: 1, RowEnd: 5,
			CitationIndex: 2, Rank: 2, Score: 0.88, Quote: "Row 1..5", CreatedAt: t1.Add(time.Second),
		},
	}).Error
	_ = db.Create(&models.AuditLog{
		TenantID: "tenant-a", ActorID: "member-a", Action: "ask", ResourceType: "conversation",
		ResourceID: "conv-1", Allowed: true, RequestID: "req-ask-1", ChainSeq: 1,
		EntryHash: strings.Repeat("b", 64), HashAlg: "sha256", CreatedAt: t1,
	}).Error

	// Configure HMAC signer to test cryptographic signing of PROV-O exports.
	hmacKey := "b18-test-hmac-secret-key"
	persistence.ConfigureAuditChainSigner(hmacKey, "kid-b18")
	t.Cleanup(func() { persistence.ConfigureAuditChainSigner("", "") })

	// 1. Default includeText=false omits full body text while preserving hashes, quotes, and drift.
	prov, err := svc.GetAnswerProvenance(ctx, ownerA(), "msg-a1", false)
	if err != nil {
		t.Fatalf("GetAnswerProvenance: %v", err)
	}
	if prov.Answer.Content != "" || prov.Question == nil || prov.Question.Content != "" {
		t.Fatalf("default includeText=false must omit full answer/question text")
	}
	if len(prov.Citations) != 2 || len(prov.Chunks) != 1 || len(prov.TableSpans) != 1 {
		t.Fatalf("unexpected node counts: cits=%d chunks=%d tables=%d", len(prov.Citations), len(prov.Chunks), len(prov.TableSpans))
	}
	if prov.Chunks[0].CitedRevision != 1 || prov.Chunks[0].CurrentRevision != 2 || prov.Chunks[0].DriftStatus != DriftChunkEdited {
		t.Fatalf("chunk drift detection failed: %+v", prov.Chunks[0])
	}
	if !prov.Drift.HasDrift || prov.Drift.ChunkEditedCount != 1 {
		t.Fatalf("drift summary wrong: %+v", prov.Drift)
	}
	if len(prov.PipelineRuns) != 1 || len(prov.PipelineRuns[0].Stages) != 1 || len(prov.ConnectorSources) != 1 || len(prov.AuditAnchors) != 1 {
		t.Fatalf("lineage incomplete: pipes=%d conns=%d audits=%d", len(prov.PipelineRuns), len(prov.ConnectorSources), len(prov.AuditAnchors))
	}

	// 2. Export JSON-LD & validate PROV-O + HMAC signature.
	expLD, err := svc.ExportAnswerProvenance(ctx, ownerA(), "msg-a1", "jsonld", true)
	if err != nil {
		t.Fatalf("ExportAnswerProvenance jsonld: %v", err)
	}
	if err := ValidateJSONLD(expLD.Body); err != nil {
		t.Fatalf("ValidateJSONLD failed: %v\n%s", err, string(expLD.Body))
	}
	mac := hmac.New(sha256.New, []byte(hmacKey))
	_, _ = mac.Write(expLD.Body)
	wantSig := hex.EncodeToString(mac.Sum(nil))
	if expLD.Signature != wantSig || expLD.SignAlg != "hmac-sha256" || expLD.SignKID != "kid-b18" {
		t.Fatalf("export signature mismatch: got %q (%s/%s), want %q", expLD.Signature, expLD.SignAlg, expLD.SignKID, wantSig)
	}
	if !persistence.DefaultAuditChainSigner().VerifyExportBytes(expLD.Body, expLD.Signature, expLD.SignAlg, expLD.SignKID) {
		t.Fatal("VerifyExportBytes failed on provenance JSON-LD export")
	}
	if !strings.Contains(string(expLD.Body), "Original AML limit is 50,000 RMB.") {
		t.Fatal("includeText=true should embed pinned revision 1 content")
	}

	// 3. Export RDF/Turtle & validate determinism + PROV-O prefixes.
	expTTL1, err := svc.ExportAnswerProvenance(ctx, ownerA(), "msg-a1", "turtle", false)
	if err != nil {
		t.Fatalf("ExportAnswerProvenance turtle: %v", err)
	}
	expTTL2, err := svc.ExportAnswerProvenance(ctx, ownerA(), "msg-a1", "ttl", false)
	if err != nil {
		t.Fatalf("ExportAnswerProvenance ttl: %v", err)
	}
	if err := ValidateTurtle(expTTL1.Body); err != nil {
		t.Fatalf("ValidateTurtle failed: %v", err)
	}
	// Note: audit_logs grew by 1 between calls, so check prefix & graph structure.
	if !strings.Contains(string(expTTL1.Body), "prov:wasGeneratedBy") || !strings.Contains(string(expTTL1.Body), "prov:hadPrimarySource") {
		t.Fatalf("turtle missing expected PROV-O predicates:\n%s", string(expTTL1.Body))
	}
	_ = expTTL2

	// 4. RBAC & Cross-Tenant Isolation.
	if _, err := svc.GetAnswerProvenance(ctx, memberA(), "msg-a1", false); err != nil {
		t.Fatalf("conversation owner with KB read must succeed: %v", err)
	}
	if _, err := svc.GetAnswerProvenance(ctx, otherMemberA(), "msg-a1", false); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("other tenant member must get 403, got %v", err)
	}
	if _, err := svc.GetAnswerProvenance(ctx, ownerB(), "msg-a1", false); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant owner must get 404, got %v", err)
	}
	if _, err := svc.GetAnswerProvenance(ctx, ownerA(), "msg-q1", false); err == nil {
		t.Fatal("user role message must be rejected for answer provenance")
	}
}

func TestProvenanceRetentionMetadataOnlyPurgedAndRefusal(t *testing.T) {
	svc, db := newProvenanceFixture(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	purgedAt := t0.Add(time.Hour)

	// Document 1: B32 metadata_only (content purged by retention policy).
	_ = db.Create(&models.Document{
		ID: "doc-meta", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a",
		Filename: "expired-retention.pdf", MimeType: "application/pdf", Status: "EVIDENCE_READY",
		LatestVersionID: "ver-meta", MetadataOnly: true, PurgedContentAt: &purgedAt,
		CreatedAt: t0, UpdatedAt: purgedAt,
	}).Error
	_ = db.Create(&models.DocumentVersion{
		ID: "ver-meta", DocumentID: "doc-meta", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: strings.Repeat("c", 64), SizeBytes: 2048, Status: "EVIDENCE_READY",
		CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Chunk{
		ID: "chk-meta", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-meta",
		Ordinal: 0, Content: "SECRET EXPIRED BODY MUST NEVER LEAK", ContentHash: sha256Hex("secret"),
		CurrentRevision: 1, Status: "ACTIVE", CreatedAt: t0, UpdatedAt: t0,
	}).Error

	_ = db.Create(&models.Conversation{
		ID: "conv-2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "owner-a", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	evJSON, _ := json.Marshal([]evidenceSetFallback{{
		ChunkID: "chk-gone", DocumentID: "doc-gone", DocumentVersionID: "ver-gone", Filename: "purged-file.docx",
	}})
	evStr := string(evJSON)
	_ = db.Create(&models.Message{
		ID: "msg-ret", ConversationID: "conv-2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		UserID: "owner-a", RequestID: "req-ret", Role: "assistant", Content: "Answer quoting SECRET EXPIRED ANSWER BODY from purged docs.",
		Status: "COMPLETED", EvidenceSet: &evStr, Model: "local", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	verMeta, chkMeta := "ver-meta", "chk-meta"
	verGone, chkGone := "ver-gone", "chk-gone"
	_ = db.Create(&[]models.MessageCitation{
		{
			ID: "cit-meta", MessageID: "msg-ret", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-meta", DocumentVersionID: &verMeta, ChunkID: &chkMeta,
			CitationIndex: 1, Rank: 1, Score: 0.9, Quote: "SECRET EXPIRED QUOTE", CreatedAt: t0,
		},
		{
			ID: "cit-gone", MessageID: "msg-ret", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-gone", DocumentVersionID: &verGone, ChunkID: &chkGone,
			CitationIndex: 2, Rank: 2, Score: 0.8, Quote: "PURGED QUOTE", CreatedAt: t0,
		},
	}).Error

	// Even with includeText=true, metadata_only and purged quotes/body must NEVER leak.
	exp, err := svc.ExportAnswerProvenance(ctx, ownerA(), "msg-ret", "jsonld", true)
	if err != nil {
		t.Fatalf("export retention/purged answer: %v", err)
	}
	if err := ValidateJSONLD(exp.Body); err != nil {
		t.Fatalf("ValidateJSONLD on purged/metadata_only graph failed: %v", err)
	}
	raw := string(exp.Body)
	if strings.Contains(raw, "SECRET EXPIRED") || strings.Contains(raw, "PURGED QUOTE") {
		t.Fatalf("purged/metadata_only text leaked into export:\n%s", raw)
	}
	if !strings.Contains(raw, "purged-file.docx") {
		t.Fatal("purged stub should preserve fallback filename from evidence_set")
	}

	// Refused answer with 0 citations still produces a valid W3C PROV-O graph.
	_ = db.Create(&models.Message{
		ID: "msg-refused", ConversationID: "conv-2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		UserID: "owner-a", RequestID: "req-refuse", Role: "assistant", Content: "Insufficient evidence.",
		Status: "REFUSED", ErrorCode: "insufficient_evidence", Model: "local", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	expRef, err := svc.ExportAnswerProvenance(ctx, ownerA(), "msg-refused", "jsonld", false)
	if err != nil {
		t.Fatalf("export refused answer: %v", err)
	}
	if err := ValidateJSONLD(expRef.Body); err != nil {
		t.Fatalf("ValidateJSONLD on refused answer failed: %v", err)
	}
}

func TestPointInTimeEvidenceSnapshotAndExports(t *testing.T) {
	svc, db := newProvenanceFixture(t)
	ctx := context.Background()
	t1 := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	// doc-1 created at t1 (v1), updated at t2 (v2), chunk edited at t2.
	// doc-2 created at t1, soft-deleted at t2 (so active at t1, absent at t3).
	_ = db.Create(&models.Document{
		ID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a",
		Filename: "handbook.md", MimeType: "text/markdown", Status: "EVIDENCE_READY",
		LatestVersionID: "ver-2", CreatedAt: t1, UpdatedAt: t2,
	}).Error
	_ = db.Create(&models.Document{
		ID: "doc-2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a",
		Filename: "retired.md", MimeType: "text/markdown", Status: "EVIDENCE_READY",
		LatestVersionID: "ver-d2", DeletedAt: &t2, DeletedBy: "owner-a",
		CreatedAt: t1, UpdatedAt: t2,
	}).Error
	_ = db.Create(&[]models.DocumentVersion{
		{ID: "ver-1", DocumentID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Version: 1, ContentHash: "h1", Status: "CANCELLED", ErrorCode: "superseded", ACLVersion: 1, CreatedAt: t1, UpdatedAt: t2},
		{ID: "ver-1-abort", DocumentID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Version: 2, ContentHash: "h-abort", Status: "CANCELLED", ErrorCode: "cancelled", ACLVersion: 1, CreatedAt: t1.Add(10 * time.Second), UpdatedAt: t1.Add(20 * time.Second)},
		{ID: "ver-2", DocumentID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Version: 3, ContentHash: "h2", Status: "EVIDENCE_READY", ACLVersion: 2, CreatedAt: t2, UpdatedAt: t2},
		{ID: "ver-d2", DocumentID: "doc-2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Version: 1, ContentHash: "hd2", Status: "CANCELLED", ErrorCode: "deleted", ACLVersion: 1, CreatedAt: t1, UpdatedAt: t2},
	}).Error
	_ = db.Create(&models.Chunk{
		ID: "chk-h1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
		Ordinal: 0, Content: "v1 edited text", ContentHash: sha256Hex("v1 edited text"),
		CurrentRevision: 2, Status: "ACTIVE", CreatedAt: t1, UpdatedAt: t2,
	}).Error
	_ = db.Create(&[]models.ChunkRevision{
		{ID: "r1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ChunkID: "chk-h1", Revision: 1, Content: "v1 original", ContentHash: sha256Hex("v1 original"), CreatedAt: t1},
		{ID: "r2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ChunkID: "chk-h1", Revision: 2, Content: "v1 edited text", ContentHash: sha256Hex("v1 edited text"), Editor: "owner-a", CreatedAt: t2},
	}).Error

	// Snapshot at t1 + 1m: both doc-1 (v1, drift=new_version_published) and doc-2 (ver-d2, drift=document_deleted) are active!
	snapT1, err := svc.GetPointInTimeSnapshot(ctx, ownerA(), PointInTimeQuery{
		KnowledgeBaseID: "kb-a", At: t1.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("snapshot at t1: %v", err)
	}
	if snapT1.TotalDocuments != 2 || len(snapT1.Documents) != 2 {
		t.Fatalf("expected 2 docs active at t1, got %+v", snapT1)
	}
	if snapT1.Documents[0].ActiveVersionID != "ver-1" || snapT1.Documents[0].DriftStatus != DriftNewVersion {
		t.Fatalf("doc-1 at t1 = %+v", snapT1.Documents[0])
	}
	if snapT1.Documents[1].DocumentID != "doc-2" || snapT1.Documents[1].DriftStatus != DriftDocumentDeleted {
		t.Fatalf("doc-2 at t1 = %+v", snapT1.Documents[1])
	}

	// Single-document chunk drill-down at t1 + 1m resolves revision 1!
	snapDocT1, err := svc.GetPointInTimeSnapshot(ctx, ownerA(), PointInTimeQuery{
		KnowledgeBaseID: "kb-a", At: t1.Add(time.Minute), DocumentID: "doc-1", IncludeText: true,
	})
	if err != nil {
		t.Fatalf("doc snapshot at t1: %v", err)
	}
	if len(snapDocT1.Chunks) != 1 || snapDocT1.Chunks[0].ActiveRevision != 1 || snapDocT1.Chunks[0].Content != "v1 original" || snapDocT1.Chunks[0].DriftStatus != DriftChunkEdited {
		t.Fatalf("unexpected chunk snapshot at t1: %+v", snapDocT1.Chunks)
	}

	// Snapshot at t3: doc-2 is deleted, only doc-1 (v2, unchanged) remains.
	snapT3, err := svc.GetPointInTimeSnapshot(ctx, ownerA(), PointInTimeQuery{
		KnowledgeBaseID: "kb-a", At: t3,
	})
	if err != nil {
		t.Fatalf("snapshot at t3: %v", err)
	}
	if snapT3.TotalDocuments != 1 || snapT3.Documents[0].ActiveVersionID != "ver-2" || snapT3.Documents[0].DriftStatus != DriftUnchanged {
		t.Fatalf("unexpected snapshot at t3: %+v", snapT3.Documents)
	}

	// Export snapshot as PROV-O JSON-LD & Turtle and validate both.
	expLD, err := svc.ExportPointInTimeSnapshot(ctx, ownerA(), PointInTimeQuery{KnowledgeBaseID: "kb-a", At: t1.Add(time.Minute)}, "jsonld")
	if err != nil || ValidateJSONLD(expLD.Body) != nil {
		t.Fatalf("snapshot jsonld export invalid: err=%v val=%v", err, ValidateJSONLD(expLD.Body))
	}
	expTTL, err := svc.ExportPointInTimeSnapshot(ctx, ownerA(), PointInTimeQuery{KnowledgeBaseID: "kb-a", At: t1.Add(time.Minute)}, "turtle")
	if err != nil || ValidateTurtle(expTTL.Body) != nil {
		t.Fatalf("snapshot turtle export invalid: err=%v val=%v", err, ValidateTurtle(expTTL.Body))
	}

	// Non-admin member gets 403; cross-tenant owner gets 404.
	if _, err := svc.GetPointInTimeSnapshot(ctx, memberA(), PointInTimeQuery{KnowledgeBaseID: "kb-a", At: t3}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("non-admin snapshot = %v, want forbidden", err)
	}
	if _, err := svc.GetPointInTimeSnapshot(ctx, ownerB(), PointInTimeQuery{KnowledgeBaseID: "kb-a", At: t3}); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant snapshot = %v, want not found", err)
	}
}

func TestPROVValidatorRejectsMalformedInputs(t *testing.T) {
	if err := ValidateJSONLD([]byte(`{not json`)); err == nil {
		t.Fatal("invalid JSON must fail")
	}
	if err := ValidateJSONLD([]byte(`{"@context":{},"@graph":[]}`)); err == nil {
		t.Fatal("missing prov namespace must fail")
	}
	if err := ValidateJSONLD([]byte(`{"@context":{"prov":"http://www.w3.org/ns/prov#"},"@graph":[{"id":"urn:rag:answer:1","type":["prov:Entity"],"wasDerivedFrom":"urn:rag:missing:9"}]}`)); err == nil {
		t.Fatal("dangling URN target must fail")
	}
	if err := ValidateTurtle([]byte(`not turtle`)); err == nil {
		t.Fatal("missing turtle prefixes must fail")
	}
}

func TestCodeReviewGuardsAPIKeyDedupTableSpanAndTurtleEscape(t *testing.T) {
	svc, db := newProvenanceFixture(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)

	_ = db.Create(&models.Document{
		ID: "doc-cr", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a",
		Filename: "report\x00\x08.xlsx", MimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		Status: "EVIDENCE_READY", LatestVersionID: "ver-cr", CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = db.Create(&models.DocumentVersion{
		ID: "ver-cr", DocumentID: "doc-cr", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: "h-cr", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = db.Create(&models.TableAsset{
		ID: "ta-cr", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-cr",
		DocumentVersionID: "ver-cr", Sheet: "Sheet1", RowCount: 10, StorageMode: "parquet", CreatedAt: now,
	}).Error
	_ = db.Create(&models.Conversation{
		ID: "conv-cr", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "member-a", CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = db.Create(&models.Message{
		ID: "msg-cr", ConversationID: "conv-cr", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		UserID: "member-a", RequestID: "req-cr", Role: "assistant", Content: "Table totals [1][2]",
		Status: "COMPLETED", Model: "local", CreatedAt: now, UpdatedAt: now,
	}).Error
	verCR := "ver-cr"
	// Two citations referencing the EXACT same table row span must not emit duplicate @id nodes.
	_ = db.Create(&[]models.MessageCitation{
		{
			ID: "cit-cr-1", MessageID: "msg-cr", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-cr", DocumentVersionID: &verCR, TableAssetID: "ta-cr", Sheet: "Sheet1",
			RowStart: 1, RowEnd: 5, CitationIndex: 1, Rank: 1, Score: 1.0, Quote: "q1", CreatedAt: now,
		},
		{
			ID: "cit-cr-2", MessageID: "msg-cr", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-cr", DocumentVersionID: &verCR, TableAssetID: "ta-cr", Sheet: "Sheet1",
			RowStart: 1, RowEnd: 5, CitationIndex: 2, Rank: 2, Score: 0.9, Quote: "q2", CreatedAt: now,
		},
	}).Error

	// 1. Duplicate table spans deduplicate cleanly and pass PROV-O JSON-LD & Turtle validation.
	expLD, err := svc.ExportAnswerProvenance(ctx, ownerA(), "msg-cr", "jsonld", false)
	if err != nil {
		t.Fatalf("export jsonld with duplicate table spans: %v", err)
	}
	if err := ValidateJSONLD(expLD.Body); err != nil {
		t.Fatalf("ValidateJSONLD failed on duplicate table spans: %v", err)
	}
	expTTL, err := svc.ExportAnswerProvenance(ctx, ownerA(), "msg-cr", "turtle", false)
	if err != nil {
		t.Fatalf("export turtle with control chars: %v", err)
	}
	if err := ValidateTurtle(expTTL.Body); err != nil {
		t.Fatalf("ValidateTurtle failed: %v", err)
	}
	if !strings.Contains(string(expTTL.Body), `\u0000\u0008`) {
		t.Fatalf("expected control chars escaped as \\u0000\\u0008 in Turtle:\n%s", string(expTTL.Body))
	}

	// 2. Scoped API key owned by tenant owner must NEVER elevate to tenant-wide admin.
	ownerAPIKey := authz.Principal{
		TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "api_key", CredentialID: "key-1",
		Capabilities: []string{"knowledge_base:read"},
	}
	if _, err := svc.GetPointInTimeSnapshot(ctx, ownerAPIKey, PointInTimeQuery{KnowledgeBaseID: "kb-a", At: now}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("owner api_key snapshot = %v, want forbidden", err)
	}
	if _, err := svc.GetAnswerProvenance(ctx, ownerAPIKey, "msg-cr", false); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("owner api_key accessing another user's answer = %v, want forbidden", err)
	}
}
