package ingestion

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

type sourceACLFixture struct {
	service             *Service
	db                  *gorm.DB
	objects             *memoryObjects
	owner               authz.Principal
	kbAdmin             authz.Principal
	kbEditor            authz.Principal
	kbEditorGranted     authz.Principal
	sourceOnlyReader    authz.Principal
	folder              models.Folder
	manualRootDocID     string
	secretRootDocID     string
	secretFolderDocID   string
	secretChunkID       string
	secretFolderChunkID string
}

func newSourceACLFixture(t *testing.T) sourceACLFixture {
	t.Helper()
	service, db, objects := newReparseFixture(t)
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Folder{}, &models.FolderACLEntry{},
		&models.Department{}, &models.DepartmentMember{},
		&models.SCIMGroup{}, &models.SCIMGroupMember{},
		&models.DocumentSourceACL{}, &models.UploadSession{},
		&models.ChunkRevision{}, &models.OcrCache{}, &models.EmbeddingMigration{},
	); err != nil {
		t.Fatalf("migrate source acl tables: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Create(&models.Tenant{
		ID: "tenant-a", Name: "Tenant A", Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed tenant: %v", err)
	}

	service.SetUploadSupport(UploadSupport{Multipart: newMemoryMultipart(objects), Direct: false, PartSize: 64})
	service.SetEmbedder(NewLocalEmbedder(8))
	service.SetIndexWriter(&chunkRevSpyIndexWriter{useTx: true})
	service.SetPageRenderer(stubPageRenderer{fn: func(targetPage int, purpose string) (PageRenderResult, error) {
		return PageRenderResult{
			TotalPages: 1,
			Pages: []OCRPage{{
				PageNumber: targetPage, Content: []byte("fake-jpg"), MimeType: "image/jpeg",
				Width: 100, Height: 100, KnowledgeBaseID: "kb-a",
			}},
		}, nil
	}})
	service.SetOCR(NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		DB: db, Chatter: &spyVisionChatter{response: "CONFIDENTIAL_OCR_TEXT"}, Model: "vision-test",
	}))

	// Principals:
	// - user-a: tenant owner (BypassSourceACL = true)
	// - kb-admin: tenant member + KB admin (full KB write/delete, NO source ACL grant on secret docs)
	// - kb-editor: tenant member + KB editor (full KB write, NO source ACL grant on secret docs)
	// - kb-editor-granted: tenant member + KB editor + explicit source ACL grant on secret docs
	// - source-only: tenant member (NOT a KB member) + explicit source ACL grant on secret-folder ONLY
	if err := db.Create(&[]models.Membership{
		{TenantID: "tenant-a", UserID: "kb-admin", Role: "member", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", UserID: "kb-editor", Role: "member", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", UserID: "kb-editor-granted", Role: "member", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", UserID: "source-only", Role: "member", CreatedAt: now, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("seed memberships: %v", err)
	}
	if err := db.Create(&[]models.KnowledgeBaseMember{
		{KnowledgeBaseID: "kb-a", UserID: "kb-admin", Role: "admin"},
		{KnowledgeBaseID: "kb-a", UserID: "kb-editor", Role: "editor"},
		{KnowledgeBaseID: "kb-a", UserID: "kb-editor-granted", Role: "editor"},
	}).Error; err != nil {
		t.Fatalf("seed kb members: %v", err)
	}

	ctx := context.Background()
	owner := ownerPrincipal()
	folder, err := service.CreateFolder(ctx, owner, "kb-a", "Confidential", "")
	if err != nil {
		t.Fatalf("create folder: %v", err)
	}

	// Remove default doc-a from newReparseFixture so counts are deterministic.
	if err := db.Where("id = ?", "doc-a").Delete(&models.Document{}).Error; err != nil {
		t.Fatalf("delete doc-a: %v", err)
	}

	seedDoc := func(id, verID, parentChunkID, childChunkID, filename, mimeType, folderID string, sourceACLEnforced bool) {
		t.Helper()
		doc := models.Document{
			ID: id, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "user-a",
			Filename: filename, MimeType: mimeType, Status: StatusEvidenceReady,
			LatestVersionID: verID, FolderID: folderID, SourceACLEnforced: sourceACLEnforced,
			CreatedAt: now, UpdatedAt: now,
		}
		tx := db.WithContext(ctx)
		if folderID == "" {
			tx = tx.Omit("folder_id")
		}
		if err := tx.Create(&doc).Error; err != nil {
			t.Fatalf("seed doc %s: %v", id, err)
		}
		rawBytes := []byte("%PDF-1.4 secret payload " + id)
		srcKey := "src-" + id
		normKey := "norm-" + id
		objects.data[srcKey] = rawBytes
		objects.data[normKey] = []byte(`{"schema_version":"NormalizedDocumentV1","title":"` + filename + `","language":"en","blocks":[{"block_id":"b1","kind":"text","text":"secret text ` + id + `"}]}`)
		if err := db.Create(&models.DocumentVersion{
			ID: verID, DocumentID: id, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			Version: 1, ContentHash: contentHash(rawBytes), SizeBytes: int64(len(rawBytes)),
			SourceObjectKey: srcKey, NormalizedKey: normKey, Status: StatusEvidenceReady,
			ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed version %s: %v", verID, err)
		}
		if err := db.Create(&[]models.Chunk{
			{
				ID: parentChunkID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: verID,
				Ordinal: 0, Content: "parent " + id, ContentHash: hashString("parent " + id),
				Status: StatusParent, CreatedAt: now, UpdatedAt: now,
			},
			{
				ID: childChunkID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: verID,
				ParentID: parentChunkID, Ordinal: 0, Content: "CONFIDENTIAL_CHUNK_" + id,
				ContentHash: hashString("CONFIDENTIAL_CHUNK_" + id), Status: StatusEvidenceReady,
				CurrentRevision: 1, CreatedAt: now, UpdatedAt: now,
			},
		}).Error; err != nil {
			t.Fatalf("seed chunks %s: %v", id, err)
		}
		if err := db.Create(&models.EvidencePackage{
			ID: "pkg-" + verID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: verID,
			ContentHash: contentHash(rawBytes), ACLVersion: 1, Status: StatusEvidenceReady,
			PackageJSON: `{"schema_version":"EvidencePackageV1","chunks":[]}`, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed package %s: %v", verID, err)
		}
	}

	seedDoc("doc-manual-root", "ver-manual-root", "p-manual-root", "c-manual-root", "manual.txt", "text/plain", "", false)
	seedDoc("doc-secret-root", "ver-secret-root", "p-secret-root", "c-secret-root", "secret-root.pdf", "application/pdf", "", true)
	seedDoc("doc-secret-folder", "ver-secret-folder", "p-secret-folder", "c-secret-folder", "secret-folder.pdf", "application/pdf", folder.ID, true)

	// Seed source ACL grants:
	// - kb-editor-granted can access doc-secret-root and doc-secret-folder
	// - source-only can access doc-secret-folder ONLY
	if err := db.Create(&[]models.DocumentSourceACL{
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-secret-root", ConnectorID: "conn-1", PrincipalType: "user", PrincipalID: "kb-editor-granted", CreatedAt: now},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-secret-folder", ConnectorID: "conn-1", PrincipalType: "user", PrincipalID: "kb-editor-granted", CreatedAt: now},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-secret-folder", ConnectorID: "conn-1", PrincipalType: "user", PrincipalID: "source-only", CreatedAt: now},
	}).Error; err != nil {
		t.Fatalf("seed document_source_acls: %v", err)
	}
	if err := service.authz.BumpRevision(ctx, "tenant-a"); err != nil {
		t.Fatalf("bump revision: %v", err)
	}

	return sourceACLFixture{
		service:             service,
		db:                  db,
		objects:             objects,
		owner:               owner,
		kbAdmin:             authz.Principal{SubjectID: "kb-admin", TenantID: "tenant-a", CredentialType: "session"},
		kbEditor:            authz.Principal{SubjectID: "kb-editor", TenantID: "tenant-a", CredentialType: "session"},
		kbEditorGranted:     authz.Principal{SubjectID: "kb-editor-granted", TenantID: "tenant-a", CredentialType: "session"},
		sourceOnlyReader:    authz.Principal{SubjectID: "source-only", TenantID: "tenant-a", CredentialType: "session"},
		folder:              folder,
		manualRootDocID:     "doc-manual-root",
		secretRootDocID:     "doc-secret-root",
		secretFolderDocID:   "doc-secret-folder",
		secretChunkID:       "c-secret-root",
		secretFolderChunkID: "c-secret-folder",
	}
}

// Regression test for D4-1:
//  1. ListDocuments(folderId="root") MUST enforce SingleKBDocumentAccessSQL so
//     confidential source_acl_enforced root docs are never leaked to KB members.
//  2. ListDocuments(folderId=<any>) for a SourceACLOnly user MUST return an empty
//     page BEFORE calling loadFolder to eliminate the folder-ID existence oracle.
func TestD4_1_ListDocumentsRootAndFolderOracle(t *testing.T) {
	f := newSourceACLFixture(t)
	ctx := context.Background()

	// KB editor lacking source ACL grant listing folderId="root" sees ONLY manual root doc.
	rootPage, err := f.service.ListDocuments(ctx, f.kbEditor, "kb-a", DocumentFilter{FolderID: "root"}, "", 50)
	if err != nil {
		t.Fatalf("kbEditor ListDocuments(root): %v", err)
	}
	if len(rootPage.Items) != 1 || rootPage.Items[0].Document.ID != f.manualRootDocID {
		t.Fatalf("kbEditor ListDocuments(root) leaked source-ACL doc: got %+v", rootPage.Items)
	}

	// KB editor WITH source ACL grant listing folderId="root" sees both manual and granted secret root docs.
	grantedRootPage, err := f.service.ListDocuments(ctx, f.kbEditorGranted, "kb-a", DocumentFilter{FolderID: "root"}, "", 50)
	if err != nil {
		t.Fatalf("kbEditorGranted ListDocuments(root): %v", err)
	}
	if len(grantedRootPage.Items) != 2 {
		t.Fatalf("kbEditorGranted ListDocuments(root) = %d items, want 2", len(grantedRootPage.Items))
	}

	// Tenant owner (BypassSourceACL) sees both root docs.
	ownerRootPage, err := f.service.ListDocuments(ctx, f.owner, "kb-a", DocumentFilter{FolderID: "root"}, "", 50)
	if err != nil || len(ownerRootPage.Items) != 2 {
		t.Fatalf("owner ListDocuments(root) = %d, err=%v", len(ownerRootPage.Items), err)
	}

	// SourceACLOnly user probing both an existing folder ID and a non-existent folder ID
	// gets identical empty pages (no 404 vs 200 folder-ID existence oracle).
	existingFolderPage, err := f.service.ListDocuments(ctx, f.sourceOnlyReader, "kb-a", DocumentFilter{FolderID: f.folder.ID}, "", 50)
	if err != nil {
		t.Fatalf("sourceOnlyReader ListDocuments(existing folder) = %v, want empty page without oracle", err)
	}
	if len(existingFolderPage.Items) != 0 {
		t.Fatalf("sourceOnlyReader ListDocuments(existing folder) = %+v, want 0 items", existingFolderPage.Items)
	}
	missingFolderPage, err := f.service.ListDocuments(ctx, f.sourceOnlyReader, "kb-a", DocumentFilter{FolderID: "fld-does-not-exist"}, "", 50)
	if err != nil {
		t.Fatalf("sourceOnlyReader ListDocuments(missing folder) = %v, want empty page (oracle leaked ErrNotFound)", err)
	}
	if len(missingFolderPage.Items) != 0 {
		t.Fatalf("sourceOnlyReader ListDocuments(missing folder) = %+v, want 0 items", missingFolderPage.Items)
	}

	// SourceACLOnly user listing the whole KB (FolderID=="") still sees their granted doc.
	allPage, err := f.service.ListDocuments(ctx, f.sourceOnlyReader, "kb-a", DocumentFilter{}, "", 50)
	if err != nil || len(allPage.Items) != 1 || allPage.Items[0].Document.ID != f.secretFolderDocID {
		t.Fatalf("sourceOnlyReader ListDocuments(all) = %+v, err=%v", allPage.Items, err)
	}
}

// Regression test for D4-2:
// Unauthorized KB admins/editors lacking a source-ACL grant MUST be blocked from
// mutating or exfiltrating confidential source_acl_enforced documents via
// RetryDocumentPageOCR, EditChunk, ActivateChunkRevision, Reparse, RebuildTables,
// SetIndexMode, Upload, CreateUploadSession, Delete, Restore, Purge, BatchDocuments,
// and recursive DeleteFolder.
func TestD4_2_SourceACLEnforcedBlocksUnauthorizedMutationsAndExfiltration(t *testing.T) {
	f := newSourceACLFixture(t)
	ctx := context.Background()

	tag, err := f.service.CreateTag(ctx, f.owner, "kb-a", "Sensitive")
	if err != nil {
		t.Fatalf("create tag: %v", err)
	}

	// 1. Unauthorized KB admin (has KB write + delete, NOT tenant admin, NO source ACL grant)
	//    must be denied across every mutation and exfiltration surface.
	if _, err := f.service.RetryDocumentPageOCR(ctx, f.kbAdmin, f.secretRootDocID, 1); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin RetryDocumentPageOCR = %v, want ErrForbidden", err)
	}
	if _, err := f.service.EditChunk(ctx, f.kbAdmin, f.secretChunkID, EditChunkInput{Content: "overwrite"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin EditChunk = %v, want ErrForbidden", err)
	}
	if _, err := f.service.ActivateChunkRevision(ctx, f.kbAdmin, f.secretChunkID, 1); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin ActivateChunkRevision = %v, want ErrForbidden", err)
	}
	if _, err := f.service.Reparse(ctx, f.kbAdmin, f.secretRootDocID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin Reparse = %v, want ErrForbidden", err)
	}
	if _, err := f.service.RebuildTables(ctx, f.kbAdmin, f.secretRootDocID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin RebuildTables = %v, want ErrForbidden", err)
	}
	if _, err := f.service.SetIndexMode(ctx, f.kbAdmin, f.secretRootDocID, IndexModeLexical); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin SetIndexMode = %v, want ErrForbidden", err)
	}
	if _, err := f.service.ActivateVersion(ctx, f.kbAdmin, f.secretRootDocID, "ver-secret-root"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin ActivateVersion = %v, want ErrForbidden", err)
	}
	if _, err := f.service.Upload(ctx, f.kbAdmin, UploadInput{
		KnowledgeBaseID: "kb-a", DocumentID: f.secretRootDocID, Filename: "overwrite.txt",
		MimeType: "text/plain", Content: []byte("hijack"),
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin Upload(existing source_acl doc) = %v, want ErrForbidden", err)
	}
	if _, err := f.service.CreateUploadSession(ctx, f.kbAdmin, CreateUploadInput{
		KnowledgeBaseID: "kb-a", DocumentID: f.secretRootDocID, Filename: "overwrite.txt",
		MimeType: "text/plain", SizeBytes: 10,
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin CreateUploadSession(existing source_acl doc) = %v, want ErrForbidden", err)
	}
	if err := f.service.Delete(ctx, f.kbAdmin, f.secretRootDocID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin Delete = %v, want ErrForbidden", err)
	}
	if err := f.service.DeleteFolder(ctx, f.kbAdmin, f.folder.ID, true); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin DeleteFolder(recursive with source_acl doc) = %v, want ErrForbidden", err)
	}

	// BatchDocuments must reject move, tag, untag, reparse, and delete on confidential doc.
	for _, input := range []BatchInput{
		{Action: BatchMove, DocumentIDs: []string{f.secretRootDocID}, FolderID: f.folder.ID},
		{Action: BatchTag, DocumentIDs: []string{f.secretRootDocID}, TagIDs: []string{tag.ID}},
		{Action: BatchUntag, DocumentIDs: []string{f.secretRootDocID}, TagIDs: []string{tag.ID}},
		{Action: BatchReparse, DocumentIDs: []string{f.secretRootDocID}},
		{Action: BatchDelete, DocumentIDs: []string{f.secretRootDocID}},
	} {
		results, err := f.service.BatchDocuments(ctx, f.kbAdmin, "kb-a", input)
		if err != nil {
			t.Fatalf("kbAdmin BatchDocuments(%s) unexpected error: %v", input.Action, err)
		}
		if len(results) != 1 || results[0].OK || results[0].ErrorCode != "forbidden" {
			t.Fatalf("kbAdmin BatchDocuments(%s) = %+v, want forbidden", input.Action, results)
		}
	}

	// 2. Source-ACL-only reader WITH a source ACL grant still lacks KB/folder write & delete,
	//    so mutations MUST be denied even though reads succeed.
	if _, err := f.service.Preview(ctx, f.sourceOnlyReader, f.secretFolderDocID); err != nil {
		t.Fatalf("sourceOnlyReader Preview(granted doc): %v", err)
	}
	if _, err := f.service.RetryDocumentPageOCR(ctx, f.sourceOnlyReader, f.secretFolderDocID, 1); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("sourceOnlyReader RetryDocumentPageOCR = %v, want ErrForbidden", err)
	}
	if _, err := f.service.EditChunk(ctx, f.sourceOnlyReader, f.secretFolderChunkID, EditChunkInput{Content: "tamper"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("sourceOnlyReader EditChunk = %v, want ErrForbidden", err)
	}
	if err := f.service.Delete(ctx, f.sourceOnlyReader, f.secretFolderDocID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("sourceOnlyReader Delete = %v, want ErrForbidden", err)
	}

	// 3. KB editor WITH explicit source ACL grant CAN edit the confidential doc.
	edited, err := f.service.EditChunk(ctx, f.kbEditorGranted, f.secretChunkID, EditChunkInput{Content: "updated by authorized editor"})
	if err != nil || edited.Content != "updated by authorized editor" {
		t.Fatalf("kbEditorGranted EditChunk = (%+v, %v)", edited, err)
	}

	// 4. Tenant owner (BypassSourceACL) CAN delete, and unauthorized kbAdmin STILL cannot Restore or Purge it.
	if err := f.service.Delete(ctx, f.owner, f.secretRootDocID); err != nil {
		t.Fatalf("owner Delete: %v", err)
	}
	if _, err := f.service.Restore(ctx, f.kbAdmin, f.secretRootDocID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin Restore(soft-deleted source_acl doc) = %v, want ErrForbidden", err)
	}
	if err := f.service.Purge(ctx, f.kbAdmin, f.secretRootDocID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin Purge(soft-deleted source_acl doc) = %v, want ErrForbidden", err)
	}
	// Tenant owner CAN restore and then delete+purge.
	if _, err := f.service.Restore(ctx, f.owner, f.secretRootDocID); err != nil {
		t.Fatalf("owner Restore: %v", err)
	}
	if err := f.service.Delete(ctx, f.owner, f.secretRootDocID); err != nil {
		t.Fatalf("owner Delete before purge: %v", err)
	}
	if err := f.service.Purge(ctx, f.owner, f.secretRootDocID); err != nil {
		t.Fatalf("owner Purge: %v", err)
	}
}

// Regression test for M4: unauthorized KB admins/editors lacking a source-ACL
// grant MUST be blocked across all upload-session operations (GetUploadSession,
// PutUploadPart, AbortUploadSession, CompleteUploadSession replay, and
// CreateUploadSession idempotency replay) targeting a source_acl_enforced doc.
func TestD4_2_UploadSessionsEnforceSourceACL(t *testing.T) {
	f := newSourceACLFixture(t)
	ctx := context.Background()

	payload := []byte("confidential replacement bytes")
	created, err := f.service.CreateUploadSession(ctx, f.owner, CreateUploadInput{
		KnowledgeBaseID: "kb-a",
		DocumentID:      f.secretRootDocID,
		Filename:        "secret-root-v2.pdf",
		MimeType:        "application/pdf",
		SizeBytes:       int64(len(payload)),
		IdempotencyKey:  "secret-upload-session-1",
	})
	if err != nil {
		t.Fatalf("owner CreateUploadSession: %v", err)
	}

	if _, err := f.service.GetUploadSession(ctx, f.kbAdmin, created.Session.ID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin GetUploadSession = %v, want ErrForbidden", err)
	}
	if _, err := f.service.PutUploadPart(ctx, f.kbAdmin, created.Session.ID, 1, bytes.NewReader(payload), int64(len(payload))); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin PutUploadPart (part poisoning) = %v, want ErrForbidden", err)
	}
	if err := f.service.AbortUploadSession(ctx, f.kbAdmin, created.Session.ID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin AbortUploadSession (upload DoS) = %v, want ErrForbidden", err)
	}
	if _, err := f.service.CompleteUploadSession(ctx, f.kbAdmin, created.Session.ID, "req-1", "trace-1"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin CompleteUploadSession(in-flight) = %v, want ErrForbidden", err)
	}
	if _, err := f.service.CreateUploadSession(ctx, f.kbAdmin, CreateUploadInput{
		KnowledgeBaseID: "kb-a",
		Filename:        "probe.txt",
		MimeType:        "text/plain",
		SizeBytes:       int64(len(payload)),
		IdempotencyKey:  "secret-upload-session-1",
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin CreateUploadSession(idempotency replay) = %v, want ErrForbidden", err)
	}

	// Owner uploads and completes the session cleanly.
	if _, err := f.service.PutUploadPart(ctx, f.owner, created.Session.ID, 1, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("owner PutUploadPart: %v", err)
	}
	if _, err := f.service.CompleteUploadSession(ctx, f.owner, created.Session.ID, "req-ok", "trace-ok"); err != nil {
		t.Fatalf("owner CompleteUploadSession: %v", err)
	}
	// Completed replay MUST also remain forbidden to unauthorized kbAdmin.
	if _, err := f.service.CompleteUploadSession(ctx, f.kbAdmin, created.Session.ID, "req-replay", "trace-replay"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kbAdmin CompleteUploadSession(completed replay) = %v, want ErrForbidden", err)
	}
}

// Regression test for S1 & S2:
//  1. Tenant-admin API keys lacking knowledge_base:read MUST NOT bypass
//     capability checks on source_acl_enforced documents.
//  2. Non-admin KB admins WITH an explicit document_source_acls grant MUST be
//     able to Restore and Purge soft-deleted source_acl_enforced documents.
func TestD4_2_TenantAdminAPIKeyCapabilityAndGrantedSoftDeleteLifecycle(t *testing.T) {
	f := newSourceACLFixture(t)
	ctx := context.Background()

	// S1: Tenant owner API key without knowledge_base:read is denied on read.
	chatOnlyOwnerKey := authz.Principal{
		SubjectID:      f.owner.SubjectID,
		TenantID:       f.owner.TenantID,
		CredentialType: "api_key",
		Capabilities:   []string{"chat"},
	}
	if _, err := f.service.Preview(ctx, chatOnlyOwnerKey, f.secretRootDocID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("tenant owner chat-only API key Preview(source_acl doc) = %v, want ErrForbidden", err)
	}
	readOwnerKey := authz.Principal{
		SubjectID:      f.owner.SubjectID,
		TenantID:       f.owner.TenantID,
		CredentialType: "api_key",
		Capabilities:   []string{"knowledge_base:read"},
	}
	if _, err := f.service.Preview(ctx, readOwnerKey, f.secretRootDocID); err != nil {
		t.Fatalf("tenant owner kb:read API key Preview(source_acl doc) = %v, want nil", err)
	}

	// S2: Seed a non-admin KB admin with an explicit document_source_acls grant.
	now := time.Now().UTC()
	if err := f.db.Create(&models.Membership{
		TenantID: "tenant-a", UserID: "kb-admin-granted", Role: "member", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	if err := f.db.Create(&models.KnowledgeBaseMember{
		KnowledgeBaseID: "kb-a", UserID: "kb-admin-granted", Role: "admin",
	}).Error; err != nil {
		t.Fatalf("seed kb admin member: %v", err)
	}
	if err := f.db.Create(&models.DocumentSourceACL{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: f.secretRootDocID,
		ConnectorID: "conn-1", PrincipalType: "user", PrincipalID: "kb-admin-granted", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed source acl grant: %v", err)
	}
	if err := f.service.authz.BumpRevision(ctx, "tenant-a"); err != nil {
		t.Fatalf("bump revision: %v", err)
	}
	kbAdminGranted := authz.Principal{SubjectID: "kb-admin-granted", TenantID: "tenant-a", CredentialType: "session"}

	if err := f.service.Delete(ctx, kbAdminGranted, f.secretRootDocID); err != nil {
		t.Fatalf("kbAdminGranted Delete: %v", err)
	}
	if _, err := f.service.Restore(ctx, kbAdminGranted, f.secretRootDocID); err != nil {
		t.Fatalf("kbAdminGranted Restore(soft-deleted source_acl doc): %v", err)
	}
	if err := f.service.Delete(ctx, kbAdminGranted, f.secretRootDocID); err != nil {
		t.Fatalf("kbAdminGranted second Delete: %v", err)
	}
	if err := f.service.Purge(ctx, kbAdminGranted, f.secretRootDocID); err != nil {
		t.Fatalf("kbAdminGranted Purge(soft-deleted source_acl doc): %v", err)
	}
}
