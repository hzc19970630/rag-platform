package authz

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestSourceItemACLFailClosedDepartmentTreeGroupAndNonBypass(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Membership{}, &models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.Department{}, &models.DepartmentMember{},
		&models.SCIMGroup{}, &models.SCIMGroupMember{},
		&models.Document{}, &models.DocumentVersion{}, &models.Chunk{}, &models.DocumentSourceACL{},
		&models.AuthorizationRevision{}, &models.AuditLog{},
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
	must(&models.Membership{TenantID: "t1", UserID: "u-kb-viewer", Role: "viewer", CreatedAt: now, UpdatedAt: now})
	must(&models.Membership{TenantID: "t1", UserID: "u-child-dept", Role: "member", CreatedAt: now, UpdatedAt: now})
	must(&models.Membership{TenantID: "t1", UserID: "u-scim", Role: "member", CreatedAt: now, UpdatedAt: now})
	must(&models.Membership{TenantID: "t1", UserID: "u-outsider", Role: "member", CreatedAt: now, UpdatedAt: now})

	must(&models.KnowledgeBase{ID: "kb1", TenantID: "t1", OwnerID: "u-owner", Name: "OA KB", ACLVersion: 1, CreatedAt: now, UpdatedAt: now})
	must(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb1", UserID: "u-kb-viewer", Role: "viewer", CreatedAt: now, UpdatedAt: now})

	parentID := "dept-root"
	must(&models.Department{ID: "dept-root", TenantID: "t1", Name: "Risk", Path: "/dept-root/", Depth: 1, ExternalGroupKey: "oa:risk", CreatedAt: now, UpdatedAt: now})
	must(&models.Department{ID: "dept-sub", TenantID: "t1", ParentID: &parentID, Name: "Credit Risk", Path: "/dept-root/dept-sub/", Depth: 2, CreatedAt: now, UpdatedAt: now})
	must(&models.DepartmentMember{TenantID: "t1", DepartmentID: "dept-sub", UserID: "u-child-dept", Source: "manual", CreatedAt: now})

	must(&models.SCIMGroup{ID: "scg-audit", TenantID: "t1", ExternalID: "ext-audit", DisplayName: "Audit", CreatedAt: now, UpdatedAt: now})
	must(&models.SCIMGroupMember{TenantID: "t1", GroupID: "scg-audit", UserID: "u-scim", CreatedAt: now})

	// 4 documents:
	// - doc-manual: regular manual upload (source_acl_enforced=false)
	// - doc-risk: synced with dept-root grant
	// - doc-audit: synced with scg-audit grant
	// - doc-unmapped: synced with source_acl_enforced=true and 0 grants (fail-closed)
	for _, doc := range []models.Document{
		{ID: "doc-manual", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u-owner", Filename: "manual.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "v-manual", SourceACLEnforced: false, CreatedAt: now, UpdatedAt: now},
		{ID: "doc-risk", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u-owner", Filename: "risk.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "v-risk", SourceACLEnforced: true, CreatedAt: now, UpdatedAt: now},
		{ID: "doc-audit", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u-owner", Filename: "audit.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "v-audit", SourceACLEnforced: true, CreatedAt: now, UpdatedAt: now},
		{ID: "doc-unmapped", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u-owner", Filename: "secret.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "v-unmapped", SourceACLEnforced: true, CreatedAt: now, UpdatedAt: now},
	} {
		must(&doc)
		must(&models.DocumentVersion{ID: doc.LatestVersionID, TenantID: "t1", DocumentID: doc.ID, Version: 1, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now})
		must(&models.Chunk{ID: "chk-" + doc.ID, TenantID: "t1", KnowledgeBaseID: "kb1", DocumentVersionID: doc.LatestVersionID, Content: "x", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now})
	}
	must(&models.DocumentSourceACL{TenantID: "t1", KnowledgeBaseID: "kb1", DocumentID: "doc-risk", ConnectorID: "conn1", PrincipalType: "department", PrincipalID: "dept-root", ExternalKey: "oa:risk", CreatedAt: now})
	must(&models.DocumentSourceACL{TenantID: "t1", KnowledgeBaseID: "kb1", DocumentID: "doc-audit", ConnectorID: "conn1", PrincipalType: "group", PrincipalID: "scg-audit", ExternalKey: "ext-audit", CreatedAt: now})

	svc, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()
	allRefs := []ResourceRef{
		{TenantID: "t1", KnowledgeBaseID: "kb1", ResourceType: "document", ResourceID: "doc-manual"},
		{TenantID: "t1", KnowledgeBaseID: "kb1", ResourceType: "document", ResourceID: "doc-risk"},
		{TenantID: "t1", KnowledgeBaseID: "kb1", ResourceType: "document", ResourceID: "doc-audit"},
		{TenantID: "t1", KnowledgeBaseID: "kb1", ResourceType: "document", ResourceID: "doc-unmapped"},
	}

	// 1. Tenant owner bypasses source ACLs for governance.
	ownerScope, err := svc.BuildScope(ctx, Principal{SubjectID: "u-owner", TenantID: "t1"}, QueryTarget{KnowledgeBaseID: "kb1"})
	if err != nil || !ownerScope.BypassSourceACL {
		t.Fatalf("owner scope = (%+v, %v)", ownerScope, err)
	}
	ownerReadable, _ := svc.FilterReadable(ctx, ownerScope, allRefs)
	if len(ownerReadable) != 4 {
		t.Fatalf("owner should read all 4 docs, got %d", len(ownerReadable))
	}

	// 2. Ordinary KB viewer sees manual doc ONLY; CANNOT bypass source_acl_enforced docs.
	viewerScope, err := svc.BuildScope(ctx, Principal{SubjectID: "u-kb-viewer", TenantID: "t1"}, QueryTarget{KnowledgeBaseID: "kb1"})
	if err != nil || !viewerScope.SourceACLRestrictedKBs["kb1"] {
		t.Fatalf("viewer scope = (%+v, %v)", viewerScope, err)
	}
	viewerReadable, _ := svc.FilterReadable(ctx, viewerScope, allRefs)
	if len(viewerReadable) != 1 || viewerReadable[0].ResourceID != "doc-manual" {
		t.Fatalf("KB viewer must ONLY see doc-manual, got %+v", viewerReadable)
	}
	sqlPred, sqlArgs, deny := viewerScope.SingleKBDocumentAccessSQL("d", "kb1")
	if deny || !strings.Contains(sqlPred, "document_source_acls") || len(sqlArgs) == 0 {
		t.Fatalf("unexpected viewer SingleKBDocumentAccessSQL: (%q, %v, %t)", sqlPred, sqlArgs, deny)
	}

	// 3. Child-department user (NOT KB member) discovers kb1 via SourceACLOnlyKBs,
	//    inherits parent dept-root grant on doc-risk, and CANNOT see manual/audit/unmapped docs.
	deptP := Principal{SubjectID: "u-child-dept", TenantID: "t1"}
	deptScope, err := svc.BuildScope(ctx, deptP, QueryTarget{KnowledgeBaseID: "kb1"})
	if err != nil || !deptScope.SourceACLOnlyKBs["kb1"] {
		t.Fatalf("child dept scope = (%+v, %v)", deptScope, err)
	}
	if ok, err := svc.AuthorizeResource(ctx, deptP, ResourceTarget{KnowledgeBaseID: "kb1"}, "read"); err != nil || !ok {
		t.Fatalf("child dept should have KB discovery read, got (%t, %v)", ok, err)
	}
	if ok, err := svc.AuthorizeResource(ctx, deptP, ResourceTarget{KnowledgeBaseID: "kb1"}, "write"); err != nil || ok {
		t.Fatalf("source-ACL-only user must NEVER get KB write, got (%t, %v)", ok, err)
	}
	deptReadable, _ := svc.FilterReadable(ctx, deptScope, allRefs)
	if len(deptReadable) != 1 || deptReadable[0].ResourceID != "doc-risk" {
		t.Fatalf("child dept must ONLY see doc-risk, got %+v", deptReadable)
	}
	// Chunk-level check matches document-level decision.
	chunkAllowed, _ := svc.CanRead(ctx, deptScope, ResourceRef{TenantID: "t1", KnowledgeBaseID: "kb1", ResourceType: "chunk", ResourceID: "chk-doc-risk"})
	chunkDenied, _ := svc.CanRead(ctx, deptScope, ResourceRef{TenantID: "t1", KnowledgeBaseID: "kb1", ResourceType: "chunk", ResourceID: "chk-doc-audit"})
	if !chunkAllowed || chunkDenied {
		t.Fatalf("chunk checks: risk=%t audit=%t", chunkAllowed, chunkDenied)
	}

	// 4. SCIM group user sees ONLY doc-audit.
	scimScope, err := svc.BuildScope(ctx, Principal{SubjectID: "u-scim", TenantID: "t1"}, QueryTarget{KnowledgeBaseID: "kb1"})
	if err != nil {
		t.Fatalf("scim scope: %v", err)
	}
	scimReadable, _ := svc.FilterReadable(ctx, scimScope, allRefs)
	if len(scimReadable) != 1 || scimReadable[0].ResourceID != "doc-audit" {
		t.Fatalf("scim user must ONLY see doc-audit, got %+v", scimReadable)
	}

	// 5. Outsider without any grants cannot access kb1 at all.
	if _, err := svc.BuildScope(ctx, Principal{SubjectID: "u-outsider", TenantID: "t1"}, QueryTarget{KnowledgeBaseID: "kb1"}); err == nil {
		t.Fatal("outsider must be denied kb1")
	}

	// 6. Unresolved/missing document or chunk on a source-ACL-restricted KB
	//    must fail closed even for an ordinary KB viewer.
	missingDocAllowed, _ := svc.CanRead(ctx, viewerScope, ResourceRef{TenantID: "t1", KnowledgeBaseID: "kb1", ResourceType: "document", ResourceID: "doc-missing"})
	missingChunkAllowed, _ := svc.CanRead(ctx, viewerScope, ResourceRef{TenantID: "t1", KnowledgeBaseID: "kb1", ResourceType: "chunk", ResourceID: "chk-missing"})
	if missingDocAllowed || missingChunkAllowed {
		t.Fatalf("unresolved refs on restricted KB must fail closed: doc=%t chunk=%t", missingDocAllowed, missingChunkAllowed)
	}

	// 7. Soft-deleting doc-risk revokes KB discovery for u-child-dept even while
	//    document_source_acls rows remain preserved for potential restore.
	delAt := now
	if err := db.Model(&models.Document{}).Where("id = ?", "doc-risk").Update("deleted_at", &delAt).Error; err != nil {
		t.Fatalf("soft delete doc-risk: %v", err)
	}
	if err := svc.BumpRevision(ctx, "t1"); err != nil {
		t.Fatalf("bump revision: %v", err)
	}
	if _, err := svc.BuildScope(ctx, deptP, QueryTarget{KnowledgeBaseID: "kb1"}); err == nil {
		t.Fatal("child dept must lose KB discovery once its only granted doc is soft-deleted")
	}
	if ok, err := svc.AuthorizeResource(ctx, deptP, ResourceTarget{KnowledgeBaseID: "kb1"}, "read"); err != nil || ok {
		t.Fatalf("child dept KB read policy should be revoked after doc soft-delete, got (%t, %v)", ok, err)
	}
}
