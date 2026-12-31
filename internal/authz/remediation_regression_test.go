package authz

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestFilterReadableMultiKBFolderAndSourceACLAndUnknownResourceType(t *testing.T) {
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
	must(&models.Membership{TenantID: "t1", UserID: "u-multi", Role: "member", CreatedAt: now, UpdatedAt: now})
	must(&models.KnowledgeBase{ID: "kb-src", TenantID: "t1", OwnerID: "u-owner", Name: "Source KB", ACLVersion: 1, CreatedAt: now, UpdatedAt: now})
	must(&models.KnowledgeBase{ID: "kb-fld", TenantID: "t1", OwnerID: "u-owner", Name: "Folder KB", ACLVersion: 1, CreatedAt: now, UpdatedAt: now})
	// u-multi is a member of kb-src (which has source_acl_enforced docs) and has ONLY a folder grant on kb-fld.
	must(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-src", UserID: "u-multi", Role: "viewer", CreatedAt: now, UpdatedAt: now})
	must(&models.Folder{ID: "fld-ok", TenantID: "t1", KnowledgeBaseID: "kb-fld", Name: "Allowed", Path: "/fld-ok/", Depth: 1, CreatedAt: now, UpdatedAt: now})
	must(&models.Folder{ID: "fld-no", TenantID: "t1", KnowledgeBaseID: "kb-fld", Name: "Denied", Path: "/fld-no/", Depth: 1, CreatedAt: now, UpdatedAt: now})
	must(&models.FolderACLEntry{TenantID: "t1", KnowledgeBaseID: "kb-fld", FolderID: "fld-ok", PrincipalType: "user", PrincipalID: "u-multi", UserID: "u-multi", Role: "viewer", CreatedAt: now, UpdatedAt: now})

	docs := []models.Document{
		{ID: "doc-src-ok", TenantID: "t1", KnowledgeBaseID: "kb-src", OwnerID: "u-owner", Filename: "src-ok.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "v-src-ok", SourceACLEnforced: true, CreatedAt: now, UpdatedAt: now},
		{ID: "doc-src-no", TenantID: "t1", KnowledgeBaseID: "kb-src", OwnerID: "u-owner", Filename: "src-no.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "v-src-no", SourceACLEnforced: true, CreatedAt: now, UpdatedAt: now},
		{ID: "doc-fld-ok", TenantID: "t1", KnowledgeBaseID: "kb-fld", OwnerID: "u-owner", FolderID: "fld-ok", Filename: "fld-ok.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "v-fld-ok", SourceACLEnforced: false, CreatedAt: now, UpdatedAt: now},
		{ID: "doc-fld-no", TenantID: "t1", KnowledgeBaseID: "kb-fld", OwnerID: "u-owner", FolderID: "fld-no", Filename: "fld-no.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "v-fld-no", SourceACLEnforced: false, CreatedAt: now, UpdatedAt: now},
	}
	for _, doc := range docs {
		must(&doc)
		must(&models.DocumentVersion{ID: doc.LatestVersionID, TenantID: "t1", DocumentID: doc.ID, Version: 1, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now})
		must(&models.Chunk{ID: "chk-" + doc.ID, TenantID: "t1", KnowledgeBaseID: doc.KnowledgeBaseID, DocumentVersionID: doc.LatestVersionID, Content: "x", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now})
	}
	must(&models.DocumentSourceACL{TenantID: "t1", KnowledgeBaseID: "kb-src", DocumentID: "doc-src-ok", ConnectorID: "c1", PrincipalType: "user", PrincipalID: "u-multi", CreatedAt: now})

	svc, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()
	scope, err := svc.BuildScope(ctx, Principal{SubjectID: "u-multi", TenantID: "t1", CredentialType: "session"}, QueryTarget{})
	if err != nil {
		t.Fatalf("BuildScope: %v", err)
	}
	if !scope.IsKBNarrowed("kb-src") || !scope.IsKBNarrowed("kb-fld") || scope.IsKBNarrowed("kb-unrestricted") {
		t.Fatalf("unexpected IsKBNarrowed results: src=%t fld=%t other=%t", scope.IsKBNarrowed("kb-src"), scope.IsKBNarrowed("kb-fld"), scope.IsKBNarrowed("kb-unrestricted"))
	}

	// Single multi-KB batch mixing kb-src (source ACL restricted) and kb-fld (folder-scoped only, empty FolderID on ref),
	// plus an unknown ResourceType on kb-src which MUST fail closed.
	refs := []ResourceRef{
		{TenantID: "t1", KnowledgeBaseID: "kb-src", ResourceType: "chunk", ResourceID: "chk-doc-src-ok"},
		{TenantID: "t1", KnowledgeBaseID: "kb-src", ResourceType: "chunk", ResourceID: "chk-doc-src-no"},
		{TenantID: "t1", KnowledgeBaseID: "kb-src", ResourceType: "entity", ResourceID: "ent-1"},
		{TenantID: "t1", KnowledgeBaseID: "kb-src", ResourceType: "", ResourceID: "raw-1"},
		{TenantID: "t1", KnowledgeBaseID: "kb-fld", ResourceType: "chunk", ResourceID: "chk-doc-fld-ok"},
		{TenantID: "t1", KnowledgeBaseID: "kb-fld", ResourceType: "chunk", ResourceID: "chk-doc-fld-no"},
		{TenantID: "t1", KnowledgeBaseID: "kb-fld", ResourceType: "document", ResourceID: "doc-fld-ok"},
	}
	readable, err := svc.FilterReadable(ctx, scope, refs)
	if err != nil {
		t.Fatalf("FilterReadable: %v", err)
	}
	gotIDs := make([]string, 0, len(readable))
	for _, r := range readable {
		gotIDs = append(gotIDs, r.ResourceID)
	}
	wantIDs := []string{"chk-doc-src-ok", "chk-doc-fld-ok", "doc-fld-ok"}
	if strings.Join(gotIDs, ",") != strings.Join(wantIDs, ",") {
		t.Fatalf("multi-KB FilterReadable = %v, want %v", gotIDs, wantIDs)
	}
}

func TestAPIKeyEmptyCapabilitiesDeniedFailClosed(t *testing.T) {
	service, _ := setupFolderACLDB(t)
	ctx := context.Background()

	// 1. Viewer with write-only API key: intersection with viewer role capabilities is empty!
	writeOnlyViewerKey := Principal{
		TenantID:       "tenant-a",
		SubjectID:      "kb-viewer-a",
		CredentialType: "api_key",
		CredentialID:   "key-write-only",
		Capabilities:   []string{"knowledge_base:write"},
	}
	scope, err := service.BuildScope(ctx, writeOnlyViewerKey, QueryTarget{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("BuildScope: %v", err)
	}
	if scope.CredentialType != "api_key" || len(scope.Capabilities) != 0 {
		t.Fatalf("expected api_key scope with empty intersected capabilities, got %+v", scope)
	}
	readable, err := service.FilterReadable(ctx, scope, []ResourceRef{
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ResourceType: "document", ResourceID: "doc-root"},
	})
	if err != nil {
		t.Fatalf("FilterReadable: %v", err)
	}
	if len(readable) != 0 {
		t.Fatalf("API key with empty intersected capabilities must be denied read, got %+v", readable)
	}

	// 2. API key with completely empty capabilities must be denied Authorize and receive no WritableFolderIDs.
	emptyKey := Principal{
		TenantID:       "tenant-a",
		SubjectID:      "folder-editor-a",
		CredentialType: "api_key",
		CredentialID:   "key-empty",
		Capabilities:   nil,
	}
	allowed, err := service.AuthorizeResource(ctx, emptyKey, ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-1", FolderScoped: true}, "read")
	if err != nil || allowed {
		t.Fatalf("empty-capability API key AuthorizeResource(read) = (%v, %v), want (false, nil)", allowed, err)
	}
	emptyScope, err := service.BuildScope(ctx, emptyKey, QueryTarget{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("emptyKey BuildScope: %v", err)
	}
	if len(emptyScope.WritableFolderIDs) != 0 {
		t.Fatalf("empty-capability API key must not get WritableFolderIDs, got %+v", emptyScope.WritableFolderIDs)
	}
	if ok, err := service.CanRead(ctx, emptyScope, ResourceRef{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-1", ResourceType: "document", ResourceID: "doc-f1"}); err != nil || ok {
		t.Fatalf("empty-capability API key CanRead = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestMembershipPrivilegeEscalationAPIKeysAtomicLastOwnerAndFullCleanup(t *testing.T) {
	service, db := newAuthzFixture(t)
	if err := db.AutoMigrate(&models.APIKey{}, &models.SCIMGroup{}, &models.SCIMGroupMember{}, &models.DocumentSourceACL{}, &models.DepartmentMember{}); err != nil {
		t.Fatalf("automigrate extra tables: %v", err)
	}
	ctx := context.Background()
	owner := Principal{TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "session"}
	admin := Principal{TenantID: "tenant-a", SubjectID: "admin-a", CredentialType: "session"}

	// Promote new-a to second owner so last-owner check wouldn't mask privilege escalation!
	if _, err := service.AddTenantMember(ctx, owner, "new-a", "owner"); err != nil {
		t.Fatalf("AddTenantMember second owner: %v", err)
	}

	// Admin MUST NOT be able to demote or remove an existing owner (even when 2 owners exist),
	// including via AddTenantMember upsert (MUST-FIX #1).
	if _, err := service.AddTenantMember(ctx, admin, "owner-a", "viewer"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("admin AddTenantMember overwriting owner = %v, want ErrForbidden", err)
	}
	if err := service.UpdateTenantMember(ctx, admin, "owner-a", "member"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("admin demoting owner = %v, want ErrForbidden", err)
	}
	if err := service.RemoveTenantMember(ctx, admin, "owner-a"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("admin removing owner = %v, want ErrForbidden", err)
	}

	// KB-scoped API key (even owned by owner with manage_members) MUST be rejected on tenant-wide members & audit.
	kbScopedKey := Principal{
		TenantID:               "tenant-a",
		SubjectID:              "owner-a",
		CredentialType:         "api_key",
		CredentialID:           "key-kb-scoped",
		Capabilities:           []string{"knowledge_base:read", "knowledge_base:manage_members"},
		APIKeyKnowledgeBaseIDs: []string{"kb-a"},
	}
	if _, err := service.ListTenantMembers(ctx, kbScopedKey); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("KB-scoped API key ListTenantMembers = %v, want ErrForbidden", err)
	}
	if _, err := service.AddTenantMember(ctx, kbScopedKey, "new-a", "member"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("KB-scoped API key AddTenantMember = %v, want ErrForbidden", err)
	}
	if err := service.UpdateTenantMember(ctx, kbScopedKey, "viewer-a", "member"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("KB-scoped API key UpdateTenantMember = %v, want ErrForbidden", err)
	}
	if err := service.RemoveTenantMember(ctx, kbScopedKey, "viewer-a"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("KB-scoped API key RemoveTenantMember = %v, want ErrForbidden", err)
	}
	if _, err := service.QueryAudit(ctx, kbScopedKey, AuditQuery{}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("KB-scoped API key QueryAudit = %v, want ErrForbidden", err)
	}
	if _, err := service.QueryAuditPage(ctx, kbScopedKey, AuditQuery{}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("KB-scoped API key QueryAuditPage = %v, want ErrForbidden", err)
	}

	// Atomic last-owner guard directly on PostgresMembershipStore and via AddTenantMember upsert.
	store := NewPostgresMembershipStore(db)
	if err := store.Remove(ctx, "tenant-a", "new-a"); err != nil {
		t.Fatalf("remove second owner: %v", err)
	}
	if _, err := service.AddTenantMember(ctx, owner, "owner-a", "viewer"); err == nil || !strings.Contains(err.Error(), "last tenant owner") {
		t.Fatalf("AddTenantMember demoting last owner = %v, want last-owner error", err)
	}
	if err := store.Save(ctx, models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "viewer"}); err == nil || !strings.Contains(err.Error(), "last tenant owner") {
		t.Fatalf("store.Save demoting last owner = %v, want last-owner error", err)
	}
	if err := store.UpdateRole(ctx, "tenant-a", "owner-a", "admin", true); err == nil || !strings.Contains(err.Error(), "last tenant owner") {
		t.Fatalf("store.UpdateRole last owner = %v, want last-owner error", err)
	}
	if err := store.Remove(ctx, "tenant-a", "owner-a"); err == nil || !strings.Contains(err.Error(), "last tenant owner") {
		t.Fatalf("store.Remove last owner = %v, want last-owner error", err)
	}

	// Verify PostgresMembershipStore.Remove revokes APIKey and deletes SCIMGroupMember & DocumentSourceACL.
	now := time.Now().UTC()
	if err := db.Create(&models.APIKey{
		ID: "key-viewer", TenantID: "tenant-a", CreatedBy: "viewer-a", Name: "Viewer Key",
		KeyPrefix: "rk_v1", KeyHash: "hash", Capabilities: `["knowledge_base:read"]`, KnowledgeBaseIDs: `[]`,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed viewer api key: %v", err)
	}
	if err := db.Create(&models.SCIMGroupMember{TenantID: "tenant-a", GroupID: "scg-1", UserID: "viewer-a", CreatedAt: now}).Error; err != nil {
		t.Fatalf("seed scim group member: %v", err)
	}
	if err := db.Create(&models.DocumentSourceACL{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-1", ConnectorID: "conn-1",
		PrincipalType: "user", PrincipalID: "viewer-a", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed doc source acl: %v", err)
	}

	if err := service.RemoveTenantMember(ctx, owner, "viewer-a"); err != nil {
		t.Fatalf("RemoveTenantMember viewer-a: %v", err)
	}
	var keyRow models.APIKey
	if err := db.First(&keyRow, "id = ?", "key-viewer").Error; err != nil || keyRow.RevokedAt == nil {
		t.Fatalf("expected viewer api key revoked on removal, got %+v err=%v", keyRow, err)
	}
	var scimCount, srcACLCount int64
	db.Model(&models.SCIMGroupMember{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", "viewer-a").Count(&scimCount)
	db.Model(&models.DocumentSourceACL{}).Where("tenant_id = ? AND principal_id = ?", "tenant-a", "viewer-a").Count(&srcACLCount)
	if scimCount != 0 || srcACLCount != 0 {
		t.Fatalf("expected scim_group_members and document_source_acls cleaned on member removal, got scim=%d srcACL=%d", scimCount, srcACLCount)
	}
}

func TestCasbinSubjectRoleNamespaceIsolationAndSourceACLPolicyFilters(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Membership{}, &models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.Department{}, &models.DepartmentMember{},
		&models.SCIMGroup{}, &models.SCIMGroupMember{},
		&models.Document{}, &models.DocumentSourceACL{},
		&models.AuthorizationRevision{}, &models.AuditLog{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now().UTC()
	// Seed a real owner and three adversarial user IDs colliding with legacy/prefixed role names.
	for _, m := range []models.Membership{
		{TenantID: "t1", UserID: "real-owner", Role: "owner", CreatedAt: now, UpdatedAt: now},
		{TenantID: "t1", UserID: "tenant_owner", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		{TenantID: "t1", UserID: "role:tenant:owner", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		{TenantID: "t1", UserID: "u-active", Role: "member", CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&m).Error; err != nil {
			t.Fatalf("seed membership: %v", err)
		}
	}
	if err := db.Create(&models.KnowledgeBase{ID: "kb1", TenantID: "t1", OwnerID: "real-owner", Name: "KB 1", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed kb: %v", err)
	}
	// Document with source_acl_enforced = FALSE + stale document_source_acls row must NOT grant KB discovery.
	if err := db.Create(&models.Document{
		ID: "doc-unenforced", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "real-owner",
		Filename: "a.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", SourceACLEnforced: false, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed doc-unenforced: %v", err)
	}
	if err := db.Create(&models.Document{
		ID: "doc-enforced", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "real-owner",
		Filename: "b.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", SourceACLEnforced: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed doc-enforced: %v", err)
	}
	// Grant u-active on unenforced doc only, and grant u-former (NOT in memberships!) on enforced doc.
	if err := db.Create(&models.DocumentSourceACL{
		TenantID: "t1", KnowledgeBaseID: "kb1", DocumentID: "doc-unenforced", ConnectorID: "c1",
		PrincipalType: "user", PrincipalID: "u-active", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed unenforced acl: %v", err)
	}
	if err := db.Create(&models.DocumentSourceACL{
		TenantID: "t1", KnowledgeBaseID: "kb1", DocumentID: "doc-enforced", ConnectorID: "c1",
		PrincipalType: "user", PrincipalID: "u-former", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed former-member acl: %v", err)
	}

	svc, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	// Adversarial subject IDs MUST NEVER inherit owner permissions!
	for _, spoofID := range []string{"tenant_owner", "role:tenant:owner", "dept:dept-1"} {
		allowed, err := svc.AuthorizeResource(ctx, Principal{TenantID: "t1", SubjectID: spoofID, CredentialType: "session"}, ResourceTarget{KnowledgeBaseID: "kb1"}, "write")
		if err != nil || allowed {
			t.Fatalf("subject %q must NOT collide with Casbin role, got allowed=%v err=%v", spoofID, allowed, err)
		}
		allowedRead, err := svc.AuthorizeResource(ctx, Principal{TenantID: "t1", SubjectID: spoofID, CredentialType: "session"}, ResourceTarget{KnowledgeBaseID: "kb1"}, "read")
		if err != nil || allowedRead {
			t.Fatalf("subject %q must NOT get read on kb1, got allowed=%v err=%v", spoofID, allowedRead, err)
		}
	}

	// u-active has source ACL ONLY on doc with source_acl_enforced=false -> MUST NOT get KB discovery!
	if ok, err := svc.AuthorizeResource(ctx, Principal{TenantID: "t1", SubjectID: "u-active", CredentialType: "session"}, ResourceTarget{KnowledgeBaseID: "kb1"}, "read"); err != nil || ok {
		t.Fatalf("unenforced doc source ACL must not grant KB read, got (%v, %v)", ok, err)
	}
	if _, err := svc.BuildScope(ctx, Principal{TenantID: "t1", SubjectID: "u-active", CredentialType: "session"}, QueryTarget{KnowledgeBaseID: "kb1"}); err == nil {
		t.Fatal("unenforced doc source ACL must not grant BuildScope KB discovery")
	}

	// u-former is NOT in active memberships -> MUST NOT pass Casbin even with a lingering document_source_acls row!
	if ok, err := svc.AuthorizeResource(ctx, Principal{TenantID: "t1", SubjectID: "u-former", CredentialType: "session"}, ResourceTarget{KnowledgeBaseID: "kb1"}, "read"); err != nil || ok {
		t.Fatalf("inactive/former user must not get KB read from lingering source ACL, got (%v, %v)", ok, err)
	}
}

type countingPolicyStore struct {
	PolicyStore
	loadCalls atomic.Int64
	onLoad    func(tenantID string)
}

func (c *countingPolicyStore) LoadTenantPolicy(ctx context.Context, tenantID string) (TenantPolicyData, error) {
	c.loadCalls.Add(1)
	if c.onLoad != nil {
		c.onLoad(tenantID)
	}
	return c.PolicyStore.LoadTenantPolicy(ctx, tenantID)
}

func TestBuildScopeDoesNotRebuildCasbinAndPerTenantLockDoesNotBlockOtherTenants(t *testing.T) {
	db := openAuthzDB(t)
	seedAuthz(t, db)
	pgStores := NewPostgresStores(db)

	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	wrapped := &countingPolicyStore{
		PolicyStore: pgStores.Policy,
		onLoad: func(tenantID string) {
			if tenantID == "tenant-a" {
				close(enteredA)
				<-releaseA
			}
		},
	}
	pgStores.Policy = wrapped
	svc, err := NewService(pgStores)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	// 1. BuildScope must read revision directly and NEVER call LoadTenantPolicy!
	if _, err := svc.BuildScope(ctx, Principal{TenantID: "tenant-a", SubjectID: "owner-a"}, QueryTarget{KnowledgeBaseID: "kb-a"}); err != nil {
		t.Fatalf("BuildScope: %v", err)
	}
	if got := wrapped.loadCalls.Load(); got != 0 {
		t.Fatalf("BuildScope called LoadTenantPolicy %d times, want 0", got)
	}

	// 2. Per-tenant locking: while tenant-a is stuck inside LoadTenantPolicy, tenant-b Authorize completes immediately!
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = svc.Authorize(ctx, Principal{TenantID: "tenant-a", SubjectID: "owner-a"}, "read", "/knowledge-bases/kb-a")
	}()
	<-enteredA

	doneB := make(chan bool, 1)
	go func() {
		ok, err := svc.Authorize(ctx, Principal{TenantID: "tenant-b", SubjectID: "owner-b"}, "read", "/knowledge-bases/kb-b")
		doneB <- (err == nil && ok)
	}()

	select {
	case ok := <-doneB:
		if !ok {
			t.Fatal("tenant-b Authorize failed while tenant-a was loading")
		}
	case <-time.After(2 * time.Second):
		close(releaseA)
		t.Fatal("tenant-b Authorize was blocked by tenant-a policy rebuild (global lock regression)")
	}
	close(releaseA)
	wg.Wait()
}

func TestTablePresenceCacheOnlyCachesPositiveResults(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	var cache tablePresenceCache
	if cache.hasTable(db, "folders", &models.Folder{}) {
		t.Fatal("expected false before table migration")
	}
	if err := db.AutoMigrate(&models.Folder{}); err != nil {
		t.Fatalf("automigrate folders: %v", err)
	}
	if !cache.hasTable(db, "folders", &models.Folder{}) {
		t.Fatal("expected true immediately after table migration (false must not be cached)")
	}
}

type concurrentInjectAuditStore struct {
	*PostgresAuditStore
	injected atomic.Bool
	db       *gorm.DB
}

func (s *concurrentInjectAuditStore) ListChainedBatch(ctx context.Context, tenantID string, afterSeq int64, limit int) ([]models.AuditLog, error) {
	if s.injected.CompareAndSwap(false, true) {
		// Simulate a concurrent audit write committing AFTER LoadChainHead took its snapshot.
		_ = s.db.Create(&models.AuditLog{
			TenantID: tenantID, ActorID: "u-owner", Action: "write", ResourceType: "document", ResourceID: "concurrent-doc", Allowed: true, Reason: "concurrent",
		}).Error
	}
	return s.PostgresAuditStore.ListChainedBatch(ctx, tenantID, afterSeq, limit)
}

func TestAuditChainConcurrentWriteMissingHeadContiguousPurgeAndCSVInjection(t *testing.T) {
	db, svc := openAuditChainTestDB(t)
	ctx := context.Background()
	owner := Principal{TenantID: "t-a", SubjectID: "u-owner", CredentialType: "session"}

	// Seed 3 chained entries.
	for i := 0; i < 3; i++ {
		if err := db.Create(&models.AuditLog{
			TenantID: "t-a", ActorID: "u-owner", Action: "write", ResourceType: "document", ResourceID: "doc-1", Allowed: true, Reason: "ok",
		}).Error; err != nil {
			t.Fatalf("create audit %d: %v", i, err)
		}
	}

	// 1. Concurrent write during VerifyAuditChain must NOT trigger a false tamper alert.
	injectStore := &concurrentInjectAuditStore{PostgresAuditStore: NewPostgresAuditStore(db), db: db}
	svcInject := &Service{auditStore: injectStore, now: time.Now}
	ver, err := svcInject.VerifyAuditChain(ctx, owner)
	if err != nil {
		t.Fatalf("VerifyAuditChain concurrent: %v", err)
	}
	if !ver.Valid || ver.CheckedCount != 3 || ver.LastSeq != 3 {
		t.Fatalf("concurrent write caused false tamper alert: %+v", ver)
	}

	// 2. Contiguous purge with out-of-order created_at:
	//    Set seq 1 to old, seq 2 to future, seq 3 to old -> purge MUST stop before seq 2 and only delete seq 1!
	cutoff := time.Now().UTC()
	oldTime := cutoff.Add(-48 * time.Hour)
	freshTime := cutoff.Add(24 * time.Hour)
	if err := db.Model(&models.AuditLog{}).Where("tenant_id = ? AND chain_seq = ?", "t-a", 1).Update("created_at", oldTime).Error; err != nil {
		t.Fatalf("backdate seq 1: %v", err)
	}
	if err := db.Model(&models.AuditLog{}).Where("tenant_id = ? AND chain_seq = ?", "t-a", 2).Update("created_at", freshTime).Error; err != nil {
		t.Fatalf("set fresh seq 2: %v", err)
	}
	if err := db.Model(&models.AuditLog{}).Where("tenant_id = ? AND chain_seq = ?", "t-a", 3).Update("created_at", oldTime).Error; err != nil {
		t.Fatalf("backdate seq 3: %v", err)
	}
	// Re-seal hashes? Wait: Purge only inspects created_at, chain_seq, entry_hash; let's verify purge count == 1 and seq 2 & 3 remain!
	purged, err := svc.PurgeAuditLogs(ctx, cutoff, 10)
	if err != nil {
		t.Fatalf("PurgeAuditLogs: %v", err)
	}
	if purged != 1 {
		t.Fatalf("contiguous purge deleted %d rows, want 1 (must stop at non-expired seq 2)", purged)
	}
	var seqs []int64
	db.Model(&models.AuditLog{}).Where("tenant_id = ? AND chain_seq > 0", "t-a").Order("chain_seq ASC").Pluck("chain_seq", &seqs)
	if len(seqs) < 2 || seqs[0] != 2 || seqs[1] != 3 {
		t.Fatalf("expected seq 2 and 3 to remain contiguous, got %v", seqs)
	}
	var head models.AuditChainHead
	if err := db.First(&head, "tenant_id = ?", "t-a").Error; err != nil || head.AnchorSeq != 1 {
		t.Fatalf("expected anchor_seq=1 after contiguous prefix purge, got %+v err=%v", head, err)
	}

	// 3. Corrupted head bounds (last_seq < anchor_seq) MUST fail verification!
	if err := db.Model(&models.AuditChainHead{}).Where("tenant_id = ?", "t-a").
		Updates(map[string]any{"anchor_seq": 5, "last_seq": 2}).Error; err != nil {
		t.Fatalf("corrupt head bounds: %v", err)
	}
	badBounds, err := svc.VerifyAuditChain(ctx, owner)
	if err != nil {
		t.Fatalf("VerifyAuditChain bad bounds: %v", err)
	}
	if badBounds.Valid || badBounds.BrokenReason != "invalid_chain_head_bounds" {
		t.Fatalf("expected invalid_chain_head_bounds failure, got %+v", badBounds)
	}

	// 4. Missing audit_chain_heads when chained rows exist MUST fail verification!
	if err := db.Where("tenant_id = ?", "t-a").Delete(&models.AuditChainHead{}).Error; err != nil {
		t.Fatalf("delete head: %v", err)
	}
	missingHead, err := svc.VerifyAuditChain(ctx, owner)
	if err != nil {
		t.Fatalf("VerifyAuditChain missing head: %v", err)
	}
	if missingHead.Valid || missingHead.BrokenReason != "missing_chain_head" {
		t.Fatalf("expected missing_chain_head failure, got %+v", missingHead)
	}
	// Ensure signer isn't mutated by test helpers.
	_ = persistence.GenesisAuditHash

	// 5. CSV formula injection with leading whitespace/tabs/newlines must be neutralized.
	for _, payload := range []string{" =CMD()", "  +SUM(A1)", "\t-2+3", " \t@HYPERLINK(1)", "\r=1+1", "\nhello", "\n=1+1"} {
		escaped := csvEscape(payload)
		if !strings.HasPrefix(escaped, "'") && !strings.HasPrefix(escaped, `"'`) {
			t.Fatalf("csvEscape(%q) = %q, expected leading quote neutralization", payload, escaped)
		}
	}
	if got := csvEscape("safe value"); got != "safe value" {
		t.Fatalf("csvEscape safe value = %q", got)
	}
}

func TestCasbinAnchoredActionsAndAPIKeyUnknownActionFailClosed(t *testing.T) {
	db := openAuthzDB(t)
	seedAuthz(t, db)
	svc, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()
	owner := Principal{TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "session"}
	apiKey := Principal{
		TenantID:       "tenant-a",
		SubjectID:      "owner-a",
		CredentialType: "api_key",
		Capabilities:   []string{"knowledge_base:read", "knowledge_base:write", "chat"},
	}

	// Unanchored substring actions like read_audit / write_all must NEVER match read|write!
	for _, bogusAct := range []string{"read_audit", "bulk_read", "write_all", "delete_tenant", "manage_members_all", "read\n", " read"} {
		if ok, err := svc.AuthorizeResource(ctx, owner, ResourceTarget{KnowledgeBaseID: "kb-a"}, bogusAct); err != nil || ok {
			t.Fatalf("session AuthorizeResource(%q) = (%v, %v), want (false, nil)", bogusAct, ok, err)
		}
		if ok, err := svc.AuthorizeResource(ctx, apiKey, ResourceTarget{KnowledgeBaseID: "kb-a"}, bogusAct); err != nil || ok {
			t.Fatalf("api_key AuthorizeResource(%q) = (%v, %v), want (false, nil)", bogusAct, ok, err)
		}
	}

	// Legitimate exact actions continue to work.
	if ok, err := svc.AuthorizeResource(ctx, owner, ResourceTarget{KnowledgeBaseID: "kb-a"}, "read"); err != nil || !ok {
		t.Fatalf("owner read = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := svc.AuthorizeResource(ctx, apiKey, ResourceTarget{KnowledgeBaseID: "kb-a"}, "read"); err != nil || !ok {
		t.Fatalf("api_key read = (%v, %v), want (true, nil)", ok, err)
	}
}

type fakePGVerifyRec struct {
	mu           sync.Mutex
	txOpts       []driver.TxOptions
	inTxQueries  []string
	outTxQueries []string
	inTx         bool
}

type fakePGVerifyConnector struct{ rec *fakePGVerifyRec }

func (c *fakePGVerifyConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakePGVerifyConn{rec: c.rec}, nil
}
func (c *fakePGVerifyConnector) Driver() driver.Driver { return &fakePGVerifyDriver{rec: c.rec} }

type fakePGVerifyDriver struct{ rec *fakePGVerifyRec }

func (d *fakePGVerifyDriver) Open(string) (driver.Conn, error) {
	return &fakePGVerifyConn{rec: d.rec}, nil
}

type fakePGVerifyConn struct{ rec *fakePGVerifyRec }

func (c *fakePGVerifyConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *fakePGVerifyConn) Close() error                        { return nil }
func (c *fakePGVerifyConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *fakePGVerifyConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.rec.mu.Lock()
	c.rec.txOpts = append(c.rec.txOpts, opts)
	c.rec.inTx = true
	c.rec.mu.Unlock()
	return &fakePGVerifyTx{rec: c.rec}, nil
}
func (c *fakePGVerifyConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.rec.mu.Lock()
	if c.rec.inTx {
		c.rec.inTxQueries = append(c.rec.inTxQueries, query)
	} else {
		c.rec.outTxQueries = append(c.rec.outTxQueries, query)
	}
	c.rec.mu.Unlock()
	return driver.RowsAffected(1), nil
}
func (c *fakePGVerifyConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.rec.mu.Lock()
	if c.rec.inTx {
		c.rec.inTxQueries = append(c.rec.inTxQueries, query)
	} else {
		c.rec.outTxQueries = append(c.rec.outTxQueries, query)
	}
	c.rec.mu.Unlock()
	if strings.Contains(query, "count(") || strings.Contains(query, "COUNT(") {
		return &fakePGCountRows{cols: []string{"count"}, val: int64(0)}, nil
	}
	return &fakePGEmptyRows{cols: []string{"id"}}, nil
}

type fakePGVerifyTx struct{ rec *fakePGVerifyRec }

func (t *fakePGVerifyTx) Commit() error {
	t.rec.mu.Lock()
	t.rec.inTx = false
	t.rec.mu.Unlock()
	return nil
}
func (t *fakePGVerifyTx) Rollback() error {
	t.rec.mu.Lock()
	t.rec.inTx = false
	t.rec.mu.Unlock()
	return nil
}

type fakePGCountRows struct {
	cols []string
	val  int64
	done bool
}

func (r *fakePGCountRows) Columns() []string { return r.cols }
func (r *fakePGCountRows) Close() error      { return nil }
func (r *fakePGCountRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.val
	return nil
}

type fakePGEmptyRows struct{ cols []string }

func (r *fakePGEmptyRows) Columns() []string         { return r.cols }
func (r *fakePGEmptyRows) Close() error              { return nil }
func (r *fakePGEmptyRows) Next([]driver.Value) error { return io.EOF }

func TestAuditVerifyUsesRepeatableReadOnlySnapshotTxOnPostgres(t *testing.T) {
	rec := &fakePGVerifyRec{}
	sqlDB := sql.OpenDB(&fakePGVerifyConnector{rec: rec})
	defer sqlDB.Close()

	db, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open fake pg: %v", err)
	}
	store := NewPostgresAuditStore(db)

	if err := store.InAuditVerifySnapshot(context.Background(), "t-pg", func(snapCtx context.Context) error {
		if _, _, err := store.LoadChainHead(snapCtx, "t-pg"); err != nil {
			return err
		}
		if _, err := store.CountLegacyAudit(snapCtx, "t-pg"); err != nil {
			return err
		}
		if _, err := store.ListChainedBatch(snapCtx, "t-pg", 0, 500); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("InAuditVerifySnapshot: %v", err)
	}

	if len(rec.txOpts) != 1 {
		t.Fatalf("expected exactly 1 snapshot transaction, got %d (%+v)", len(rec.txOpts), rec.txOpts)
	}
	if rec.txOpts[0].Isolation != driver.IsolationLevel(sql.LevelRepeatableRead) || !rec.txOpts[0].ReadOnly {
		t.Fatalf("expected REPEATABLE READ + ReadOnly tx, got %+v", rec.txOpts[0])
	}
	var sawHead, sawLegacy, sawBatch bool
	for _, q := range rec.inTxQueries {
		if strings.Contains(q, "audit_chain_heads") {
			sawHead = true
		}
		if strings.Contains(q, "chain_seq = 0") {
			sawLegacy = true
		}
		if strings.Contains(q, "chain_seq >") {
			sawBatch = true
		}
	}
	if !sawHead || !sawLegacy || !sawBatch {
		t.Fatalf("expected head, legacy count, and batch reads inside single snapshot tx; inTx=%v outTx=%v", rec.inTxQueries, rec.outTxQueries)
	}
}

func TestExportAuditBatchMultipleTruncationAndAnchorHeadHashMismatch(t *testing.T) {
	db, svc := openAuditChainTestDB(t)
	ctx := context.Background()
	owner := Principal{TenantID: "t-a", SubjectID: "u-owner", CredentialType: "session"}

	// Seed 500 chained audit rows (exact batch size is 500).
	for i := 0; i < 500; i++ {
		if err := db.Create(&models.AuditLog{
			TenantID: "t-a", ActorID: "u-owner", Action: "read", ResourceType: "document", ResourceID: "doc-1", Allowed: true, Reason: "ok",
		}).Error; err != nil {
			t.Fatalf("seed audit row %d: %v", i, err)
		}
	}

	// Exporting with limit=500 when exactly 500 matching rows exist MUST report Truncated=false.
	expExact, err := svc.ExportAudit(ctx, owner, AuditExportQuery{Format: "jsonl", Action: "read", Limit: 500})
	if err != nil {
		t.Fatalf("ExportAudit limit=500 exact: %v", err)
	}
	if expExact.Count != 500 || expExact.Truncated {
		t.Fatalf("ExportAudit(500 of 500) = Count=%d Truncated=%v, want (500, false)", expExact.Count, expExact.Truncated)
	}

	// Add 1 more row (501 total): exporting with limit=500 (exact batch multiple) MUST report Truncated=true!
	if err := db.Create(&models.AuditLog{
		TenantID: "t-a", ActorID: "u-owner", Action: "read", ResourceType: "document", ResourceID: "doc-1", Allowed: true, Reason: "ok",
	}).Error; err != nil {
		t.Fatalf("seed 501st audit row: %v", err)
	}
	expTrunc, err := svc.ExportAudit(ctx, owner, AuditExportQuery{Format: "jsonl", Action: "read", Limit: 500})
	if err != nil {
		t.Fatalf("ExportAudit limit=500: %v", err)
	}
	if expTrunc.Count != 500 || !expTrunc.Truncated {
		t.Fatalf("ExportAudit(500 of 501) = Count=%d Truncated=%v, want (500, true)", expTrunc.Count, expTrunc.Truncated)
	}

	// Exporting with limit=501 when 501 matching rows exist MUST report Truncated=false!
	expFull, err := svc.ExportAudit(ctx, owner, AuditExportQuery{Format: "jsonl", Action: "read", Limit: 501})
	if err != nil {
		t.Fatalf("ExportAudit limit=501: %v", err)
	}
	if expFull.Count != 501 || expFull.Truncated {
		t.Fatalf("ExportAudit(501 of 501) = Count=%d Truncated=%v, want (501, false)", expFull.Count, expFull.Truncated)
	}

	// Verify anchor_head_hash_mismatch detection when all rows are purged (anchor_seq == last_seq > 0)
	// and an attacker tampers with anchor_hash or last_hash in audit_chain_heads.
	if err := db.Where("tenant_id = ?", "t-a").Delete(&models.AuditLog{}).Error; err != nil {
		t.Fatalf("clear audit logs: %v", err)
	}
	if err := db.Model(&models.AuditChainHead{}).Where("tenant_id = ?", "t-a").
		Updates(map[string]any{
			"anchor_seq":  501,
			"last_seq":    501,
			"anchor_hash": strings.Repeat("a", 64),
			"last_hash":   strings.Repeat("b", 64),
		}).Error; err != nil {
		t.Fatalf("tamper head anchor_hash: %v", err)
	}
	ver, err := svc.VerifyAuditChain(ctx, owner)
	if err != nil {
		t.Fatalf("VerifyAuditChain tampered head: %v", err)
	}
	if ver.Valid || ver.BrokenReason != "anchor_head_hash_mismatch" {
		t.Fatalf("expected anchor_head_hash_mismatch, got %+v", ver)
	}
}

func TestMemberAPIKeyRetainsWriteAndMCPWriteCapabilities(t *testing.T) {
	service, _ := setupFolderACLDB(t)
	ctx := context.Background()

	// folder-editor-a has tenant role "member" and folder editor ACL on fld-1.
	memberAPIKey := Principal{
		TenantID:       "tenant-a",
		SubjectID:      "folder-editor-a",
		CredentialType: "api_key",
		CredentialID:   "key-member-editor",
		Capabilities:   []string{"knowledge_base:read", "knowledge_base:write", "mcp:write", "chat"},
	}
	scope, err := service.BuildScope(ctx, memberAPIKey, QueryTarget{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("BuildScope member API key: %v", err)
	}
	for _, want := range []string{"knowledge_base:read", "knowledge_base:write", "mcp:write", "chat"} {
		if !contains(scope.Capabilities, want) {
			t.Fatalf("member API key lost capability %q, got %v", want, scope.Capabilities)
		}
	}
	if contains(scope.Capabilities, "tenant:admin") || contains(scope.Capabilities, "knowledge_base:delete") {
		t.Fatalf("member API key gained unexpected elevated capability: %v", scope.Capabilities)
	}

	// Tenant viewer API key STILL cannot gain knowledge_base:write or mcp:write.
	viewerAPIKey := Principal{
		TenantID:       "tenant-a",
		SubjectID:      "kb-viewer-a",
		CredentialType: "api_key",
		CredentialID:   "key-viewer",
		Capabilities:   []string{"knowledge_base:read", "knowledge_base:write", "mcp:write"},
	}
	viewerScope, err := service.BuildScope(ctx, viewerAPIKey, QueryTarget{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("BuildScope viewer API key: %v", err)
	}
	if contains(viewerScope.Capabilities, "knowledge_base:write") || contains(viewerScope.Capabilities, "mcp:write") {
		t.Fatalf("viewer API key must not retain write capabilities: %v", viewerScope.Capabilities)
	}
}

func TestTenantPolicyCacheBoundedWithOldestAccessEviction(t *testing.T) {
	db := openAuthzDB(t)
	ctx := context.Background()
	for i := 1; i <= 8; i++ {
		tid := fmt.Sprintf("tenant-%d", i)
		uid := fmt.Sprintf("owner-%d", i)
		kbid := fmt.Sprintf("kb-%d", i)
		if err := db.Create(&models.Membership{TenantID: tid, UserID: uid, Role: "owner"}).Error; err != nil {
			t.Fatalf("seed membership %d: %v", i, err)
		}
		if err := db.Create(&models.KnowledgeBase{ID: kbid, TenantID: tid, OwnerID: uid, Name: kbid}).Error; err != nil {
			t.Fatalf("seed kb %d: %v", i, err)
		}
	}

	svc, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.maxCachedTenants = 4

	// Load tenants 1..4 into cache.
	for i := 1; i <= 4; i++ {
		if ok, err := svc.AuthorizeResource(ctx, Principal{TenantID: fmt.Sprintf("tenant-%d", i), SubjectID: fmt.Sprintf("owner-%d", i)}, ResourceTarget{KnowledgeBaseID: fmt.Sprintf("kb-%d", i)}, "read"); err != nil || !ok {
			t.Fatalf("authorize tenant-%d: (%v, %v)", i, ok, err)
		}
	}
	// Touch tenant-1 again so tenant-2 becomes the oldest-accessed entry.
	if ok, err := svc.AuthorizeResource(ctx, Principal{TenantID: "tenant-1", SubjectID: "owner-1"}, ResourceTarget{KnowledgeBaseID: "kb-1"}, "read"); err != nil || !ok {
		t.Fatalf("re-authorize tenant-1: (%v, %v)", ok, err)
	}
	// Load tenant-5: must evict oldest-accessed (tenant-2), keeping tenant-1 cached!
	if ok, err := svc.AuthorizeResource(ctx, Principal{TenantID: "tenant-5", SubjectID: "owner-5"}, ResourceTarget{KnowledgeBaseID: "kb-5"}, "read"); err != nil || !ok {
		t.Fatalf("authorize tenant-5: (%v, %v)", ok, err)
	}

	svc.mu.RLock()
	size := len(svc.tenants)
	_, hasT1 := svc.tenants["tenant-1"]
	_, hasT2 := svc.tenants["tenant-2"]
	_, hasT5 := svc.tenants["tenant-5"]
	svc.mu.RUnlock()
	if size != 4 {
		t.Fatalf("cached tenants size = %d, want 4", size)
	}
	if !hasT1 || hasT2 || !hasT5 {
		t.Fatalf("expected tenant-2 evicted and tenant-1/tenant-5 retained; hasT1=%v hasT2=%v hasT5=%v", hasT1, hasT2, hasT5)
	}

	// Load tenants 6..8 and confirm cache remains strictly bounded at maxCachedTenants.
	for i := 6; i <= 8; i++ {
		if ok, err := svc.AuthorizeResource(ctx, Principal{TenantID: fmt.Sprintf("tenant-%d", i), SubjectID: fmt.Sprintf("owner-%d", i)}, ResourceTarget{KnowledgeBaseID: fmt.Sprintf("kb-%d", i)}, "read"); err != nil || !ok {
			t.Fatalf("authorize tenant-%d: (%v, %v)", i, ok, err)
		}
	}
	svc.mu.RLock()
	finalSize := len(svc.tenants)
	svc.mu.RUnlock()
	if finalSize > 4 {
		t.Fatalf("cached tenants grew to %d, want <= 4", finalSize)
	}
}

type membershipLockOrderRecorder struct {
	mu      sync.Mutex
	events  []string
	lockKey string
}

type membershipOrderConnector struct{ rec *membershipLockOrderRecorder }

func (c *membershipOrderConnector) Connect(context.Context) (driver.Conn, error) {
	return &membershipOrderConn{rec: c.rec}, nil
}
func (c *membershipOrderConnector) Driver() driver.Driver { return &membershipOrderDriver{rec: c.rec} }

type membershipOrderDriver struct{ rec *membershipLockOrderRecorder }

func (d *membershipOrderDriver) Open(string) (driver.Conn, error) {
	return &membershipOrderConn{rec: d.rec}, nil
}

type membershipOrderConn struct{ rec *membershipLockOrderRecorder }

func (*membershipOrderConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (*membershipOrderConn) Close() error                        { return nil }
func (c *membershipOrderConn) Begin() (driver.Tx, error)         { return &membershipOrderTx{}, nil }
func (c *membershipOrderConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &membershipOrderTx{}, nil
}
func (c *membershipOrderConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.rec.mu.Lock()
	defer c.rec.mu.Unlock()
	if strings.Contains(query, "pg_advisory_xact_lock") {
		c.rec.events = append(c.rec.events, "lock")
		if len(args) > 0 {
			if s, ok := args[0].Value.(string); ok {
				c.rec.lockKey = s
			}
		}
	}
	return driver.RowsAffected(1), nil
}
func (c *membershipOrderConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.rec.mu.Lock()
	if strings.Contains(query, "memberships") {
		c.rec.events = append(c.rec.events, "query_memberships")
	}
	c.rec.mu.Unlock()
	return &membershipEmptyRows{}, nil
}

type membershipOrderTx struct{}

func (*membershipOrderTx) Commit() error   { return nil }
func (*membershipOrderTx) Rollback() error { return nil }

type membershipEmptyRows struct{}

func (*membershipEmptyRows) Columns() []string         { return []string{"id"} }
func (*membershipEmptyRows) Close() error              { return nil }
func (*membershipEmptyRows) Next([]driver.Value) error { return io.EOF }

func TestAtomicMembershipMutatorVerifiesActorAndTargetUnderLock(t *testing.T) {
	service, db := newAuthzFixture(t)
	ctx := context.Background()
	store := NewPostgresMembershipStore(db)
	owner := Principal{TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "session"}

	// Promote new-a to second owner so owner count == 2.
	if _, err := service.AddTenantMember(ctx, owner, "new-a", "owner"); err != nil {
		t.Fatalf("promote new-a: %v", err)
	}

	// 1. Direct atomic mutator calls enforce live actor role under lock:
	//    admin-a cannot promote to owner, demote owner, or remove owner.
	if err := store.SaveMemberAsActor(ctx, "admin-a", models.Membership{TenantID: "tenant-a", UserID: "viewer-a", Role: "owner"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("SaveMemberAsActor admin->owner = %v, want ErrForbidden", err)
	}
	if err := store.SaveMemberAsActor(ctx, "admin-a", models.Membership{TenantID: "tenant-a", UserID: "new-a", Role: "member"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("SaveMemberAsActor admin demoting owner = %v, want ErrForbidden", err)
	}
	if err := store.UpdateRoleAsActor(ctx, "admin-a", "tenant-a", "new-a", "member", true); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("UpdateRoleAsActor admin demoting owner = %v, want ErrForbidden", err)
	}
	if err := store.UpdateRoleAsActor(ctx, "admin-a", "tenant-a", "viewer-a", "owner", true); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("UpdateRoleAsActor admin promoting owner = %v, want ErrForbidden", err)
	}
	if err := store.RemoveAsActor(ctx, "admin-a", "tenant-a", "new-a"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("RemoveAsActor admin removing owner = %v, want ErrForbidden", err)
	}

	// 2. Non-admin (demoted/removed actor) cannot perform any mutation under lock.
	for name, err := range map[string]error{
		"save_viewer":    store.SaveMemberAsActor(ctx, "viewer-a", models.Membership{TenantID: "tenant-a", UserID: "viewer-a", Role: "admin"}),
		"update_viewer":  store.UpdateRoleAsActor(ctx, "viewer-a", "tenant-a", "viewer-a", "admin", true),
		"remove_viewer":  store.RemoveAsActor(ctx, "viewer-a", "tenant-a", "viewer-a"),
		"remove_missing": store.RemoveAsActor(ctx, "ghost-user", "tenant-a", "viewer-a"),
	} {
		if !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("%s = %v, want ErrForbidden", name, err)
		}
	}

	// 3. Owner CAN remove second owner, then last-owner guard blocks demoting/removing the sole remaining owner.
	if err := store.RemoveAsActor(ctx, "owner-a", "tenant-a", "new-a"); err != nil {
		t.Fatalf("owner RemoveAsActor second owner: %v", err)
	}
	if err := store.SaveMemberAsActor(ctx, "owner-a", models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "admin"}); !errors.Is(err, errLastOwnerDemote) {
		t.Fatalf("SaveMemberAsActor last owner demote = %v, want errLastOwnerDemote", err)
	}
	if err := store.UpdateRoleAsActor(ctx, "owner-a", "tenant-a", "owner-a", "admin", true); !errors.Is(err, errLastOwnerDemote) {
		t.Fatalf("UpdateRoleAsActor last owner demote = %v, want errLastOwnerDemote", err)
	}
	if err := store.RemoveAsActor(ctx, "owner-a", "tenant-a", "owner-a"); !errors.Is(err, errLastOwnerRemove) {
		t.Fatalf("RemoveAsActor last owner remove = %v, want errLastOwnerRemove", err)
	}

	// 4. Verify on PG dialect that LockResourceXact("membership:<tenantID>") runs BEFORE querying memberships.
	rec := &membershipLockOrderRecorder{}
	sqlDB := sql.OpenDB(&membershipOrderConnector{rec: rec})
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
	pgStore := NewPostgresMembershipStore(pgDB)
	for _, fn := range []func() error{
		func() error {
			return pgStore.SaveMemberAsActor(ctx, "owner-a", models.Membership{TenantID: "tenant-pg", UserID: "u-1", Role: "member"})
		},
		func() error {
			return pgStore.UpdateRoleAsActor(ctx, "owner-a", "tenant-pg", "u-1", "admin", true)
		},
		func() error {
			return pgStore.RemoveAsActor(ctx, "owner-a", "tenant-pg", "u-1")
		},
	} {
		rec.events = nil
		rec.lockKey = ""
		_ = fn() // empty rows returns ErrForbidden for actor lookup; ordering is what we verify.
		if rec.lockKey != "membership:tenant-pg" {
			t.Fatalf("expected lock key membership:tenant-pg, got %q", rec.lockKey)
		}
		if len(rec.events) < 2 || rec.events[0] != "lock" || rec.events[1] != "query_memberships" {
			t.Fatalf("expected advisory lock before membership lookup, got events=%v", rec.events)
		}
	}
}

func TestFilterReadableRejectsCrossKBForgedDocumentAndChunkRefs(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Membership{}, &models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Document{}, &models.DocumentVersion{}, &models.Chunk{},
		&models.DocumentSourceACL{}, &models.AuthorizationRevision{}, &models.AuditLog{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now().UTC()
	for _, doc := range []models.Document{
		{ID: "doc-a", TenantID: "t1", KnowledgeBaseID: "kb-a", OwnerID: "u1", Filename: "a.md", LatestVersionID: "v-a", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "doc-b", TenantID: "t1", KnowledgeBaseID: "kb-b", OwnerID: "u1", Filename: "b.md", LatestVersionID: "v-b", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&doc).Error; err != nil {
			t.Fatalf("seed doc: %v", err)
		}
	}
	for _, ver := range []models.DocumentVersion{
		{ID: "v-a", DocumentID: "doc-a", TenantID: "t1", KnowledgeBaseID: "kb-a", Version: 1, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "v-b", DocumentID: "doc-b", TenantID: "t1", KnowledgeBaseID: "kb-b", Version: 1, Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&ver).Error; err != nil {
			t.Fatalf("seed ver: %v", err)
		}
	}
	for _, ch := range []models.Chunk{
		{ID: "chunk-a", TenantID: "t1", KnowledgeBaseID: "kb-a", DocumentVersionID: "v-a", Ordinal: 0, Content: "a", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
		{ID: "chunk-b", TenantID: "t1", KnowledgeBaseID: "kb-b", DocumentVersionID: "v-b", Ordinal: 0, Content: "b", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&ch).Error; err != nil {
			t.Fatalf("seed chunk: %v", err)
		}
	}

	svc, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	scope := AuthorizationScope{
		TenantID:         "t1",
		SubjectID:        "u1",
		KnowledgeBaseIDs: []string{"kb-a"},
	}
	got, err := svc.FilterReadable(context.Background(), scope, []ResourceRef{
		{TenantID: "t1", KnowledgeBaseID: "kb-a", ResourceType: "document", ResourceID: "doc-a"},
		{TenantID: "t1", KnowledgeBaseID: "kb-a", ResourceType: "document", ResourceID: "doc-b"}, // forged cross-KB document!
		{TenantID: "t1", KnowledgeBaseID: "kb-a", ResourceType: "chunk", ResourceID: "chunk-a"},
		{TenantID: "t1", KnowledgeBaseID: "kb-a", ResourceType: "chunk", ResourceID: "chunk-b"}, // forged cross-KB chunk!
	})
	if err != nil {
		t.Fatalf("FilterReadable: %v", err)
	}
	if len(got) != 2 || got[0].ResourceID != "doc-a" || got[1].ResourceID != "chunk-a" {
		t.Fatalf("FilterReadable must reject cross-KB forged refs: got %+v, want [doc-a, chunk-a]", got)
	}
}
