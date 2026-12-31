package authz

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TestCanReadEnforcesTenantScopeAndCapability(t *testing.T) {
	service := &Service{}
	readScope := AuthorizationScope{
		TenantID:         "tenant-a",
		KnowledgeBaseIDs: []string{"kb-a"},
		Capabilities:     []string{"knowledge_base:read"},
	}
	tests := []struct {
		name  string
		scope AuthorizationScope
		ref   ResourceRef
		want  bool
	}{
		{
			name:  "matching tenant and granted knowledge base",
			scope: readScope,
			ref:   ResourceRef{TenantID: "tenant-a", KnowledgeBaseID: "kb-a"},
			want:  true,
		},
		{
			name:  "cross tenant is denied",
			scope: readScope,
			ref:   ResourceRef{TenantID: "tenant-b", KnowledgeBaseID: "kb-a"},
			want:  false,
		},
		{
			name:  "knowledge base outside the scope is denied",
			scope: readScope,
			ref:   ResourceRef{TenantID: "tenant-a", KnowledgeBaseID: "kb-b"},
			want:  false,
		},
		{
			name: "capability without read is denied",
			scope: AuthorizationScope{
				TenantID:         "tenant-a",
				KnowledgeBaseIDs: []string{"kb-a"},
				Capabilities:     []string{"knowledge_base:write"},
			},
			ref:  ResourceRef{TenantID: "tenant-a", KnowledgeBaseID: "kb-a"},
			want: false,
		},
		{
			name: "empty capabilities allow read",
			scope: AuthorizationScope{
				TenantID:         "tenant-a",
				KnowledgeBaseIDs: []string{"kb-a"},
			},
			ref:  ResourceRef{TenantID: "tenant-a", KnowledgeBaseID: "kb-a"},
			want: true,
		},
		{
			name:  "nil knowledge base list is denied",
			scope: AuthorizationScope{TenantID: "tenant-a"},
			ref:   ResourceRef{TenantID: "tenant-a", KnowledgeBaseID: "kb-a"},
			want:  false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := service.CanRead(context.Background(), test.scope, test.ref)
			if err != nil {
				t.Fatalf("CanRead returned error: %v", err)
			}
			if got != test.want {
				t.Fatalf("CanRead = %v, want %v", got, test.want)
			}
		})
	}
}

func TestFilterReadableKeepsOnlyAuthorizedRefsInOrder(t *testing.T) {
	service := &Service{}
	scope := AuthorizationScope{
		TenantID:         "tenant-a",
		KnowledgeBaseIDs: []string{"kb-a"},
	}
	refs := []ResourceRef{
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ResourceID: "r1"},
		{TenantID: "tenant-b", KnowledgeBaseID: "kb-b", ResourceID: "r2"},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-b", ResourceID: "r3"},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ResourceID: "r4"},
	}
	got, err := service.FilterReadable(context.Background(), scope, refs)
	if err != nil {
		t.Fatalf("FilterReadable returned error: %v", err)
	}
	if len(got) != 2 || got[0].ResourceID != "r1" || got[1].ResourceID != "r4" {
		t.Fatalf("FilterReadable = %+v, want [r1 r4]", got)
	}

	empty, err := service.FilterReadable(context.Background(), scope, nil)
	if err != nil {
		t.Fatalf("FilterReadable(nil) returned error: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("FilterReadable(nil) = %+v, want empty", empty)
	}
}

func TestRedisScopeKeyIsStableAndNamespaced(t *testing.T) {
	key := scopeCacheKey(
		Principal{TenantID: "tenant-a", SubjectID: "owner-a"},
		QueryTarget{KnowledgeBaseID: "kb-a"},
		3,
	)
	first := redisScopeKey(key)
	second := redisScopeKey(key)
	if first != second {
		t.Fatalf("redisScopeKey is not deterministic: %q vs %q", first, second)
	}
	if !strings.HasPrefix(first, "authz:scope:") {
		t.Fatalf("redisScopeKey = %q, want authz:scope: prefix", first)
	}
	if suffix := strings.TrimPrefix(first, "authz:scope:"); len(suffix) != 64 {
		t.Fatalf("redisScopeKey digest length = %d, want 64", len(suffix))
	}
	other := redisScopeKey(key + ":other")
	if other == first {
		t.Fatal("different scope keys must hash differently")
	}
	if strings.Contains(first, "tenant-a") {
		t.Fatal("redis scope key must not leak the raw tenant id")
	}
}

func TestFilterReadablePrefersAuthoritativeDBFolderIDAndFailsClosedOnUnresolvedPlainKB(t *testing.T) {
	db := openAuthzDB(t)
	if err := db.AutoMigrate(
		&models.User{}, &models.Document{}, &models.DocumentVersion{},
		&models.Chunk{}, &models.DocumentSourceACL{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now().UTC()
	must := func(v any) {
		t.Helper()
		if err := db.Create(v).Error; err != nil {
			t.Fatalf("seed %T: %v", v, err)
		}
	}
	must(&models.Membership{TenantID: "t1", UserID: "u-owner", Role: "owner", CreatedAt: now, UpdatedAt: now})
	must(&models.Membership{TenantID: "t1", UserID: "u-folder", Role: "viewer", CreatedAt: now, UpdatedAt: now})
	must(&models.KnowledgeBase{ID: "kb-plain", TenantID: "t1", OwnerID: "u-owner", Name: "Plain KB", ACLVersion: 1, CreatedAt: now, UpdatedAt: now})
	must(&models.Folder{ID: "fld-allowed", TenantID: "t1", KnowledgeBaseID: "kb-plain", Name: "Allowed", Path: "/fld-allowed/", Depth: 1, CreatedAt: now, UpdatedAt: now})
	must(&models.Folder{ID: "fld-secret", TenantID: "t1", KnowledgeBaseID: "kb-plain", Name: "Secret", Path: "/fld-secret/", Depth: 1, CreatedAt: now, UpdatedAt: now})
	must(&models.FolderACLEntry{TenantID: "t1", KnowledgeBaseID: "kb-plain", FolderID: "fld-allowed", UserID: "u-folder", Role: "viewer", CreatedAt: now, UpdatedAt: now})

	deletedAt := now
	docs := []models.Document{
		{ID: "doc-ok", TenantID: "t1", KnowledgeBaseID: "kb-plain", OwnerID: "u-owner", FolderID: "fld-allowed", Filename: "ok.txt", MimeType: "text/plain", Status: "EVIDENCE_READY", LatestVersionID: "v-ok", CreatedAt: now, UpdatedAt: now},
		{ID: "doc-moved", TenantID: "t1", KnowledgeBaseID: "kb-plain", OwnerID: "u-owner", FolderID: "fld-secret", Filename: "moved.txt", MimeType: "text/plain", Status: "EVIDENCE_READY", LatestVersionID: "v-moved", CreatedAt: now, UpdatedAt: now},
		{ID: "doc-root", TenantID: "t1", KnowledgeBaseID: "kb-plain", OwnerID: "u-owner", FolderID: "", Filename: "root.txt", MimeType: "text/plain", Status: "EVIDENCE_READY", LatestVersionID: "v-root", CreatedAt: now, UpdatedAt: now},
		{ID: "doc-deleted", TenantID: "t1", KnowledgeBaseID: "kb-plain", OwnerID: "u-owner", FolderID: "fld-allowed", Filename: "del.txt", MimeType: "text/plain", Status: "DELETED", LatestVersionID: "v-deleted", DeletedAt: &deletedAt, CreatedAt: now, UpdatedAt: now},
		{ID: "doc-superseded", TenantID: "t1", KnowledgeBaseID: "kb-plain", OwnerID: "u-owner", FolderID: "fld-allowed", Filename: "sup.txt", MimeType: "text/plain", Status: "EVIDENCE_READY", LatestVersionID: "v-sup-new", CreatedAt: now, UpdatedAt: now},
	}
	for _, d := range docs {
		q := db.Model(&models.Document{})
		if d.FolderID == "" {
			q = q.Omit("folder_id")
		}
		if err := q.Create(&d).Error; err != nil {
			t.Fatalf("seed doc %s: %v", d.ID, err)
		}
	}
	for _, v := range []models.DocumentVersion{
		{ID: "v-ok", DocumentID: "doc-ok", TenantID: "t1", KnowledgeBaseID: "kb-plain", Version: 1, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "v-moved", DocumentID: "doc-moved", TenantID: "t1", KnowledgeBaseID: "kb-plain", Version: 1, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "v-root", DocumentID: "doc-root", TenantID: "t1", KnowledgeBaseID: "kb-plain", Version: 1, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "v-deleted", DocumentID: "doc-deleted", TenantID: "t1", KnowledgeBaseID: "kb-plain", Version: 1, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "v-sup-old", DocumentID: "doc-superseded", TenantID: "t1", KnowledgeBaseID: "kb-plain", Version: 1, Status: "SUPERSEDED", CreatedAt: now, UpdatedAt: now},
		{ID: "v-sup-new", DocumentID: "doc-superseded", TenantID: "t1", KnowledgeBaseID: "kb-plain", Version: 2, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
	} {
		must(&v)
	}
	for _, c := range []models.Chunk{
		{ID: "chk-ok", DocumentVersionID: "v-ok", TenantID: "t1", KnowledgeBaseID: "kb-plain", Ordinal: 0, Content: "ok", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "chk-moved", DocumentVersionID: "v-moved", TenantID: "t1", KnowledgeBaseID: "kb-plain", Ordinal: 0, Content: "moved", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "chk-root", DocumentVersionID: "v-root", TenantID: "t1", KnowledgeBaseID: "kb-plain", Ordinal: 0, Content: "root", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "chk-deleted", DocumentVersionID: "v-deleted", TenantID: "t1", KnowledgeBaseID: "kb-plain", Ordinal: 0, Content: "del", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "chk-sup-old", DocumentVersionID: "v-sup-old", TenantID: "t1", KnowledgeBaseID: "kb-plain", Ordinal: 0, Content: "old", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "chk-sup-new", DocumentVersionID: "v-sup-new", TenantID: "t1", KnowledgeBaseID: "kb-plain", Ordinal: 0, Content: "new", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
	} {
		must(&c)
	}

	svc, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	// (a) Stale caller-supplied ref.FolderID ("fld-allowed") MUST be overridden by
	//     authoritative DB meta.FolderID ("fld-secret" or "" root) on BOTH plain
	//     folder-restricted KBs and source-ACL-restricted KBs!
	folderScope, err := svc.BuildScope(ctx, Principal{TenantID: "t1", SubjectID: "u-folder", CredentialType: "session"}, QueryTarget{KnowledgeBaseID: "kb-plain"})
	if err != nil {
		t.Fatalf("BuildScope u-folder: %v", err)
	}
	staleFolderRefs := []ResourceRef{
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "document", ResourceID: "doc-ok", FolderID: "fld-allowed"},
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "chunk", ResourceID: "chk-ok", FolderID: "fld-allowed"},
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "document", ResourceID: "doc-moved", FolderID: "fld-allowed"},
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "chunk", ResourceID: "chk-moved", FolderID: "fld-allowed"},
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "document", ResourceID: "doc-root", FolderID: "fld-allowed"},
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "chunk", ResourceID: "chk-root", FolderID: "fld-allowed"},
	}
	gotFolder, err := svc.FilterReadable(ctx, folderScope, staleFolderRefs)
	if err != nil {
		t.Fatalf("FilterReadable stale folder: %v", err)
	}
	if len(gotFolder) != 2 || gotFolder[0].ResourceID != "doc-ok" || gotFolder[1].ResourceID != "chk-ok" {
		t.Fatalf("stale ref.FolderID bypassed DB folder_id: got %+v, want [doc-ok chk-ok]", gotFolder)
	}
	// Same stale ref.FolderID check when KB is also marked SourceACLRestrictedKBs.
	srcRestrictedFolderScope := cloneScope(folderScope)
	srcRestrictedFolderScope.SourceACLRestrictedKBs = map[string]bool{"kb-plain": true}
	gotSrcFolder, err := svc.FilterReadable(ctx, srcRestrictedFolderScope, staleFolderRefs)
	if err != nil {
		t.Fatalf("FilterReadable stale folder on source-ACL KB: %v", err)
	}
	if len(gotSrcFolder) != 2 || gotSrcFolder[0].ResourceID != "doc-ok" || gotSrcFolder[1].ResourceID != "chk-ok" {
		t.Fatalf("stale ref.FolderID bypassed DB folder_id on source-ACL KB: got %+v, want [doc-ok chk-ok]", gotSrcFolder)
	}

	// (b) On a plain (unrestricted) KB with backing store, soft-deleted, superseded,
	//     and forged/nonexistent document/chunk refs MUST fail closed, while valid
	//     active refs and non-document/chunk resource types remain readable.
	ownerScope, err := svc.BuildScope(ctx, Principal{TenantID: "t1", SubjectID: "u-owner", CredentialType: "session"}, QueryTarget{KnowledgeBaseID: "kb-plain"})
	if err != nil {
		t.Fatalf("BuildScope u-owner: %v", err)
	}
	plainRefs := []ResourceRef{
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "document", ResourceID: "doc-ok"},
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "chunk", ResourceID: "chk-sup-new"},
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "document", ResourceID: "doc-deleted"},
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "chunk", ResourceID: "chk-deleted"},
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "chunk", ResourceID: "chk-sup-old"},
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "document", ResourceID: "doc-forged-missing"},
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "chunk", ResourceID: "chk-forged-missing"},
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "knowledge_base", ResourceID: "kb-plain"},
	}
	gotPlain, err := svc.FilterReadable(ctx, ownerScope, plainRefs)
	if err != nil {
		t.Fatalf("FilterReadable plain KB: %v", err)
	}
	if len(gotPlain) != 3 || gotPlain[0].ResourceID != "doc-ok" || gotPlain[1].ResourceID != "chk-sup-new" || gotPlain[2].ResourceID != "kb-plain" {
		t.Fatalf("unresolved/deleted/superseded/forged refs leaked on plain KB: got %+v, want [doc-ok chk-sup-new kb-plain]", gotPlain)
	}

	// (c) Storeless unit-test mock (&Service{}) continues to fall back to ref.FolderID.
	storeless := &Service{}
	gotMock, err := storeless.FilterReadable(ctx, folderScope, []ResourceRef{
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "document", ResourceID: "mock-1", FolderID: "fld-allowed"},
		{TenantID: "t1", KnowledgeBaseID: "kb-plain", ResourceType: "document", ResourceID: "mock-2", FolderID: "fld-secret"},
	})
	if err != nil {
		t.Fatalf("storeless FilterReadable: %v", err)
	}
	if len(gotMock) != 1 || gotMock[0].ResourceID != "mock-1" {
		t.Fatalf("storeless FilterReadable = %+v, want [mock-1]", gotMock)
	}
}
