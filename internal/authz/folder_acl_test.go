package authz

import (
	"context"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func setupFolderACLDB(t *testing.T) (*Service, func()) {
	t.Helper()
	db := openAuthzDB(t)
	if err := db.AutoMigrate(&models.User{}, &models.Document{}, &models.DocumentVersion{}, &models.Chunk{}); err != nil {
		t.Fatalf("migrate folder acl fixture tables: %v", err)
	}
	now := time.Now().UTC()
	users := []models.User{
		{ID: "owner-a", Email: "owner-a@test", DisplayName: "Owner A", CreatedAt: now, UpdatedAt: now},
		{ID: "kb-viewer-a", Email: "kb-viewer-a@test", DisplayName: "KB Viewer A", CreatedAt: now, UpdatedAt: now},
		{ID: "folder-viewer-a", Email: "fv@test", DisplayName: "Folder Viewer", CreatedAt: now, UpdatedAt: now},
		{ID: "folder-editor-a", Email: "fe@test", DisplayName: "Folder Editor", CreatedAt: now, UpdatedAt: now},
		{ID: "owner-b", Email: "owner-b@test", DisplayName: "Owner B", CreatedAt: now, UpdatedAt: now},
	}
	if err := db.Create(&users).Error; err != nil {
		t.Fatalf("seed users: %v", err)
	}
	memberships := []models.Membership{
		{TenantID: "tenant-a", UserID: "owner-a", Role: "owner"},
		{TenantID: "tenant-a", UserID: "kb-viewer-a", Role: "viewer"},
		{TenantID: "tenant-a", UserID: "folder-viewer-a", Role: "viewer"},
		{TenantID: "tenant-a", UserID: "folder-editor-a", Role: "member"},
		{TenantID: "tenant-b", UserID: "owner-b", Role: "owner"},
	}
	if err := db.Create(&memberships).Error; err != nil {
		t.Fatalf("seed memberships: %v", err)
	}
	kbs := []models.KnowledgeBase{
		{ID: "kb-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB A"},
		{ID: "kb-b", TenantID: "tenant-b", OwnerID: "owner-b", Name: "KB B"},
	}
	if err := db.Create(&kbs).Error; err != nil {
		t.Fatalf("seed kbs: %v", err)
	}
	if err := db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-a", UserID: "kb-viewer-a", Role: "viewer"}).Error; err != nil {
		t.Fatalf("seed kb member: %v", err)
	}
	p := func(s string) *string { return &s }
	folders := []models.Folder{
		{ID: "fld-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "Contracts", Path: "/fld-1/", Depth: 1},
		{ID: "fld-2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ParentID: p("fld-1"), Name: "2026", Path: "/fld-1/fld-2/", Depth: 2},
		{ID: "fld-10", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "Secret10", Path: "/fld-10/", Depth: 1},
		{ID: "fld-secret", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "Secret", Path: "/fld-secret/", Depth: 1},
		{ID: "fld-b", TenantID: "tenant-b", KnowledgeBaseID: "kb-b", Name: "Tenant B Folder", Path: "/fld-b/", Depth: 1},
	}
	if err := db.Create(&folders).Error; err != nil {
		t.Fatalf("seed folders: %v", err)
	}
	acls := []models.FolderACLEntry{
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-1", UserID: "folder-viewer-a", Role: "viewer"},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-1", UserID: "folder-editor-a", Role: "editor"},
		// Additive folder editor grant on a full KB viewer.
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-2", UserID: "kb-viewer-a", Role: "editor"},
	}
	if err := db.Create(&acls).Error; err != nil {
		t.Fatalf("seed folder acls: %v", err)
	}
	docs := []models.Document{
		{ID: "doc-root", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a", Filename: "root.txt", MimeType: "text/plain", Status: "EVIDENCE_READY", LatestVersionID: "ver-root"},
		{ID: "doc-f1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a", FolderID: "fld-1", Filename: "f1.txt", MimeType: "text/plain", Status: "EVIDENCE_READY", LatestVersionID: "ver-f1"},
		{ID: "doc-f2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a", FolderID: "fld-2", Filename: "f2.txt", MimeType: "text/plain", Status: "EVIDENCE_READY", LatestVersionID: "ver-f2"},
		{ID: "doc-f10", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a", FolderID: "fld-10", Filename: "f10.txt", MimeType: "text/plain", Status: "EVIDENCE_READY", LatestVersionID: "ver-f10"},
	}
	for _, doc := range docs {
		q := db.Model(&models.Document{})
		if doc.FolderID == "" {
			q = q.Omit("folder_id")
		}
		if err := q.Create(&doc).Error; err != nil {
			t.Fatalf("seed doc %s: %v", doc.ID, err)
		}
	}
	versions := []models.DocumentVersion{
		{ID: "ver-root", DocumentID: "doc-root", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Version: 1, ContentHash: "h0", SizeBytes: 10, SourceObjectKey: "k0", Status: "EVIDENCE_READY"},
		{ID: "ver-f1", DocumentID: "doc-f1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Version: 1, ContentHash: "h1", SizeBytes: 10, SourceObjectKey: "k1", Status: "EVIDENCE_READY"},
		{ID: "ver-f2", DocumentID: "doc-f2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Version: 1, ContentHash: "h2", SizeBytes: 10, SourceObjectKey: "k2", Status: "EVIDENCE_READY"},
		{ID: "ver-f10", DocumentID: "doc-f10", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Version: 1, ContentHash: "h10", SizeBytes: 10, SourceObjectKey: "k10", Status: "EVIDENCE_READY"},
	}
	if err := db.Create(&versions).Error; err != nil {
		t.Fatalf("seed versions: %v", err)
	}
	chunks := []models.Chunk{
		{ID: "chk-root", DocumentVersionID: "ver-root", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Ordinal: 0, Content: "root", ContentHash: "c0", Status: "EVIDENCE_READY"},
		{ID: "chk-f1", DocumentVersionID: "ver-f1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Ordinal: 0, Content: "f1", ContentHash: "c1", Status: "EVIDENCE_READY"},
		{ID: "chk-f2", DocumentVersionID: "ver-f2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Ordinal: 0, Content: "f2", ContentHash: "c2", Status: "EVIDENCE_READY"},
		{ID: "chk-f10", DocumentVersionID: "ver-f10", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Ordinal: 0, Content: "f10", ContentHash: "c10", Status: "EVIDENCE_READY"},
	}
	if err := db.Create(&chunks).Error; err != nil {
		t.Fatalf("seed chunks: %v", err)
	}

	service, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("new authz service: %v", err)
	}
	cleanup := func() {
		// Force folder move / revoke checks using the same db handle via closures in individual tests if needed.
	}
	return service, cleanup
}

func TestFolderACLSubtreeInheritanceAndAdditiveNoDeny(t *testing.T) {
	service, _ := setupFolderACLDB(t)
	ctx := context.Background()

	folderViewer := Principal{TenantID: "tenant-a", SubjectID: "folder-viewer-a", CredentialType: "session"}
	folderEditor := Principal{TenantID: "tenant-a", SubjectID: "folder-editor-a", CredentialType: "session"}
	kbViewer := Principal{TenantID: "tenant-a", SubjectID: "kb-viewer-a", CredentialType: "session"}
	ownerB := Principal{TenantID: "tenant-b", SubjectID: "owner-b", CredentialType: "session"}

	assertAllow := func(p Principal, target ResourceTarget, action string, want bool) {
		t.Helper()
		got, err := service.AuthorizeResource(ctx, p, target, action)
		if err != nil {
			t.Fatalf("AuthorizeResource(%s, %+v, %s) err = %v", p.SubjectID, target, action, err)
		}
		if got != want {
			t.Fatalf("AuthorizeResource(%s, %+v, %s) = %v, want %v", p.SubjectID, target, action, got, want)
		}
	}

	// Non-member folder viewer: discovers KB workspace, reads fld-1 and descendant fld-2,
	// denied on root, fld-10 (prefix boundary), fld-secret, all writes, deletes, manage_members.
	assertAllow(folderViewer, ResourceTarget{KnowledgeBaseID: "kb-a"}, "read", true)
	assertAllow(folderViewer, ResourceTarget{KnowledgeBaseID: "kb-a"}, "write", false)
	assertAllow(folderViewer, ResourceTarget{KnowledgeBaseID: "kb-a"}, "manage_members", false)
	assertAllow(folderViewer, ResourceTarget{KnowledgeBaseID: "kb-a", FolderScoped: true}, "read", false)
	assertAllow(folderViewer, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-1", FolderScoped: true}, "read", true)
	assertAllow(folderViewer, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-2", FolderScoped: true}, "read", true)
	assertAllow(folderViewer, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-10", FolderScoped: true}, "read", false)
	assertAllow(folderViewer, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-secret", FolderScoped: true}, "read", false)
	assertAllow(folderViewer, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-1", FolderScoped: true}, "write", false)
	assertAllow(folderViewer, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-2", FolderScoped: true}, "delete", false)

	// Non-member folder editor: reads + writes fld-1 and fld-2, still denied root/sibling/delete/manage_members/KB write.
	assertAllow(folderEditor, ResourceTarget{KnowledgeBaseID: "kb-a"}, "read", true)
	assertAllow(folderEditor, ResourceTarget{KnowledgeBaseID: "kb-a"}, "write", false)
	assertAllow(folderEditor, ResourceTarget{KnowledgeBaseID: "kb-a", FolderScoped: true}, "write", false)
	assertAllow(folderEditor, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-1", FolderScoped: true}, "write", true)
	assertAllow(folderEditor, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-2", FolderScoped: true}, "write", true)
	assertAllow(folderEditor, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-2", FolderScoped: true}, "delete", false)
	assertAllow(folderEditor, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-secret", FolderScoped: true}, "write", false)

	// Full KB viewer keeps whole KB readability (root + all folders) + additive write only on fld-2.
	assertAllow(kbViewer, ResourceTarget{KnowledgeBaseID: "kb-a", FolderScoped: true}, "read", true)
	assertAllow(kbViewer, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-secret", FolderScoped: true}, "read", true)
	assertAllow(kbViewer, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-1", FolderScoped: true}, "write", false)
	assertAllow(kbViewer, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-2", FolderScoped: true}, "write", true)

	// Cross-tenant folder ID forged under tenant B fails closed.
	assertAllow(ownerB, ResourceTarget{KnowledgeBaseID: "kb-b", FolderID: "fld-1", FolderScoped: true}, "read", false)
}

func TestFolderACLScopeAndFilterReadable(t *testing.T) {
	service, _ := setupFolderACLDB(t)
	ctx := context.Background()

	fvPrincipal := Principal{TenantID: "tenant-a", SubjectID: "folder-viewer-a", CredentialType: "session"}
	fvScope, err := service.BuildScope(ctx, fvPrincipal, QueryTarget{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("folder viewer BuildScope: %v", err)
	}
	access, ok := fvScope.FolderScopes["kb-a"]
	if !ok {
		t.Fatalf("expected FolderScopes entry for folder-only user, got %+v", fvScope)
	}
	if len(access.FolderIDs) != 2 || access.FolderIDs[0] != "fld-1" || access.FolderIDs[1] != "fld-2" {
		t.Fatalf("FolderScopes[kb-a] = %+v, want [fld-1 fld-2]", access)
	}
	if len(fvScope.WritableFolderIDs["kb-a"]) != 0 {
		t.Fatalf("folder viewer must have no writable folders, got %+v", fvScope.WritableFolderIDs)
	}

	fePrincipal := Principal{TenantID: "tenant-a", SubjectID: "folder-editor-a", CredentialType: "session"}
	feScope, err := service.BuildScope(ctx, fePrincipal, QueryTarget{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("folder editor BuildScope: %v", err)
	}
	if len(feScope.WritableFolderIDs["kb-a"]) != 2 {
		t.Fatalf("folder editor writable folders = %+v, want [fld-1 fld-2]", feScope.WritableFolderIDs)
	}

	// API key narrowed to read-only must strip WritableFolderIDs.
	readOnlyKey := Principal{
		TenantID:       "tenant-a",
		SubjectID:      "folder-editor-a",
		CredentialType: "api_key",
		Capabilities:   []string{"knowledge_base:read"},
	}
	keyScope, err := service.BuildScope(ctx, readOnlyKey, QueryTarget{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("read-only key BuildScope: %v", err)
	}
	if len(keyScope.WritableFolderIDs) != 0 {
		t.Fatalf("read-only api key must drop WritableFolderIDs, got %+v", keyScope.WritableFolderIDs)
	}
	if allowed, err := service.AuthorizeResource(ctx, readOnlyKey, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-1", FolderScoped: true}, "write"); err != nil || allowed {
		t.Fatalf("read-only api key must not write granted folder, allowed=%v err=%v", allowed, err)
	}
	otherKBKey := Principal{
		TenantID:               "tenant-a",
		SubjectID:              "folder-editor-a",
		CredentialType:         "api_key",
		Capabilities:           []string{"knowledge_base:read"},
		APIKeyKnowledgeBaseIDs: []string{"kb-other"},
	}
	if allowed, err := service.AuthorizeResource(ctx, otherKBKey, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-1", FolderScoped: true}, "read"); err != nil || allowed {
		t.Fatalf("out-of-scope api key must be denied by AuthorizeResource, allowed=%v err=%v", allowed, err)
	}

	// Full KB viewer keeps FolderScopes empty (full KB read) and gets WritableFolderIDs[kb-a] = [fld-2].
	kbViewerScope, err := service.BuildScope(ctx, Principal{TenantID: "tenant-a", SubjectID: "kb-viewer-a", CredentialType: "session"}, QueryTarget{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("kb viewer BuildScope: %v", err)
	}
	if len(kbViewerScope.FolderScopes) != 0 {
		t.Fatalf("KB member must remain unrestricted in FolderScopes, got %+v", kbViewerScope.FolderScopes)
	}
	if len(kbViewerScope.WritableFolderIDs["kb-a"]) != 1 || kbViewerScope.WritableFolderIDs["kb-a"][0] != "fld-2" {
		t.Fatalf("KB viewer WritableFolderIDs = %+v, want [fld-2]", kbViewerScope.WritableFolderIDs)
	}

	// FilterReadable rejects root and fld-10 chunks for folder-only viewer while keeping fld-1 and fld-2.
	refs := []ResourceRef{
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ResourceID: "chk-root", ResourceType: "chunk"},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ResourceID: "chk-f1", ResourceType: "chunk"},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ResourceID: "chk-f2", ResourceType: "chunk"},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ResourceID: "chk-f10", ResourceType: "chunk"},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ResourceID: "doc-f1", ResourceType: "document"},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ResourceID: "doc-root", ResourceType: "document"},
	}
	readable, err := service.FilterReadable(ctx, fvScope, refs)
	if err != nil {
		t.Fatalf("FilterReadable error: %v", err)
	}
	if len(readable) != 3 || readable[0].ResourceID != "chk-f1" || readable[1].ResourceID != "chk-f2" || readable[2].ResourceID != "doc-f1" {
		t.Fatalf("FilterReadable = %+v, want [chk-f1 chk-f2 doc-f1]", readable)
	}

	// Unscoped KB viewer can read all chunks including root and fld-10.
	kbReadable, err := service.FilterReadable(ctx, kbViewerScope, refs)
	if err != nil || len(kbReadable) != len(refs) {
		t.Fatalf("kb viewer FilterReadable = %d (%v), want %d", len(kbReadable), err, len(refs))
	}
}

func TestFolderACLMoveOutOfSubtreeAndRevokeIsImmediate(t *testing.T) {
	db := openAuthzDB(t)
	if err := db.AutoMigrate(&models.User{}, &models.Document{}, &models.DocumentVersion{}, &models.Chunk{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := db.Create([]models.User{
		{ID: "owner-a", Email: "o@test", DisplayName: "O"},
		{ID: "u1", Email: "u1@test", DisplayName: "U1"},
	}).Error; err != nil {
		t.Fatalf("users: %v", err)
	}
	if err := db.Create([]models.Membership{
		{TenantID: "tenant-a", UserID: "owner-a", Role: "owner"},
		{TenantID: "tenant-a", UserID: "u1", Role: "viewer"},
	}).Error; err != nil {
		t.Fatalf("memberships: %v", err)
	}
	if err := db.Create(&models.KnowledgeBase{ID: "kb-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB"}).Error; err != nil {
		t.Fatalf("kb: %v", err)
	}
	p := func(s string) *string { return &s }
	if err := db.Create([]models.Folder{
		{ID: "fld-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "RootGrant", Path: "/fld-1/", Depth: 1},
		{ID: "fld-2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ParentID: p("fld-1"), Name: "Child", Path: "/fld-1/fld-2/", Depth: 2},
	}).Error; err != nil {
		t.Fatalf("folders: %v", err)
	}
	if err := db.Create(&models.FolderACLEntry{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-1", UserID: "u1", Role: "viewer",
	}).Error; err != nil {
		t.Fatalf("acl: %v", err)
	}
	service, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	ctx := context.Background()
	u1 := Principal{TenantID: "tenant-a", SubjectID: "u1", CredentialType: "session"}

	allowed, err := service.AuthorizeResource(ctx, u1, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-2", FolderScoped: true}, "read")
	if err != nil || !allowed {
		t.Fatalf("initially inherited fld-2 read = %v, %v", allowed, err)
	}

	// Moving fld-2 out of fld-1 to root + BumpRevision drops inherited permission immediately.
	if err := db.Model(&models.Folder{}).Where("id = ?", "fld-2").Updates(map[string]any{"parent_id": nil, "path": "/fld-2/", "depth": 1}).Error; err != nil {
		t.Fatalf("move folder: %v", err)
	}
	if err := service.BumpRevision(ctx, "tenant-a"); err != nil {
		t.Fatalf("bump revision: %v", err)
	}
	allowed, err = service.AuthorizeResource(ctx, u1, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-2", FolderScoped: true}, "read")
	if err != nil || allowed {
		t.Fatalf("moved folder must lose inherited access, got %v, %v", allowed, err)
	}

	// Removing tenant member removes folder ACL entries and drops scope immediately.
	if err := service.RemoveTenantMember(ctx, Principal{TenantID: "tenant-a", SubjectID: "owner-a"}, "u1"); err != nil {
		t.Fatalf("remove tenant member: %v", err)
	}
	var count int64
	if err := db.Model(&models.FolderACLEntry{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", "u1").Count(&count).Error; err != nil {
		t.Fatalf("count remaining acl: %v", err)
	}
	if count != 0 {
		t.Fatalf("folder ACL entries for removed tenant member = %d, want 0", count)
	}
}
