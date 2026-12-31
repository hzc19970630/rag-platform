package provenance

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestProvenanceFailClosedOnAuthzErrors(t *testing.T) {
	// 1. BuildScope error (subject has no tenant membership) fails CLOSED for both
	// existing docs and missing/hard-purged cited docs.
	svc, db := newProvenanceFixture(t)
	ctx := context.Background()
	bundle := answerCitationBundle{
		docIDSet: map[string]struct{}{"doc-1": {}, "doc-2": {}, "doc-purged": {}},
		docsByID: map[string]models.Document{
			"doc-1": {ID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-1"},
			"doc-2": {ID: "doc-2", TenantID: "tenant-a", KnowledgeBaseID: "kb-b", FolderID: "fld-2"},
		},
	}
	ghost := authz.Principal{TenantID: "tenant-a", SubjectID: "removed-user"}
	restricted := svc.resolveRestrictedDocs(ctx, ghost, false, models.Message{KnowledgeBaseID: "kb-a"}, bundle)
	if len(restricted) != 3 {
		t.Fatalf("BuildScope error must fail closed and restrict all docs (including purged), got %v", restricted)
	}

	// 2. FilterReadable error fails CLOSED: use a separate DB where the source ACL
	// resolution query errors because document_source_acls is absent after
	// BuildScope saw a restricted KB, or DB handle is closed.
	brokenDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open broken sqlite: %v", err)
	}
	if err := brokenDB.AutoMigrate(
		&models.Membership{}, &models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.AuthorizationRevision{}, &models.AuditLog{}, &models.Folder{}, &models.FolderACLEntry{},
		&models.Document{}, &models.DocumentSourceACL{}, &models.Department{}, &models.DepartmentMember{},
		&models.SCIMGroup{}, &models.SCIMGroupMember{},
	); err != nil {
		t.Fatalf("migrate broken db: %v", err)
	}
	now := time.Now().UTC()
	_ = brokenDB.Create(&models.Membership{TenantID: "tenant-a", UserID: "member-a", Role: "member", CreatedAt: now, UpdatedAt: now}).Error
	_ = brokenDB.Create(&models.KnowledgeBase{ID: "kb-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB A", ACLVersion: 1, CreatedAt: now, UpdatedAt: now}).Error
	_ = brokenDB.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-a", UserID: "member-a", Role: "viewer", CreatedAt: now, UpdatedAt: now}).Error
	_ = brokenDB.Create(&models.Document{ID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a", Filename: "secret.pdf", SourceACLEnforced: true, CreatedAt: now, UpdatedAt: now}).Error

	authzSvc, err := authz.NewService(authz.NewPostgresStores(brokenDB))
	if err != nil {
		t.Fatalf("authz service: %v", err)
	}
	// Prime scope cache so BuildScope succeeds, then drop document_source_acls so FilterReadable errors.
	if _, err := authzSvc.BuildScope(ctx, memberA(), authz.QueryTarget{}); err != nil {
		t.Fatalf("prime scope cache: %v", err)
	}
	if err := brokenDB.Migrator().DropTable(&models.DocumentSourceACL{}); err != nil {
		t.Fatalf("drop table to simulate filter error: %v", err)
	}
	brokenSvc := NewService(brokenDB, authzSvc)
	restrictedOnFilterErr := brokenSvc.resolveRestrictedDocs(ctx, memberA(), false, models.Message{KnowledgeBaseID: "kb-a"}, answerCitationBundle{
		docIDSet: map[string]struct{}{"doc-1": {}},
		docsByID: map[string]models.Document{
			"doc-1": {ID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a"},
		},
	})
	if _, ok := restrictedOnFilterErr["doc-1"]; !ok {
		t.Fatalf("FilterReadable error must fail closed and restrict doc-1, got %v", restrictedOnFilterErr)
	}
	_ = db
}

func TestProvenanceRedactsRestrictedMetadataAndIsolatesNonAdminAuditLogs(t *testing.T) {
	svc, db := newProvenanceFixture(t)
	if err := db.AutoMigrate(&models.DocumentSourceACL{}, &models.Department{}, &models.DepartmentMember{}, &models.SCIMGroup{}, &models.SCIMGroupMember{}); err != nil {
		t.Fatalf("migrate d4 tables: %v", err)
	}
	ctx := context.Background()
	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

	// Move doc-sec into a restricted folder that member-a cannot read, and add a
	// second doc doc-pub in an allowed folder.
	_ = db.Create(&[]models.Folder{
		{ID: "fld-pub", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "Public", Path: "/fld-pub/", CreatedAt: t0, UpdatedAt: t0},
		{ID: "fld-sec", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "Secret", Path: "/fld-sec/", CreatedAt: t0, UpdatedAt: t0},
	}).Error
	// Remove kb-a direct membership for member-a and grant folder-level read ONLY on fld-pub.
	_ = db.Where("knowledge_base_id = ? AND user_id = ?", "kb-a", "member-a").Delete(&models.KnowledgeBaseMember{}).Error
	_ = db.Create(&models.FolderACLEntry{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-pub",
		PrincipalType: "user", PrincipalID: "member-a", UserID: "member-a", Role: "viewer", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = svc.authz.BumpRevision(ctx, "tenant-a")

	_ = db.Create(&models.Document{
		ID: "doc-sec", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "secret-owner",
		Filename: "board-minutes-confidential.pdf", MimeType: "application/pdf", FolderID: "fld-sec",
		Status: "EVIDENCE_READY", LatestVersionID: "ver-sec", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.DocumentVersion{
		ID: "ver-sec", DocumentID: "doc-sec", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: "h-sec", Status: "EVIDENCE_READY", ACLVersion: 2, CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Chunk{
		ID: "chk-sec", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-sec",
		Ordinal: 0, Content: "TOP SECRET MERGER TERMS", ContentHash: sha256Hex("TOP SECRET MERGER TERMS"),
		HeadingPath: "Board Minutes > Project Acquisition Price", SourcePath: "/Executive/board-minutes-confidential.pdf",
		CurrentRevision: 1, Status: "ACTIVE", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.ChunkRevision{
		TenantID: "tenant-a", ChunkID: "chk-sec", Revision: 1, Content: "TOP SECRET MERGER TERMS",
		ContentHash: sha256Hex("TOP SECRET MERGER TERMS"), Editor: "secret-editor", Reason: "cfo-eyes-only-fix", CreatedAt: t0,
	}).Error
	_ = db.Create(&models.TableAsset{
		ID: "tbl-sec", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-sec", DocumentVersionID: "ver-sec",
		Sheet: "ExecutiveSalaries", Header: `["name","comp"]`, RowCount: 5, ColumnCount: 2, StorageMode: "full", MaterializeStatus: "READY", CreatedAt: t0,
	}).Error
	docSecID, verSecID, chkSecID := "doc-sec", "ver-sec", "chk-sec"
	_ = db.Create(&models.ConnectorItem{
		TenantID: "tenant-a", ConnectorID: "conn-drive", ExternalID: "ext-sec-1",
		RemotePath: "/Executive/Board/Confidential/board-minutes.pdf", RemoteVersion: "v1",
		ContentHash: "h-sec", DocumentID: &docSecID, DocumentVersionID: &verSecID, Status: "ACTIVE",
		CreatedAt: t0, UpdatedAt: t0,
	}).Error

	evidenceFallback := `[{"chunkId":"chk-purged","documentId":"doc-purged","documentVersionId":"ver-purged","filename":"purged-secret-dossier.pdf","headingPath":"Purged > Secret Heading","sourcePath":"/Purged/SecretPath.pdf"}]`
	_ = db.Create(&models.Conversation{
		ID: "conv-sec", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "member-a", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Message{
		ID: "msg-sec", ConversationID: "conv-sec", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		UserID: "member-a", RequestID: "req-sec", Role: "assistant", Content: "Answer containing TOP SECRET MERGER TERMS [1][2].",
		EvidenceSet: &evidenceFallback, Status: "COMPLETED", Model: "local", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	verPurgedID, chkPurgedID := "ver-purged", "chk-purged"
	_ = db.Create(&[]models.MessageCitation{
		{
			ID: "cit-sec", MessageID: "msg-sec", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-sec", DocumentVersionID: &verSecID, ChunkID: &chkSecID,
			TableAssetID: "tbl-sec", Sheet: "ExecutiveSalaries", RowStart: 1, RowEnd: 3,
			CitationIndex: 1, Rank: 1, Score: 0.9, Quote: "TOP SECRET MERGER QUOTE", CreatedAt: t0,
		},
		{
			ID: "cit-purged", MessageID: "msg-sec", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-purged", DocumentVersionID: &verPurgedID, ChunkID: &chkPurgedID,
			CitationIndex: 2, Rank: 2, Score: 0.8, Quote: "PURGED SECRET QUOTE", CreatedAt: t0,
		},
	}).Error

	// Seed audit logs from member-a (both conversation and restricted doc under same request_id), owner-a (admin), and other-member-a.
	_ = db.Create(&[]models.AuditLog{
		{TenantID: "tenant-a", ActorID: "member-a", Action: "ask", ResourceType: "conversation", ResourceID: "conv-sec", Allowed: true, RequestID: "req-sec", CreatedAt: t0},
		{TenantID: "tenant-a", ActorID: "member-a", Action: "document_read", ResourceType: "document", ResourceID: "doc-sec", Allowed: true, RequestID: "req-sec", CreatedAt: t0.Add(500 * time.Millisecond)},
		{TenantID: "tenant-a", ActorID: "owner-a", Action: "document_move", ResourceType: "document", ResourceID: "doc-sec", Allowed: true, CreatedAt: t0.Add(time.Second)},
		{TenantID: "tenant-a", ActorID: "other-member-a", Action: "document_read", ResourceType: "document", ResourceID: "doc-sec", Allowed: true, CreatedAt: t0.Add(2 * time.Second)},
	}).Error

	// Non-admin member-a: restricted doc/chunk/table/version/purged-fallback metadata, connector remote path, text, quote, and restricted/other audit logs must ALL be redacted!
	prov, err := svc.GetAnswerProvenance(ctx, memberA(), "msg-sec", true)
	if err != nil {
		t.Fatalf("member GetAnswerProvenance: %v", err)
	}
	if prov.Answer.Content != "" {
		t.Fatalf("restricted answer body leaked: %q", prov.Answer.Content)
	}
	if len(prov.Documents) != 2 {
		t.Fatalf("expected 2 doc nodes (restricted + purged), got %d", len(prov.Documents))
	}
	for _, docNode := range prov.Documents {
		if docNode.Filename != "" || docNode.FolderID != "" || docNode.OwnerID != "" || docNode.Available {
			t.Fatalf("restricted/purged Document metadata leaked: %+v", docNode)
		}
	}
	for _, verNode := range prov.DocumentVersions {
		if verNode.Available {
			t.Fatalf("restricted DocumentVersion must report Available=false: %+v", verNode)
		}
	}
	if len(prov.ConnectorSources) != 1 || prov.ConnectorSources[0].RemotePath != "" {
		t.Fatalf("restricted ConnectorSource.RemotePath leaked: %+v", prov.ConnectorSources)
	}
	for _, cit := range prov.Citations {
		if cit.Quote != "" || !cit.ContentPurged || cit.Sheet != "" {
			t.Fatalf("restricted Citation leaked quote or sheet: %+v", cit)
		}
	}
	for _, ch := range prov.Chunks {
		if ch.Content != "" || !ch.ContentPurged || ch.Available || ch.HeadingPath != "" || ch.SourcePath != "" || ch.Editor != "" || ch.EditReason != "" {
			t.Fatalf("restricted/purged Chunk leaked content or metadata: %+v", ch)
		}
	}
	if len(prov.TableSpans) != 1 || prov.TableSpans[0].Sheet != "" || strings.Contains(prov.TableSpans[0].SpanID, "ExecutiveSalaries") || prov.TableSpans[0].Available {
		t.Fatalf("restricted TableSpan leaked sheet name: %+v", prov.TableSpans)
	}
	if len(prov.AuditAnchors) != 1 || prov.AuditAnchors[0].ActorID != "member-a" || prov.AuditAnchors[0].ResourceID != "conv-sec" {
		t.Fatalf("non-admin saw restricted-doc or other users' audit logs: %+v", prov.AuditAnchors)
	}

	// Exported JSON-LD and Turtle must validate cleanly and contain zero leaked secrets.
	expLD, err := svc.ExportAnswerProvenance(ctx, memberA(), "msg-sec", "jsonld", true)
	if err != nil {
		t.Fatalf("ExportAnswerProvenance jsonld: %v", err)
	}
	if err := ValidateJSONLD(expLD.Body); err != nil {
		t.Fatalf("ValidateJSONLD: %v", err)
	}
	expTTL, err := svc.ExportAnswerProvenance(ctx, memberA(), "msg-sec", "turtle", true)
	if err != nil {
		t.Fatalf("ExportAnswerProvenance turtle: %v", err)
	}
	for _, secret := range []string{
		"board-minutes-confidential.pdf", "fld-sec", "secret-owner", "/Executive/Board",
		"TOP SECRET MERGER", "Project Acquisition Price", "secret-editor", "cfo-eyes-only-fix",
		"ExecutiveSalaries", "purged-secret-dossier.pdf", "Purged > Secret Heading", "/Purged/SecretPath.pdf",
		"owner-a", "other-member-a",
	} {
		if strings.Contains(string(expLD.Body), secret) {
			t.Fatalf("redacted provenance JSON-LD leaked %q:\n%s", secret, string(expLD.Body))
		}
		if strings.Contains(string(expTTL.Body), secret) {
			t.Fatalf("redacted provenance Turtle leaked %q:\n%s", secret, string(expTTL.Body))
		}
	}

	// Admin owner-a still retains full audit visibility.
	adminProv, err := svc.GetAnswerProvenance(ctx, ownerA(), "msg-sec", true)
	if err != nil {
		t.Fatalf("admin GetAnswerProvenance: %v", err)
	}
	var adminSecDoc DocumentNode
	for _, d := range adminProv.Documents {
		if d.DocumentID == "doc-sec" {
			adminSecDoc = d
		}
	}
	if adminSecDoc.Filename != "board-minutes-confidential.pdf" || len(adminProv.AuditAnchors) < 4 {
		t.Fatalf("admin lost visibility: doc=%+v audits=%d", adminSecDoc, len(adminProv.AuditAnchors))
	}
}

func TestProvenanceMultiKBConversationChecksAllCitedKBsAndSourceACLs(t *testing.T) {
	svc, db := newProvenanceFixture(t)
	if err := db.AutoMigrate(&models.DocumentSourceACL{}, &models.Department{}, &models.DepartmentMember{}, &models.SCIMGroup{}, &models.SCIMGroupMember{}); err != nil {
		t.Fatalf("migrate d4 tables: %v", err)
	}
	ctx := context.Background()
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	// Add kb-b where member-a IS a viewer, but doc-b has D4 SourceACLEnforced=true
	// with NO grant for member-a! Also add kb-c where member-a has NO membership at all.
	_ = db.Create(&[]models.KnowledgeBase{
		{ID: "kb-b", TenantID: "tenant-a", OwnerID: "owner-a", Name: "SourceACL KB", ACLVersion: 1, CreatedAt: t0, UpdatedAt: t0},
		{ID: "kb-c", TenantID: "tenant-a", OwnerID: "owner-a", Name: "Revoked KB", ACLVersion: 1, CreatedAt: t0, UpdatedAt: t0},
	}).Error
	_ = db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-b", UserID: "member-a", Role: "viewer", CreatedAt: t0, UpdatedAt: t0}).Error
	_ = svc.authz.BumpRevision(ctx, "tenant-a")

	_ = db.Create(&[]models.Document{
		{ID: "doc-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a", Filename: "allowed.pdf", Status: "EVIDENCE_READY", LatestVersionID: "ver-a", CreatedAt: t0, UpdatedAt: t0},
		{ID: "doc-b", TenantID: "tenant-a", KnowledgeBaseID: "kb-b", OwnerID: "owner-b", Filename: "d4-restricted.pdf", SourceACLEnforced: true, Status: "EVIDENCE_READY", LatestVersionID: "ver-b", CreatedAt: t0, UpdatedAt: t0},
		{ID: "doc-c", TenantID: "tenant-a", KnowledgeBaseID: "kb-c", OwnerID: "owner-c", Filename: "revoked-kb.pdf", Status: "EVIDENCE_READY", LatestVersionID: "ver-c", CreatedAt: t0, UpdatedAt: t0},
	}).Error
	_ = db.Create(&[]models.DocumentVersion{
		{ID: "ver-a", DocumentID: "doc-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Version: 1, Status: "EVIDENCE_READY", CreatedAt: t0, UpdatedAt: t0},
		{ID: "ver-b", DocumentID: "doc-b", TenantID: "tenant-a", KnowledgeBaseID: "kb-b", Version: 1, Status: "EVIDENCE_READY", CreatedAt: t0, UpdatedAt: t0},
		{ID: "ver-c", DocumentID: "doc-c", TenantID: "tenant-a", KnowledgeBaseID: "kb-c", Version: 1, Status: "EVIDENCE_READY", CreatedAt: t0, UpdatedAt: t0},
	}).Error
	_ = db.Create(&[]models.Chunk{
		{ID: "chk-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-a", Ordinal: 0, Content: "allowed text", ContentHash: sha256Hex("allowed text"), CurrentRevision: 1, Status: "ACTIVE", CreatedAt: t0, UpdatedAt: t0},
		{ID: "chk-b", TenantID: "tenant-a", KnowledgeBaseID: "kb-b", DocumentVersionID: "ver-b", Ordinal: 0, Content: "d4 secret text", ContentHash: sha256Hex("d4 secret text"), CurrentRevision: 1, Status: "ACTIVE", CreatedAt: t0, UpdatedAt: t0},
		{ID: "chk-c", TenantID: "tenant-a", KnowledgeBaseID: "kb-c", DocumentVersionID: "ver-c", Ordinal: 0, Content: "revoked kb text", ContentHash: sha256Hex("revoked kb text"), CurrentRevision: 1, Status: "ACTIVE", CreatedAt: t0, UpdatedAt: t0},
	}).Error

	// Multi-KB conversation has KnowledgeBaseID == "".
	_ = db.Create(&models.Conversation{
		ID: "conv-multi", TenantID: "tenant-a", KnowledgeBaseID: "", UserID: "member-a", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Message{
		ID: "msg-multi", ConversationID: "conv-multi", TenantID: "tenant-a", KnowledgeBaseID: "",
		UserID: "member-a", RequestID: "req-multi", Role: "assistant", Content: "Combined answer [1][2][3]",
		Status: "COMPLETED", Model: "local", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	va, vb, vc := "ver-a", "ver-b", "ver-c"
	ca, cb, cc := "chk-a", "chk-b", "chk-c"
	_ = db.Create(&[]models.MessageCitation{
		{ID: "cit-a", MessageID: "msg-multi", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a", DocumentVersionID: &va, ChunkID: &ca, CitationIndex: 1, Rank: 1, Quote: "allowed quote", CreatedAt: t0},
		{ID: "cit-b", MessageID: "msg-multi", TenantID: "tenant-a", KnowledgeBaseID: "kb-b", DocumentID: "doc-b", DocumentVersionID: &vb, ChunkID: &cb, CitationIndex: 2, Rank: 2, Quote: "d4 secret quote", CreatedAt: t0},
		{ID: "cit-c", MessageID: "msg-multi", TenantID: "tenant-a", KnowledgeBaseID: "kb-c", DocumentID: "doc-c", DocumentVersionID: &vc, ChunkID: &cc, CitationIndex: 3, Rank: 3, Quote: "revoked kb quote", CreatedAt: t0},
	}).Error

	prov, err := svc.GetAnswerProvenance(ctx, memberA(), "msg-multi", true)
	if err != nil {
		t.Fatalf("multi-KB GetAnswerProvenance: %v", err)
	}
	docsByID := map[string]DocumentNode{}
	for _, d := range prov.Documents {
		docsByID[d.DocumentID] = d
	}
	if docsByID["doc-a"].Filename != "allowed.pdf" || !docsByID["doc-a"].Available {
		t.Fatalf("allowed doc-a should remain visible: %+v", docsByID["doc-a"])
	}
	for _, restrictedID := range []string{"doc-b", "doc-c"} {
		d := docsByID[restrictedID]
		if d.Filename != "" || d.OwnerID != "" || d.Available {
			t.Fatalf("restricted multi-KB doc %s leaked metadata: %+v", restrictedID, d)
		}
	}
	citsByID := map[string]CitationNode{}
	for _, c := range prov.Citations {
		citsByID[c.CitationID] = c
	}
	if citsByID["cit-a"].Quote != "allowed quote" || citsByID["cit-a"].ContentPurged {
		t.Fatalf("allowed citation should remain visible: %+v", citsByID["cit-a"])
	}
	for _, restrictedCit := range []string{"cit-b", "cit-c"} {
		if citsByID[restrictedCit].Quote != "" || !citsByID[restrictedCit].ContentPurged {
			t.Fatalf("restricted multi-KB citation %s leaked quote: %+v", restrictedCit, citsByID[restrictedCit])
		}
	}
	if prov.Answer.Content != "" {
		t.Fatalf("answer body must be redacted when any multi-KB citation is restricted: %q", prov.Answer.Content)
	}

	// An owner's API key scoped strictly to an unrelated KB (kb-unrelated) must
	// be rejected by authorizeAnswer with ErrForbidden instead of exposing
	// Question.Content or Generation metadata from out-of-scope cited KBs.
	_ = db.Create(&models.KnowledgeBase{ID: "kb-unrelated", TenantID: "tenant-a", OwnerID: "owner-a", Name: "Unrelated KB", ACLVersion: 1, CreatedAt: t0, UpdatedAt: t0}).Error
	_ = db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-unrelated", UserID: "member-a", Role: "viewer", CreatedAt: t0, UpdatedAt: t0}).Error
	_ = svc.authz.BumpRevision(ctx, "tenant-a")
	unrelatedAPIKey := authz.Principal{
		TenantID:               "tenant-a",
		SubjectID:              "member-a",
		CredentialType:         "api_key",
		Capabilities:           []string{"read"},
		APIKeyKnowledgeBaseIDs: []string{"kb-unrelated"},
	}
	if _, err := svc.GetAnswerProvenance(ctx, unrelatedAPIKey, "msg-multi", true); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("unrelated-KB API key on multi-KB provenance = %v, want ErrForbidden", err)
	}
}

func TestProvenanceMissingHistoricalChunkRevNeverFabricatesPostEditContentAndRedactsPipelineAndConnector(t *testing.T) {
	svc, db := newProvenanceFixture(t)
	if err := db.AutoMigrate(&models.DocumentSourceACL{}, &models.Department{}, &models.DepartmentMember{}, &models.SCIMGroup{}, &models.SCIMGroupMember{}); err != nil {
		t.Fatalf("migrate d4 tables: %v", err)
	}
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	tEdit := t0.Add(time.Hour)

	// 1. Seed a chunk at CurrentRevision=2 whose rev-1 ChunkRevision snapshot is MISSING!
	_ = db.Create(&models.Document{
		ID: "doc-hist", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a",
		Filename: "policy-hist.pdf", MimeType: "application/pdf", Status: "EVIDENCE_READY",
		LatestVersionID: "ver-hist", CreatedAt: t0, UpdatedAt: tEdit,
	}).Error
	_ = db.Create(&models.DocumentVersion{
		ID: "ver-hist", DocumentID: "doc-hist", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: "h-hist", Status: "EVIDENCE_READY", ACLVersion: 1, CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Chunk{
		ID: "chk-hist", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-hist",
		Ordinal: 0, Content: "POST-EDIT REV-2 SECRET TEXT", ContentHash: sha256Hex("POST-EDIT REV-2 SECRET TEXT"),
		CurrentRevision: 2, Status: "ACTIVE", CreatedAt: t0, UpdatedAt: tEdit,
	}).Error
	// Only rev 2 exists in chunk_revisions; rev 1 snapshot is absent.
	_ = db.Create(&models.ChunkRevision{
		ID: "rev-hist-2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ChunkID: "chk-hist",
		Revision: 2, Content: "POST-EDIT REV-2 SECRET TEXT", ContentHash: sha256Hex("POST-EDIT REV-2 SECRET TEXT"),
		Editor: "owner-a", Reason: "later edit", CreatedAt: tEdit,
	}).Error
	_ = db.Create(&models.Conversation{
		ID: "conv-hist", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "owner-a", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Message{
		ID: "msg-hist", ConversationID: "conv-hist", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		UserID: "owner-a", RequestID: "req-hist", Role: "assistant", Content: "Answer citing rev 1.",
		Status: "COMPLETED", Model: "local", CreatedAt: t0.Add(5 * time.Minute), UpdatedAt: t0.Add(5 * time.Minute),
	}).Error
	verHist, chkHist, rev1 := "ver-hist", "chk-hist", 1
	_ = db.Create(&models.MessageCitation{
		ID: "cit-hist", MessageID: "msg-hist", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-hist", DocumentVersionID: &verHist, ChunkID: &chkHist, ChunkRevision: &rev1,
		CitationIndex: 1, Rank: 1, Score: 0.9, Quote: "Original quote", CreatedAt: t0.Add(5 * time.Minute),
	}).Error

	// AnswerProvenance for cited rev 1 MUST NOT fabricate content/hash from post-edit rev 2!
	prov, err := svc.GetAnswerProvenance(ctx, ownerA(), "msg-hist", true)
	if err != nil {
		t.Fatalf("GetAnswerProvenance missing rev-1: %v", err)
	}
	if len(prov.Chunks) != 1 {
		t.Fatalf("expected 1 chunk node, got %d", len(prov.Chunks))
	}
	chNode := prov.Chunks[0]
	if chNode.Content != "" || chNode.ContentHash != "" || chNode.Available || chNode.DriftStatus != DriftChunkEdited {
		t.Fatalf("missing rev-1 snapshot fabricated post-edit chunk content/hash: %+v", chNode)
	}

	// PointInTimeSnapshot at t0 + 10m (before tEdit) MUST NOT fabricate rev-1 content/hash from post-edit rev 2!
	snap, err := svc.GetPointInTimeSnapshot(ctx, ownerA(), PointInTimeQuery{
		KnowledgeBaseID: "kb-a", DocumentID: "doc-hist", At: t0.Add(10 * time.Minute), IncludeText: true,
	})
	if err != nil {
		t.Fatalf("GetPointInTimeSnapshot missing rev-1: %v", err)
	}
	if len(snap.Chunks) != 1 {
		t.Fatalf("expected 1 snapshot chunk, got %d", len(snap.Chunks))
	}
	sc := snap.Chunks[0]
	if sc.Content != "" || sc.ContentHash != "" || sc.DriftStatus != DriftChunkEdited {
		t.Fatalf("point-in-time snapshot fabricated rev-1 from post-edit rev-2: %+v", sc)
	}

	// 2. Restricted documents redact ConnectorSource (ExternalID/RemotePath/RemoteVersion/ContentHash)
	//    AND PipelineRun (RequestID/TraceID/ErrorCode/Stages), even with 2 restricted docs on the same connector.
	_ = db.Create(&[]models.Folder{
		{ID: "fld-pub2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "Pub", Path: "/fld-pub2/", CreatedAt: t0, UpdatedAt: t0},
		{ID: "fld-sec2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "Sec", Path: "/fld-sec2/", CreatedAt: t0, UpdatedAt: t0},
	}).Error
	_ = db.Where("knowledge_base_id = ? AND user_id = ?", "kb-a", "member-a").Delete(&models.KnowledgeBaseMember{}).Error
	_ = db.Create(&models.FolderACLEntry{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-pub2",
		PrincipalType: "user", PrincipalID: "member-a", UserID: "member-a", Role: "viewer", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = svc.authz.BumpRevision(ctx, "tenant-a")

	for _, pair := range []struct{ doc, ver, pipe, ext string }{
		{"doc-r1", "ver-r1", "pipe-r1", "secret-drive/merger-1.pdf"},
		{"doc-r2", "ver-r2", "pipe-r2", "secret-drive/merger-2.pdf"},
	} {
		_ = db.Create(&models.Document{
			ID: pair.doc, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a",
			Filename: pair.doc + ".pdf", FolderID: "fld-sec2", Status: "EVIDENCE_READY",
			LatestVersionID: pair.ver, CreatedAt: t0, UpdatedAt: t0,
		}).Error
		_ = db.Create(&models.DocumentVersion{
			ID: pair.ver, DocumentID: pair.doc, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			Version: 1, ContentHash: "secret-hash-" + pair.doc, Status: "EVIDENCE_READY", CreatedAt: t0, UpdatedAt: t0,
		}).Error
		_ = db.Create(&models.PipelineRun{
			ID: pair.pipe, PipelineType: "ingestion", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: pair.doc, DocumentVersionID: pair.ver, RequestID: "secret-req-" + pair.doc,
			TraceID: "secret-trace-" + pair.doc, IdempotencyKey: "idem-" + pair.pipe, Status: "FAILED",
			ErrorCode: "secret-err-" + pair.doc, CreatedAt: t0, UpdatedAt: t0,
		}).Error
		_ = db.Create(&models.StageRun{
			PipelineRunID: pair.pipe, Stage: "ocr", Status: "FAILED", Attempts: 2,
			ErrorCode: "secret-stage-err-" + pair.doc, IdempotencyKey: "idem-st-" + pair.pipe, CreatedAt: t0, UpdatedAt: t0,
		}).Error
		docCopy, verCopy := pair.doc, pair.ver
		_ = db.Create(&models.ConnectorItem{
			TenantID: "tenant-a", ConnectorID: "conn-shared", ExternalID: pair.ext,
			RemotePath: "/Confidential/" + pair.ext, RemoteVersion: "etag-secret-" + pair.doc,
			ContentHash: "conn-hash-" + pair.doc, DocumentID: &docCopy, DocumentVersionID: &verCopy,
			Status: "ACTIVE", CreatedAt: t0, UpdatedAt: t0,
		}).Error
	}
	_ = db.Create(&models.Conversation{
		ID: "conv-r", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "member-a", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Message{
		ID: "msg-r", ConversationID: "conv-r", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		UserID: "member-a", RequestID: "req-r", Role: "assistant", Content: "Restricted answer",
		Status: "COMPLETED", Model: "local", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	vr1, vr2 := "ver-r1", "ver-r2"
	_ = db.Create(&[]models.MessageCitation{
		{ID: "cit-r1", MessageID: "msg-r", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-r1", DocumentVersionID: &vr1, CitationIndex: 1, Rank: 1, CreatedAt: t0},
		{ID: "cit-r2", MessageID: "msg-r", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-r2", DocumentVersionID: &vr2, CitationIndex: 2, Rank: 2, CreatedAt: t0},
	}).Error

	rProv, err := svc.GetAnswerProvenance(ctx, memberA(), "msg-r", true)
	if err != nil {
		t.Fatalf("restricted GetAnswerProvenance: %v", err)
	}
	for _, cs := range rProv.ConnectorSources {
		if cs.ExternalID != "" || cs.RemotePath != "" || cs.RemoteVersion != "" || cs.ContentHash != "" {
			t.Fatalf("restricted ConnectorSource leaked fields: %+v", cs)
		}
	}
	for _, pr := range rProv.PipelineRuns {
		if pr.RequestID != "" || pr.TraceID != "" || pr.ErrorCode != "" || len(pr.Stages) != 0 {
			t.Fatalf("restricted PipelineRun leaked fields: %+v", pr)
		}
	}
	expLD, err := svc.ExportAnswerProvenance(ctx, memberA(), "msg-r", "jsonld", true)
	if err != nil {
		t.Fatalf("ExportAnswerProvenance jsonld: %v", err)
	}
	if err := ValidateJSONLD(expLD.Body); err != nil {
		t.Fatalf("ValidateJSONLD on dual restricted connector sources failed: %v\n%s", err, string(expLD.Body))
	}
	for _, leaked := range []string{"secret-drive", "etag-secret", "conn-hash", "secret-req", "secret-trace", "secret-err", "secret-stage-err"} {
		if strings.Contains(string(expLD.Body), leaked) {
			t.Fatalf("restricted provenance JSON-LD leaked %q", leaked)
		}
	}

	// 3. Crypto-agile digest uses SM3 under ProfileSM instead of hardcoded SHA-256.
	t.Cleanup(func() { cryptoagile.SetDefaultProfile(cryptoagile.ProfileStandard) })
	cryptoagile.SetDefaultProfile(cryptoagile.ProfileSM)
	smProv, err := svc.GetAnswerProvenance(ctx, ownerA(), "msg-hist", false)
	if err != nil {
		t.Fatalf("GetAnswerProvenance under ProfileSM: %v", err)
	}
	wantSM3 := cryptoagile.DigestHex(cryptoagile.ProfileSM, []byte("Answer citing rev 1."))
	if smProv.Answer.ContentSHA256 != wantSM3 {
		t.Fatalf("ProfileSM answer digest = %q, want SM3 %q", smProv.Answer.ContentSHA256, wantSM3)
	}
	if smProv.DigestAlg != "sm3" || smProv.Answer.DigestAlg != "sm3" || smProv.Citations[0].DigestAlg != "sm3" {
		t.Fatalf("expected digestAlg=sm3 under ProfileSM, got top=%q ans=%q cit=%q", smProv.DigestAlg, smProv.Answer.DigestAlg, smProv.Citations[0].DigestAlg)
	}
}

func TestProvenanceDigestAlgAndRedactsQueryPlanAndCitationValidation(t *testing.T) {
	svc, db := newProvenanceFixture(t)
	if err := db.AutoMigrate(&models.DocumentSourceACL{}, &models.Department{}, &models.DepartmentMember{}, &models.SCIMGroup{}, &models.SCIMGroupMember{}); err != nil {
		t.Fatalf("migrate d4 tables: %v", err)
	}
	ctx := context.Background()
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	_ = db.Create(&[]models.Folder{
		{ID: "fld-open", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "Open", Path: "/fld-open/", CreatedAt: t0, UpdatedAt: t0},
		{ID: "fld-locked", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "Locked", Path: "/fld-locked/", CreatedAt: t0, UpdatedAt: t0},
	}).Error
	_ = db.Where("knowledge_base_id = ? AND user_id = ?", "kb-a", "member-a").Delete(&models.KnowledgeBaseMember{}).Error
	_ = db.Create(&models.FolderACLEntry{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-open",
		PrincipalType: "user", PrincipalID: "member-a", UserID: "member-a", Role: "viewer", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = svc.authz.BumpRevision(ctx, "tenant-a")

	_ = db.Create(&models.Document{
		ID: "doc-locked", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a",
		Filename: "secret-plan.pdf", FolderID: "fld-locked", Status: "EVIDENCE_READY",
		LatestVersionID: "ver-locked", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.DocumentVersion{
		ID: "ver-locked", DocumentID: "doc-locked", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, Status: "EVIDENCE_READY", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Conversation{
		ID: "conv-qp", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "member-a", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	qp := `{"rewritten":"SENSITIVE_MERGER_QUERY","filters":{"secret":true}}`
	cv := `{"verified":true,"quote":"SENSITIVE_VALIDATION_QUOTE"}`
	_ = db.Create(&models.Message{
		ID: "msg-qp-q", ConversationID: "conv-qp", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		UserID: "member-a", RequestID: "req-qp", Role: "user", Content: "What is the plan?",
		Status: "COMPLETED", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Message{
		ID: "msg-qp-a", ConversationID: "conv-qp", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		UserID: "member-a", RequestID: "req-qp", Role: "assistant", Content: "Secret answer [1]",
		QueryPlan: &qp, CitationValidation: &cv, Status: "COMPLETED", Model: "local",
		CreatedAt: t0.Add(time.Second), UpdatedAt: t0.Add(time.Second),
	}).Error
	verLocked := "ver-locked"
	_ = db.Create(&models.MessageCitation{
		ID: "cit-qp", MessageID: "msg-qp-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-locked", DocumentVersionID: &verLocked, CitationIndex: 1, Rank: 1,
		Quote: "Secret quote", CreatedAt: t0.Add(time.Second),
	}).Error

	// 1. Admin without purge sees QueryPlan, CitationValidation, and standard digestAlg="sha256".
	adminProv, err := svc.GetAnswerProvenance(ctx, ownerA(), "msg-qp-a", false)
	if err != nil {
		t.Fatalf("admin GetAnswerProvenance: %v", err)
	}
	if adminProv.DigestAlg != "sha256" || adminProv.Answer.DigestAlg != "sha256" || adminProv.Question == nil || adminProv.Question.DigestAlg != "sha256" || adminProv.Citations[0].DigestAlg != "sha256" {
		t.Fatalf("expected standard digestAlg=sha256 across provenance nodes, got %+v", adminProv)
	}
	if len(adminProv.Generation.QueryPlan) == 0 || len(adminProv.Generation.CitationValidation) == 0 {
		t.Fatalf("expected unredacted QueryPlan & CitationValidation for authorized admin")
	}

	// 2. Non-admin with restricted doc MUST have QueryPlan and CitationValidation redacted!
	memberProv, err := svc.GetAnswerProvenance(ctx, memberA(), "msg-qp-a", true)
	if err != nil {
		t.Fatalf("member GetAnswerProvenance: %v", err)
	}
	if len(memberProv.Generation.QueryPlan) != 0 || len(memberProv.Generation.CitationValidation) != 0 {
		t.Fatalf("restricted doc leaked QueryPlan=%s or CitationValidation=%s", string(memberProv.Generation.QueryPlan), string(memberProv.Generation.CitationValidation))
	}

	// 3. After content purge (metadata_only -> drift.PurgedCount > 0), even admin MUST have QueryPlan and CitationValidation redacted!
	purgedAt := t0.Add(time.Hour)
	_ = db.Model(&models.Document{}).Where("id = ?", "doc-locked").Updates(map[string]any{
		"metadata_only": true, "purged_content_at": &purgedAt,
	}).Error
	purgedAdminProv, err := svc.GetAnswerProvenance(ctx, ownerA(), "msg-qp-a", true)
	if err != nil {
		t.Fatalf("purged admin GetAnswerProvenance: %v", err)
	}
	if purgedAdminProv.Drift.PurgedCount == 0 {
		t.Fatalf("expected drift.PurgedCount > 0, got %+v", purgedAdminProv.Drift)
	}
	if len(purgedAdminProv.Generation.QueryPlan) != 0 || len(purgedAdminProv.Generation.CitationValidation) != 0 {
		t.Fatalf("purged doc leaked QueryPlan=%s or CitationValidation=%s", string(purgedAdminProv.Generation.QueryPlan), string(purgedAdminProv.Generation.CitationValidation))
	}

	// 4. Under ProfileSM, JSON-LD & Turtle exports include rag:digestAlg = "sm3".
	t.Cleanup(func() { cryptoagile.SetDefaultProfile(cryptoagile.ProfileStandard) })
	cryptoagile.SetDefaultProfile(cryptoagile.ProfileSM)
	expLD, err := svc.ExportAnswerProvenance(ctx, ownerA(), "msg-qp-a", "jsonld", false)
	if err != nil {
		t.Fatalf("ExportAnswerProvenance jsonld under SM: %v", err)
	}
	if !strings.Contains(string(expLD.Body), `"rag:digestAlg": "sm3"`) {
		t.Fatalf("expected rag:digestAlg=sm3 in JSON-LD export:\n%s", string(expLD.Body))
	}
	expTTL, err := svc.ExportAnswerProvenance(ctx, ownerA(), "msg-qp-a", "turtle", false)
	if err != nil {
		t.Fatalf("ExportAnswerProvenance turtle under SM: %v", err)
	}
	if !strings.Contains(string(expTTL.Body), `rag:digestAlg "sm3"`) {
		t.Fatalf("expected rag:digestAlg \"sm3\" in Turtle export:\n%s", string(expTTL.Body))
	}
}

type stageRLSRecorder struct {
	begins        int
	commits       int
	setConfigArgs []string
	queries       []string
}

type stageFakeConnector struct{ rec *stageRLSRecorder }

func (c *stageFakeConnector) Connect(context.Context) (driver.Conn, error) {
	return &stageFakeConn{rec: c.rec}, nil
}
func (c *stageFakeConnector) Driver() driver.Driver { return &stageFakeDriver{rec: c.rec} }

type stageFakeDriver struct{ rec *stageRLSRecorder }

func (d *stageFakeDriver) Open(string) (driver.Conn, error) { return &stageFakeConn{rec: d.rec}, nil }

type stageFakeConn struct{ rec *stageRLSRecorder }

func (*stageFakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (*stageFakeConn) Close() error                        { return nil }
func (c *stageFakeConn) Begin() (driver.Tx, error) {
	c.rec.begins++
	return &stageFakeTx{rec: c.rec}, nil
}
func (c *stageFakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.rec.begins++
	return &stageFakeTx{rec: c.rec}, nil
}
func (c *stageFakeConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if strings.Contains(query, "set_config('app.tenant_id'") && len(args) > 0 {
		if s, ok := args[0].Value.(string); ok {
			c.rec.setConfigArgs = append(c.rec.setConfigArgs, s)
		}
	}
	return driver.RowsAffected(1), nil
}
func (c *stageFakeConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.rec.queries = append(c.rec.queries, query)
	return &stageEmptyRows{}, nil
}

type stageFakeTx struct{ rec *stageRLSRecorder }

func (tx *stageFakeTx) Commit() error {
	tx.rec.commits++
	return nil
}
func (*stageFakeTx) Rollback() error { return nil }

type stageEmptyRows struct{}

func (*stageEmptyRows) Columns() []string {
	return []string{"id", "pipeline_run_id", "stage", "status"}
}
func (*stageEmptyRows) Close() error              { return nil }
func (*stageEmptyRows) Next([]driver.Value) error { return io.EOF }

func TestLoadStageRunsBindsTenantContextOutsideHTTPMiddleware(t *testing.T) {
	// 1. SQLite end-to-end: calling GetAnswerProvenance with bare context.Background()
	//    (no HTTP middleware tenant context) binds tenantdb.WithTenant on stage_runs query.
	svc, db := newProvenanceFixture(t)
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	_ = db.Create(&models.Document{
		ID: "doc-sr", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a",
		Filename: "sr.pdf", Status: "EVIDENCE_READY", LatestVersionID: "ver-sr", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.DocumentVersion{
		ID: "ver-sr", DocumentID: "doc-sr", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, Status: "EVIDENCE_READY", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.PipelineRun{
		ID: "run-sr", PipelineType: "ingestion", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-sr", DocumentVersionID: "ver-sr", IdempotencyKey: "idem-sr",
		Status: "COMPLETED", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.StageRun{
		PipelineRunID: "run-sr", Stage: "parse", Status: "COMPLETED", Attempts: 1,
		IdempotencyKey: "idem-sr-parse", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Conversation{
		ID: "conv-sr", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "owner-a", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Message{
		ID: "msg-sr", ConversationID: "conv-sr", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		UserID: "owner-a", Role: "assistant", Content: "Answer [1]", Status: "COMPLETED", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	verSR := "ver-sr"
	_ = db.Create(&models.MessageCitation{
		ID: "cit-sr", MessageID: "msg-sr", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-sr", DocumentVersionID: &verSR, CitationIndex: 1, Rank: 1, CreatedAt: t0,
	}).Error

	var seenStageTenant string
	_ = db.Callback().Query().Before("gorm:query").Register("test:capture_stage_runs_tenant", func(tx *gorm.DB) {
		if tx != nil && tx.Statement != nil && tx.Statement.Schema != nil && tx.Statement.Schema.Table == "stage_runs" {
			seenStageTenant, _ = tenantdb.TenantFrom(tx.Statement.Context)
		}
	})

	prov, err := svc.GetAnswerProvenance(context.Background(), ownerA(), "msg-sr", false)
	if err != nil {
		t.Fatalf("GetAnswerProvenance: %v", err)
	}
	if seenStageTenant != "tenant-a" {
		t.Fatalf("stage_runs query tenant context = %q, want tenant-a", seenStageTenant)
	}
	if len(prov.PipelineRuns) != 1 || len(prov.PipelineRuns[0].Stages) != 1 || prov.PipelineRuns[0].Stages[0].Stage != "parse" {
		t.Fatalf("expected stage runs loaded in provenance, got %+v", prov.PipelineRuns)
	}

	// 2. Fake Postgres under RLSModeEnforce: loadStageRuns with bare context.Background()
	//    runs inside tenantdb.InTx and binds app.tenant_id before querying stage_runs.
	prevMode := tenantdb.CurrentRLSMode()
	if err := tenantdb.ConfigureRLSMode(string(tenantdb.RLSModeEnforce)); err != nil {
		t.Fatalf("ConfigureRLSMode enforce: %v", err)
	}
	t.Cleanup(func() { _ = tenantdb.ConfigureRLSMode(string(prevMode)) })

	rec := &stageRLSRecorder{}
	sqlDB := sql.OpenDB(&stageFakeConnector{rec: rec})
	defer sqlDB.Close()
	pgDB, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open fake pg: %v", err)
	}
	pgSvc := NewService(pgDB, nil)
	artifacts := pipelineArtifactBundle{
		runIDs:      []string{"run-sr"},
		stagesByRun: map[string][]models.StageRun{},
	}
	if err := pgSvc.loadStageRuns(context.Background(), "tenant-a", &artifacts); err != nil {
		t.Fatalf("loadStageRuns under PG RLS enforce: %v", err)
	}
	if rec.begins != 1 || rec.commits != 1 {
		t.Fatalf("expected stage_runs query to run inside tenantdb.InTx, got begins=%d commits=%d", rec.begins, rec.commits)
	}
	if len(rec.setConfigArgs) != 1 || rec.setConfigArgs[0] != "tenant-a" {
		t.Fatalf("expected app.tenant_id=tenant-a set before querying stage_runs, got %v", rec.setConfigArgs)
	}
	if len(rec.queries) != 1 || !strings.Contains(rec.queries[0], "stage_runs") {
		t.Fatalf("expected stage_runs query, got %v", rec.queries)
	}
}

func TestRestrictedDocumentRedactsVersionEvidencePackageHashesAndTableStats(t *testing.T) {
	svc, db := newProvenanceFixture(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	// Configure folder-only ACL on kb-a so member-a can read fld-pub ONLY and NOT fld-secret.
	_ = db.Where("knowledge_base_id = ? AND user_id = ?", "kb-a", "member-a").Delete(&models.KnowledgeBaseMember{}).Error
	_ = db.Create(&models.Folder{
		ID: "fld-pub", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "Public", Path: "/fld-pub/", Depth: 1, CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Folder{
		ID: "fld-secret", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "Secret", Path: "/fld-secret/", Depth: 1, CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.FolderACLEntry{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-pub",
		PrincipalType: models.FolderACLPrincipalUser, PrincipalID: "member-a", UserID: "member-a", Role: "viewer",
		CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = svc.authz.BumpRevision(ctx, "tenant-a")

	secretDocHash := strings.Repeat("d", 64)
	secretChunkHash := strings.Repeat("c", 64)
	pubDocHash := strings.Repeat("a", 64)
	pubChunkHash := strings.Repeat("b", 64)

	// Seed one readable doc and one restricted doc, each with version, evidence package, chunk, and table asset.
	_ = db.Create(&models.Document{
		ID: "doc-pub", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a", FolderID: "fld-pub",
		Filename: "public.pdf", MimeType: "application/pdf", Status: "EVIDENCE_READY", LatestVersionID: "ver-pub", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.DocumentVersion{
		ID: "ver-pub", DocumentID: "doc-pub", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: pubDocHash, SizeBytes: 1024, ACLVersion: 3, Status: "EVIDENCE_READY",
		IndexMode: "hybrid", StorageMode: "full", ParseStatus: "parsed", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.EvidencePackage{
		ID: "pkg-pub", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-pub",
		ContentHash: pubDocHash, ACLVersion: 3, Status: "PUBLISHED", PackageJSON: "{}", CreatedAt: t0,
	}).Error
	_ = db.Create(&models.Chunk{
		ID: "chk-pub", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-pub",
		Ordinal: 1, Content: "public text", ContentHash: pubChunkHash, CurrentRevision: 1, Status: "EVIDENCE_READY", CreatedAt: t0, UpdatedAt: t0,
	}).Error

	_ = db.Create(&models.Document{
		ID: "doc-secret", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a", FolderID: "fld-secret",
		Filename: "board-secret.xlsx", MimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		Status: "EVIDENCE_READY", LatestVersionID: "ver-secret", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.DocumentVersion{
		ID: "ver-secret", DocumentID: "doc-secret", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 2, ContentHash: secretDocHash, SizeBytes: 98765, ACLVersion: 7, Status: "EVIDENCE_READY",
		IndexMode: "hybrid", StorageMode: "tablehouse", ParseStatus: "parsed", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.EvidencePackage{
		ID: "pkg-secret", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-secret",
		ContentHash: secretDocHash, ACLVersion: 7, Status: "PUBLISHED", PackageJSON: "{}", CreatedAt: t0,
	}).Error
	_ = db.Create(&models.Chunk{
		ID: "chk-secret", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-secret",
		Ordinal: 1, Content: "secret text", ContentHash: secretChunkHash, HeadingPath: "Confidential",
		CurrentRevision: 1, Status: "EVIDENCE_READY", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.TableAsset{
		ID: "tbl-secret", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-secret", DocumentVersionID: "ver-secret",
		Sheet: "ExecComp", RowCount: 420, StorageMode: "parquet", CreatedAt: t0, UpdatedAt: t0,
	}).Error

	_ = db.Create(&models.Conversation{
		ID: "conv-sec", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "member-a", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	_ = db.Create(&models.Message{
		ID: "msg-sec", ConversationID: "conv-sec", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		UserID: "member-a", Role: "assistant", Content: "Answer citing [1] and [2]", Status: "COMPLETED", CreatedAt: t0, UpdatedAt: t0,
	}).Error
	verPub, verSec, chkPub, chkSec := "ver-pub", "ver-secret", "chk-pub", "chk-secret"
	_ = db.Create(&models.MessageCitation{
		ID: "cit-pub", MessageID: "msg-sec", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-pub", DocumentVersionID: &verPub, ChunkID: &chkPub,
		CitationIndex: 1, Rank: 1, Quote: "public quote", CreatedAt: t0,
	}).Error
	_ = db.Create(&models.MessageCitation{
		ID: "cit-sec", MessageID: "msg-sec", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-secret", DocumentVersionID: &verSec, ChunkID: &chkSec,
		TableAssetID: "tbl-secret", Sheet: "ExecComp", RowStart: 1, RowEnd: 5,
		CitationIndex: 2, Rank: 2, Quote: "top secret salary quote", CreatedAt: t0,
	}).Error

	// Non-admin (member-a) provenance MUST redact restricted doc's version metadata, evidence package,
	// quote digest, chunk hash, and table stats, while preserving readable doc-pub metadata.
	nonAdminProv, err := svc.GetAnswerProvenance(ctx, memberA(), "msg-sec", true)
	if err != nil {
		t.Fatalf("non-admin GetAnswerProvenance: %v", err)
	}
	for _, v := range nonAdminProv.DocumentVersions {
		if v.DocumentID == "doc-secret" {
			if v.ContentHash != "" || v.SizeBytes != 0 || v.ACLVersion != 0 || v.IndexMode != "" || v.StorageMode != "" || v.ParseStatus != "" {
				t.Fatalf("restricted DocumentVersionNode leaked metadata: %+v", v)
			}
		} else if v.DocumentID == "doc-pub" {
			if v.ContentHash != pubDocHash || v.SizeBytes != 1024 || v.ACLVersion != 3 {
				t.Fatalf("readable DocumentVersionNode lost metadata: %+v", v)
			}
		}
	}
	if len(nonAdminProv.EvidencePackages) != 1 || nonAdminProv.EvidencePackages[0].PackageID != "pkg-pub" {
		t.Fatalf("restricted EvidencePackageNode must be omitted for non-admin, got %+v", nonAdminProv.EvidencePackages)
	}
	for _, c := range nonAdminProv.Citations {
		if c.DocumentID == "doc-secret" {
			if c.Quote != "" || c.QuoteSHA256 != "" || c.DigestAlg != "" || c.Sheet != "" {
				t.Fatalf("restricted CitationNode leaked quote/digest/sheet: %+v", c)
			}
		} else if c.DocumentID == "doc-pub" {
			if c.QuoteSHA256 == "" || c.DigestAlg == "" {
				t.Fatalf("readable CitationNode missing quote digest: %+v", c)
			}
		}
	}
	for _, ch := range nonAdminProv.Chunks {
		if ch.DocumentID == "doc-secret" && (ch.ContentHash != "" || ch.Content != "" || ch.HeadingPath != "") {
			t.Fatalf("restricted ChunkNode leaked hash/content/heading: %+v", ch)
		}
		if ch.DocumentID == "doc-pub" && ch.ContentHash != pubChunkHash {
			t.Fatalf("readable ChunkNode missing ContentHash: %+v", ch)
		}
	}
	if len(nonAdminProv.TableSpans) != 1 || nonAdminProv.TableSpans[0].RowCount != 0 || nonAdminProv.TableSpans[0].StorageMode != "" || nonAdminProv.TableSpans[0].Sheet != "" {
		t.Fatalf("restricted TableSpanNode leaked rowCount/storageMode/sheet: %+v", nonAdminProv.TableSpans)
	}

	// JSON-LD export must omit zero/empty rag:sizeBytes, rag:aclVersion, rag:contentHash, rag:quoteSha256,
	// and restricted evidence package nodes for non-admin callers.
	jsonldBytes, _, err := RenderAnswerJSONLD(nonAdminProv)
	if err != nil {
		t.Fatalf("RenderAnswerJSONLD: %v", err)
	}
	jsonldStr := string(jsonldBytes)
	for _, forbidden := range []string{secretDocHash, secretChunkHash, "pkg-secret", "ExecComp", "98765", "top secret salary"} {
		if strings.Contains(jsonldStr, forbidden) {
			t.Fatalf("JSON-LD export leaked %q for restricted doc:\n%s", forbidden, jsonldStr)
		}
	}
	var parsed map[string]any
	if err := json.Unmarshal(jsonldBytes, &parsed); err != nil {
		t.Fatalf("unmarshal json-ld: %v", err)
	}
	graph, _ := parsed["@graph"].([]any)
	for _, raw := range graph {
		node, _ := raw.(map[string]any)
		if node["id"] == urn("document-version", "ver-secret") {
			for _, field := range []string{"rag:sizeBytes", "rag:aclVersion", "rag:contentHash"} {
				if _, present := node[field]; present {
					t.Fatalf("redacted document-version node must omit %s, got %+v", field, node)
				}
			}
		}
	}

	// Admin caller still sees full version metadata, evidence packages, quote digests, and table stats.
	adminProv, err := svc.GetAnswerProvenance(ctx, ownerA(), "msg-sec", true)
	if err != nil {
		t.Fatalf("admin GetAnswerProvenance: %v", err)
	}
	if len(adminProv.EvidencePackages) != 2 {
		t.Fatalf("admin should see both evidence packages, got %+v", adminProv.EvidencePackages)
	}
	if len(adminProv.TableSpans) != 1 || adminProv.TableSpans[0].RowCount != 420 || adminProv.TableSpans[0].StorageMode != "parquet" {
		t.Fatalf("admin should see table stats, got %+v", adminProv.TableSpans)
	}
}
