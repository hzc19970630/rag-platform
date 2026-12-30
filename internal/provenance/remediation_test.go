package provenance

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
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
