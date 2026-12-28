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

type ingestionFolderFixture struct {
	service               *Service
	db                    *gorm.DB
	owner                 authz.Principal
	folderViewer          authz.Principal
	folderEditor          authz.Principal
	kbViewerWithSubEditor authz.Principal
	pubFolder             models.Folder
	subFolder             models.Folder
	privFolder            models.Folder
	rootDocID             string
	pubDocID              string
	subDocID              string
	privDocID             string
	pubAssetID            string
	privAssetID           string
}

func newIngestionFolderFixture(t *testing.T) ingestionFolderFixture {
	t.Helper()
	service, db, objects := newReparseFixture(t)
	if err := db.AutoMigrate(&models.Folder{}, &models.FolderACLEntry{}, &models.UploadSession{}, &models.User{}, &models.OcrCache{}); err != nil {
		t.Fatalf("migrate folder acl tables: %v", err)
	}
	service.SetUploadSupport(UploadSupport{Multipart: newMemoryMultipart(objects), Direct: false, PartSize: 64})
	service.SetTablehouse(&fakeTableReader{result: ColumnarTableResult{
		MatchedRows: 1,
		Rows:        []TableRowView{{RowNumber: 2, Cells: map[string]string{"item": "pen", "qty": "7"}}},
	}})
	owner := ownerPrincipal()
	now := time.Now().UTC()

	// Seed additional tenant members:
	// - fld-viewer: tenant member (not a KB member), folder viewer on /Public/
	// - fld-editor: tenant member (not a KB member), folder editor on /Public/Sub/
	// - kb-viewer-sub-editor: KB viewer + folder editor on /Public/Sub/
	if err := db.Create(&[]models.Membership{
		{TenantID: "tenant-a", UserID: "fld-viewer", Role: "member", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", UserID: "fld-editor", Role: "member", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", UserID: "kb-viewer-sub-editor", Role: "member", CreatedAt: now, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("seed memberships: %v", err)
	}
	if err := db.Create(&models.KnowledgeBaseMember{
		KnowledgeBaseID: "kb-a", UserID: "kb-viewer-sub-editor", Role: "viewer",
	}).Error; err != nil {
		t.Fatalf("seed kb member: %v", err)
	}

	ctx := context.Background()
	pubFolder, err := service.CreateFolder(ctx, owner, "kb-a", "Public", "")
	if err != nil {
		t.Fatalf("create Public: %v", err)
	}
	subFolder, err := service.CreateFolder(ctx, owner, "kb-a", "Sub", pubFolder.ID)
	if err != nil {
		t.Fatalf("create Sub: %v", err)
	}
	privFolder, err := service.CreateFolder(ctx, owner, "kb-a", "Private", "")
	if err != nil {
		t.Fatalf("create Private: %v", err)
	}

	if err := db.Create(&[]models.FolderACLEntry{
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: pubFolder.ID, UserID: "fld-viewer", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: subFolder.ID, UserID: "fld-editor", Role: "editor", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: subFolder.ID, UserID: "kb-viewer-sub-editor", Role: "editor", CreatedAt: now, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("seed folder acl: %v", err)
	}
	if err := service.authz.BumpRevision(ctx, "tenant-a"); err != nil {
		t.Fatalf("bump revision: %v", err)
	}

	seedDoc := func(id, verID, chunkID, assetID, name, folderID string) {
		doc := models.Document{
			ID: id, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "user-a",
			Filename: name, MimeType: "text/plain", Status: StatusEvidenceReady, LatestVersionID: verID,
			FolderID: folderID, CreatedAt: now, UpdatedAt: now,
		}
		tx := db.WithContext(ctx)
		if folderID == "" {
			tx = tx.Omit("folder_id")
		}
		if err := tx.Create(&doc).Error; err != nil {
			t.Fatalf("seed doc %s: %v", id, err)
		}
		normalizedKey := "norm-" + id
		objects.data[normalizedKey] = []byte(`{"schema_version":"NormalizedDocumentV1","title":"` + name + `","language":"en","blocks":[{"block_id":"b1","kind":"text","text":"content ` + id + `"}]}`)
		if err := db.Create(&models.DocumentVersion{
			ID: verID, DocumentID: id, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			Version: 1, ContentHash: "h-" + verID, SizeBytes: 16, SourceObjectKey: "src-" + id,
			NormalizedKey: normalizedKey, Status: StatusEvidenceReady, ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed ver %s: %v", verID, err)
		}
		objects.data["src-"+id] = []byte("source bytes " + id)
		if err := db.Create(&models.Chunk{
			ID: chunkID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: verID,
			Ordinal: 0, Content: "chunk " + id, ContentHash: "ch-" + id, Status: StatusEvidenceReady, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed chunk %s: %v", chunkID, err)
		}
		if assetID != "" {
			if err := db.Create(&models.TableAsset{
				ID: assetID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: id, DocumentVersionID: verID,
				Sheet: "Sheet1", Header: `["item","qty"]`, RowCount: 1, ColumnCount: 2,
				StorageURI: "tablehouse/" + assetID, StorageFormat: "parquet",
				MaterializedRows: 1, MaterializeStatus: MaterializeStatusReady, CreatedAt: now,
			}).Error; err != nil {
				t.Fatalf("seed asset %s: %v", assetID, err)
			}
			if err := db.Create(&models.TableRow{
				ID: "row-" + assetID, TableAssetID: assetID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: id,
				RowNumber: 2, Cells: `{"item":"pen","qty":"7"}`, CreatedAt: now,
			}).Error; err != nil {
				t.Fatalf("seed row %s: %v", assetID, err)
			}
		}
	}

	// doc-a from newReparseFixture is at root; seed explicit docs for root, pub, sub, private.
	if err := db.Where("id = ?", "doc-a").Delete(&models.Document{}).Error; err != nil {
		t.Fatalf("cleanup doc-a: %v", err)
	}
	seedDoc("doc-root", "ver-root", "chk-root", "", "root.txt", "")
	seedDoc("doc-pub", "ver-pub", "chk-pub", "asset-pub", "pub.txt", pubFolder.ID)
	seedDoc("doc-sub", "ver-sub", "chk-sub", "", "sub.txt", subFolder.ID)
	seedDoc("doc-priv", "ver-priv", "chk-priv", "asset-priv", "priv.txt", privFolder.ID)

	return ingestionFolderFixture{
		service:               service,
		db:                    db,
		owner:                 owner,
		folderViewer:          authz.Principal{SubjectID: "fld-viewer", TenantID: "tenant-a", CredentialType: "session"},
		folderEditor:          authz.Principal{SubjectID: "fld-editor", TenantID: "tenant-a", CredentialType: "session"},
		kbViewerWithSubEditor: authz.Principal{SubjectID: "kb-viewer-sub-editor", TenantID: "tenant-a", CredentialType: "session"},
		pubFolder:             pubFolder,
		subFolder:             subFolder,
		privFolder:            privFolder,
		rootDocID:             "doc-root",
		pubDocID:              "doc-pub",
		subDocID:              "doc-sub",
		privDocID:             "doc-priv",
		pubAssetID:            "asset-pub",
		privAssetID:           "asset-priv",
	}
}

func TestFolderACLReadListPreviewOCRAndTable(t *testing.T) {
	f := newIngestionFolderFixture(t)
	ctx := context.Background()

	// Folder viewer sees /Public/ and /Public/Sub/ via inheritance, never /Private/.
	folders, err := f.service.ListFolders(ctx, f.folderViewer, "kb-a")
	if err != nil {
		t.Fatalf("folderViewer ListFolders: %v", err)
	}
	if len(folders) != 2 || folders[0].ID != f.pubFolder.ID || folders[1].ID != f.subFolder.ID {
		t.Fatalf("folderViewer folders = %+v, want [Public, Sub]", folders)
	}

	// Folder editor on /Public/Sub/ sees ONLY /Public/Sub/ (never parent /Public/ or /Private/).
	editorFolders, err := f.service.ListFolders(ctx, f.folderEditor, "kb-a")
	if err != nil {
		t.Fatalf("folderEditor ListFolders: %v", err)
	}
	if len(editorFolders) != 1 || editorFolders[0].ID != f.subFolder.ID {
		t.Fatalf("folderEditor folders = %+v, want [Sub]", editorFolders)
	}

	// ListDocuments: All excludes root and private for folderViewer.
	allPage, err := f.service.ListDocuments(ctx, f.folderViewer, "kb-a", DocumentFilter{}, "", 50)
	if err != nil {
		t.Fatalf("folderViewer ListDocuments(all): %v", err)
	}
	if len(allPage.Items) != 2 {
		t.Fatalf("folderViewer ListDocuments(all) = %d items, want 2 (pub+sub)", len(allPage.Items))
	}
	if _, err := f.service.ListDocuments(ctx, f.folderViewer, "kb-a", DocumentFilter{FolderID: "root"}, "", 50); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("folderViewer ListDocuments(root) = %v, want ErrForbidden", err)
	}
	if _, err := f.service.ListDocuments(ctx, f.folderViewer, "kb-a", DocumentFilter{FolderID: f.privFolder.ID}, "", 50); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("folderViewer ListDocuments(priv) = %v, want ErrForbidden", err)
	}

	// KB viewer with Sub editor still has full KB read access.
	kbViewerAll, err := f.service.ListDocuments(ctx, f.kbViewerWithSubEditor, "kb-a", DocumentFilter{}, "", 50)
	if err != nil || len(kbViewerAll.Items) != 4 {
		t.Fatalf("kbViewerWithSubEditor ListDocuments(all) = %d, err=%v", len(kbViewerAll.Items), err)
	}

	// Document read/preview/chunks/status/OCR review checks.
	if _, err := f.service.Preview(ctx, f.folderViewer, f.subDocID); err != nil {
		t.Fatalf("folderViewer Preview(sub): %v", err)
	}
	if _, err := f.service.Chunks(ctx, f.folderViewer, f.pubDocID, 0, 10); err != nil {
		t.Fatalf("folderViewer Chunks(pub): %v", err)
	}
	if _, err := f.service.GetOCRReview(ctx, f.folderViewer, f.pubDocID); err != nil {
		t.Fatalf("folderViewer GetOCRReview(pub): %v", err)
	}
	for _, deniedID := range []string{f.rootDocID, f.privDocID} {
		if _, err := f.service.Preview(ctx, f.folderViewer, deniedID); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("folderViewer Preview(%s) = %v, want ErrForbidden", deniedID, err)
		}
		if _, err := f.service.Status(ctx, f.folderViewer, deniedID); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("folderViewer Status(%s) = %v, want ErrForbidden", deniedID, err)
		}
		if _, err := f.service.GetOCRReview(ctx, f.folderViewer, deniedID); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("folderViewer GetOCRReview(%s) = %v, want ErrForbidden", deniedID, err)
		}
	}

	// Table assets & QueryTable / AskTable respect folder ACLs.
	assets, err := f.service.ListTableAssets(ctx, f.folderViewer, "kb-a")
	if err != nil {
		t.Fatalf("ListTableAssets: %v", err)
	}
	if len(assets) != 1 || assets[0].ID != f.pubAssetID {
		t.Fatalf("folderViewer ListTableAssets = %+v, want only pubAsset", assets)
	}
	if res, err := f.service.QueryTable(ctx, f.folderViewer, "kb-a", TableQuery{AssetID: f.pubAssetID, Limit: 5}); err != nil || res.MatchedRows != 1 {
		t.Fatalf("folderViewer QueryTable(pub) = %+v, %v", res, err)
	}
	if _, err := f.service.QueryTable(ctx, f.folderViewer, "kb-a", TableQuery{AssetID: f.privAssetID, Limit: 5}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("folderViewer QueryTable(priv) = %v, want ErrForbidden", err)
	}
	if _, err := f.service.AskTable(ctx, f.folderViewer, "kb-a", TableAskInput{AssetID: f.privAssetID, Question: "count rows"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("folderViewer AskTable(priv) = %v, want ErrForbidden", err)
	}
}

func TestFolderACLWriteUploadResumableFolderAndBatch(t *testing.T) {
	f := newIngestionFolderFixture(t)
	ctx := context.Background()

	// Folder viewer cannot upload, reparse, delete, or create subfolders.
	if _, err := f.service.Upload(ctx, f.folderViewer, UploadInput{
		KnowledgeBaseID: "kb-a", FolderID: f.pubFolder.ID, Filename: "nope.txt", Content: []byte("no"),
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("folderViewer Upload(pub) = %v, want ErrForbidden", err)
	}
	if _, err := f.service.Reparse(ctx, f.folderViewer, f.pubDocID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("folderViewer Reparse(pub) = %v, want ErrForbidden", err)
	}

	// Folder editor on /Public/Sub/ cannot upload to root or /Public/ or replace /Public/ doc.
	for _, targetFolder := range []string{"", f.pubFolder.ID, f.privFolder.ID} {
		if _, err := f.service.Upload(ctx, f.folderEditor, UploadInput{
			KnowledgeBaseID: "kb-a", FolderID: targetFolder, Filename: "x.txt", Content: []byte("x"),
		}); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("folderEditor Upload(folder=%q) = %v, want ErrForbidden", targetFolder, err)
		}
	}
	// Replacing existing doc-pub while passing granted FolderID must still be rejected!
	if _, err := f.service.Upload(ctx, f.folderEditor, UploadInput{
		KnowledgeBaseID: "kb-a", DocumentID: f.pubDocID, FolderID: f.subFolder.ID, Filename: "hijack.txt", Content: []byte("hijack"),
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("replacing doc-pub with granted subFolder = %v, want ErrForbidden", err)
	}

	// Folder editor CAN upload into /Public/Sub/.
	upRes, err := f.service.Upload(ctx, f.folderEditor, UploadInput{
		KnowledgeBaseID: "kb-a", FolderID: f.subFolder.ID, Filename: "allowed.txt", Content: []byte("hello"),
	})
	if err != nil {
		t.Fatalf("folderEditor Upload(sub) = %v", err)
	}

	// Resumable upload session: rejected on /Public/, allowed on /Public/Sub/.
	if _, err := f.service.CreateUploadSession(ctx, f.folderEditor, CreateUploadInput{
		KnowledgeBaseID: "kb-a", FolderID: f.pubFolder.ID, Filename: "r.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "k-deny",
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("folderEditor CreateUploadSession(pub) = %v, want ErrForbidden", err)
	}
	sessRes, err := f.service.CreateUploadSession(ctx, f.folderEditor, CreateUploadInput{
		KnowledgeBaseID: "kb-a", FolderID: f.subFolder.ID, Filename: "ok.txt", MimeType: "text/plain", SizeBytes: 5, IdempotencyKey: "k-allow",
	})
	if err != nil {
		t.Fatalf("folderEditor CreateUploadSession(sub) = %v", err)
	}
	if _, err := f.service.PutUploadPart(ctx, f.folderEditor, sessRes.Session.ID, 1, bytes.NewReader([]byte("12345")), 5); err != nil {
		t.Fatalf("folderEditor PutUploadPart: %v", err)
	}
	if _, err := f.service.CompleteUploadSession(ctx, f.folderEditor, sessRes.Session.ID, "req-1", "tr-1"); err != nil {
		t.Fatalf("folderEditor CompleteUploadSession: %v", err)
	}

	// KB viewer + Sub editor CAN create subfolder under /Public/Sub/ and move it within /Public/Sub/,
	// cannot create sibling under root or /Public/ or move child out to /Public/.
	if _, err := f.service.CreateFolder(ctx, f.kbViewerWithSubEditor, "kb-a", "DeniedRoot", ""); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("CreateFolder(root) = %v, want ErrForbidden", err)
	}
	child, err := f.service.CreateFolder(ctx, f.kbViewerWithSubEditor, "kb-a", "Leaf", f.subFolder.ID)
	if err != nil {
		t.Fatalf("CreateFolder(under sub): %v", err)
	}
	if _, err := f.service.UpdateFolder(ctx, f.kbViewerWithSubEditor, child.ID, FolderUpdate{ParentID: &f.pubFolder.ID}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("moving child out of granted subtree = %v, want ErrForbidden", err)
	}
	newName := "LeafRenamed"
	if _, err := f.service.UpdateFolder(ctx, f.kbViewerWithSubEditor, child.ID, FolderUpdate{Name: &newName}); err != nil {
		t.Fatalf("renaming Leaf inside subtree: %v", err)
	}

	// BatchDocuments enforces per-item folder ACL and returns partial results.
	results, err := f.service.BatchDocuments(ctx, f.kbViewerWithSubEditor, "kb-a", BatchInput{
		Action:      BatchMove,
		FolderID:    child.ID,
		DocumentIDs: []string{upRes.Document.ID, f.privDocID},
	})
	if err != nil {
		t.Fatalf("BatchDocuments(move): %v", err)
	}
	if len(results) != 2 || !results[0].OK || results[1].OK || results[1].ErrorCode != "forbidden" {
		t.Fatalf("unexpected BatchDocuments partial results = %+v", results)
	}
	reparseResults, err := f.service.BatchDocuments(ctx, f.kbViewerWithSubEditor, "kb-a", BatchInput{
		Action:      BatchReparse,
		DocumentIDs: []string{f.pubDocID, f.privDocID},
	})
	if err != nil {
		t.Fatalf("BatchDocuments(reparse): %v", err)
	}
	if len(reparseResults) != 2 || reparseResults[0].OK || reparseResults[0].ErrorCode != "forbidden" || reparseResults[1].OK || reparseResults[1].ErrorCode != "forbidden" {
		t.Fatalf("unexpected BatchDocuments(reparse) results = %+v", reparseResults)
	}

	// Folder editor cannot recursively delete non-empty folder (requires delete), nor delete /Public/,
	// CAN delete an empty subfolder inside /Public/Sub/ non-recursively.
	if err := f.service.DeleteFolder(ctx, f.kbViewerWithSubEditor, child.ID, true); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("recursive DeleteFolder(Leaf) by editor = %v, want ErrForbidden", err)
	}
	if _, err := f.service.BatchDocuments(ctx, f.kbViewerWithSubEditor, "kb-a", BatchInput{
		Action: BatchMove, FolderID: f.subFolder.ID, DocumentIDs: []string{upRes.Document.ID},
	}); err != nil {
		t.Fatalf("move doc back out of Leaf: %v", err)
	}
	if err := f.service.DeleteFolder(ctx, f.kbViewerWithSubEditor, f.pubFolder.ID, false); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("DeleteFolder(pub) = %v, want ErrForbidden", err)
	}
	if err := f.service.DeleteFolder(ctx, f.kbViewerWithSubEditor, child.ID, false); err != nil {
		t.Fatalf("DeleteFolder(Leaf non-recursive): %v", err)
	}
	// Recursive delete of a folder cleans up attached folder ACL entries as well.
	if err := f.db.Create(&models.FolderACLEntry{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: f.privFolder.ID, UserID: "fld-viewer", Role: "viewer",
	}).Error; err != nil {
		t.Fatalf("seed priv acl: %v", err)
	}
	if err := f.service.DeleteFolder(ctx, f.owner, f.privFolder.ID, true); err != nil {
		t.Fatalf("DeleteFolder(priv recursive): %v", err)
	}
	var aclCount int64
	if err := f.db.Model(&models.FolderACLEntry{}).Where("folder_id = ?", f.privFolder.ID).Count(&aclCount).Error; err != nil {
		t.Fatalf("count remaining acl entries: %v", err)
	}
	if aclCount != 0 {
		t.Fatalf("expected folder ACL entries to be removed on folder delete, got %d", aclCount)
	}
}
