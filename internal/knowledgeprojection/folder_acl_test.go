package knowledgeprojection

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

type folderRestrictedAuthorizer struct {
	fakeAuthorizer
	folderScopes map[string]authz.FolderAccess
}

func (f folderRestrictedAuthorizer) BuildScope(_ context.Context, principal authz.Principal, target authz.QueryTarget) (authz.AuthorizationScope, error) {
	scope := authz.AuthorizationScope{
		SubjectID:        principal.SubjectID,
		TenantID:         principal.TenantID,
		KnowledgeBaseIDs: []string{target.KnowledgeBaseID},
	}
	if len(f.folderScopes) > 0 {
		scope.FolderScopes = f.folderScopes
	}
	return scope, nil
}

func TestWikiFolderACLFiltersPagesGetAndVersions(t *testing.T) {
	service, db := newWikiSecurityFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := db.Create(&models.Document{
		ID: "d2", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "secret.md",
		MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "dv2", FolderID: "fld-private",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed doc d2: %v", err)
	}
	if err := db.Create(&models.DocumentVersion{
		ID: "dv2", DocumentID: "d2", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1,
		ContentHash: "h2", SizeBytes: 1, SourceObjectKey: "src2", Status: "EVIDENCE_READY",
		ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed ver dv2: %v", err)
	}
	if err := db.Create(&models.Chunk{
		ID: "c2", TenantID: "t1", KnowledgeBaseID: "kb1", DocumentVersionID: "dv2", Ordinal: 0,
		Content: "secret chunk", ContentHash: "ch2", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed chunk c2: %v", err)
	}
	cur1 := "wv1"
	if err := db.Model(&models.WikiPage{}).Where("id = ?", "wp1").Update("current_version_id", &cur1).Error; err != nil {
		t.Fatalf("bind wp1: %v", err)
	}
	if err := db.Model(&models.WikiPageVersion{}).Where("id = ?", "wv1").Update("blocks", "[]").Error; err != nil {
		t.Fatalf("blocks wv1: %v", err)
	}
	cur2 := "wv2"
	if err := db.Create(&models.WikiPage{
		ID: "wp2", TenantID: "t1", KnowledgeBaseID: "kb1", PageType: "document", Slug: "secret",
		Title: "Secret", Status: PageDraft, CurrentVersionID: &cur2, ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed wp2: %v", err)
	}
	if err := db.Create(&models.WikiPageVersion{
		ID: "wv2", WikiPageID: "wp2", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1,
		Content: "secret content", Blocks: "[]", SourceHash: "sh2", ReviewStatus: ReviewPending, ACLVersion: 1, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed wv2: %v", err)
	}
	if err := db.Create(&models.WikiPageSource{
		TenantID: "t1", KnowledgeBaseID: "kb1", WikiPageVersionID: "wv2",
		DocumentID: "d2", DocumentVersionID: "dv2", ChunkID: "c2", SourcePath: "secret.md",
	}).Error; err != nil {
		t.Fatalf("seed source wv2: %v", err)
	}

	service.authz = folderRestrictedAuthorizer{
		fakeAuthorizer: fakeAuthorizer{deniedChunks: map[string]bool{"c2": true}},
		folderScopes:   map[string]authz.FolderAccess{"kb1": {FolderIDs: []string{"fld-public"}}},
	}

	principal := projectPrincipal()
	pages, err := service.ListPages(ctx, principal, "kb1")
	if err != nil {
		t.Fatalf("ListPages: %v", err)
	}
	if len(pages) != 1 || pages[0].Page.ID != "wp1" {
		t.Fatalf("ListPages must hide disallowed-folder wp2, got %+v", pages)
	}
	if _, err := service.GetPage(ctx, principal, "wp1"); err != nil {
		t.Fatalf("GetPage wp1: %v", err)
	}
	if _, err := service.GetPage(ctx, principal, "wp2"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("GetPage wp2 = %v, want ErrForbidden", err)
	}
	if _, err := service.ListVersions(ctx, principal, "wp2"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("ListVersions wp2 = %v, want ErrForbidden", err)
	}
	versions, err := service.ListVersions(ctx, principal, "wp1")
	if err != nil || len(versions) != 1 {
		t.Fatalf("ListVersions wp1 = %+v, %v", versions, err)
	}
}

func TestGetGraphSnapshotEnforcesFolderScopeFiltering(t *testing.T) {
	fixture := newGraphFixture(t)
	// Reviewer holds full KB scope -> sees all 6 entities, 7 relations, 1 alias.
	reviewer := authz.Principal{SubjectID: "reviewer", TenantID: "t1", CredentialType: "session"}
	fullDetail, err := fixture.service.GetGraphSnapshot(context.Background(), reviewer, "gs1")
	if err != nil || len(fullDetail.Entities) != 6 || len(fullDetail.Relations) != 7 || len(fullDetail.Aliases) != 1 {
		t.Fatalf("unrestricted snapshot = %d/%d/%d, err=%v", len(fullDetail.Entities), len(fullDetail.Relations), len(fullDetail.Aliases), err)
	}

	// Folder-restricted reader who cannot read c2/c3 only sees c1 entities/relations (ge-alpha, ge-beta, ge-gamma, ge-delta; never ge-hidden or ge-shared? Wait: ge-shared only appears in e3(c2), e6(c2), e5(c3)!).
	fixture.service.authz = folderRestrictedAuthorizer{
		fakeAuthorizer: fakeAuthorizer{deniedChunks: map[string]bool{"c2": true, "c3": true}},
		folderScopes:   map[string]authz.FolderAccess{"kb1": {FolderIDs: []string{"fld-1"}}},
	}
	restricted, err := fixture.service.GetGraphSnapshot(context.Background(), projectPrincipal(), "gs1")
	if err != nil {
		t.Fatalf("restricted GetGraphSnapshot: %v", err)
	}
	if len(restricted.Relations) != 3 {
		t.Fatalf("expected only c1 relations (e1,e2,e7), got %+v", restricted.Relations)
	}
	entityIDs := map[string]bool{}
	for _, entity := range restricted.Entities {
		entityIDs[entity.ID] = true
	}
	if entityIDs["ge-hidden"] || entityIDs["ge-shared"] {
		t.Fatalf("entities from unreadable folders must be omitted, got %+v", restricted.Entities)
	}
	if len(restricted.Aliases) != 1 || restricted.Aliases[0].EntityID != "ge-alpha" {
		t.Fatalf("visible alias must remain, got %+v", restricted.Aliases)
	}

	// When c1 is also denied, ge-alpha becomes invisible so its alias must also be hidden.
	fixture.service.authz = folderRestrictedAuthorizer{
		fakeAuthorizer: fakeAuthorizer{deniedChunks: map[string]bool{"c1": true, "c2": true, "c3": true}},
		folderScopes:   map[string]authz.FolderAccess{"kb1": {FolderIDs: []string{"fld-other"}}},
	}
	emptyView, err := fixture.service.GetGraphSnapshot(context.Background(), projectPrincipal(), "gs1")
	if err != nil {
		t.Fatalf("all-denied GetGraphSnapshot: %v", err)
	}
	if len(emptyView.Entities) != 0 || len(emptyView.Relations) != 0 || len(emptyView.Aliases) != 0 {
		t.Fatalf("all-denied folder user must receive empty graph view, got %d/%d/%d", len(emptyView.Entities), len(emptyView.Relations), len(emptyView.Aliases))
	}
}
