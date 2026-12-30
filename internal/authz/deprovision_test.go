package authz

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openDeprovisionTestDB(t *testing.T, migrateOptional bool) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql db handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	baseModels := []any{
		&models.Membership{},
		&models.AuthSession{},
	}
	if err := db.AutoMigrate(baseModels...); err != nil {
		t.Fatalf("automigrate base tables: %v", err)
	}
	if migrateOptional {
		optionalModels := []any{
			&models.KnowledgeBase{},
			&models.KnowledgeBaseMember{},
			&models.DepartmentMember{},
			&models.SCIMGroupMember{},
			&models.FolderACLEntry{},
			&models.DocumentSourceACL{},
			&models.APIKey{},
			&models.SCIMUser{},
		}
		if err := db.AutoMigrate(optionalModels...); err != nil {
			t.Fatalf("automigrate optional tables: %v", err)
		}
	}
	return db
}

func TestDeprovisionTenantMemberTxFullCleanupAndTenantIsolation(t *testing.T) {
	db := openDeprovisionTestDB(t, true)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	must := func(v any) {
		t.Helper()
		if err := db.Create(v).Error; err != nil {
			t.Fatalf("seed %T: %v", v, err)
		}
	}

	// Knowledge bases: kb-a1 (KB member + folder ACL), kb-a2 (source ACL), kb-a3 (untouched), kb-b1 (other tenant).
	must(&models.KnowledgeBase{ID: "kb-a1", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB A1", ACLVersion: 1, CreatedAt: now, UpdatedAt: now})
	must(&models.KnowledgeBase{ID: "kb-a2", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB A2", ACLVersion: 3, CreatedAt: now, UpdatedAt: now})
	must(&models.KnowledgeBase{ID: "kb-a3", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB A3", ACLVersion: 5, CreatedAt: now, UpdatedAt: now})
	must(&models.KnowledgeBase{ID: "kb-b1", TenantID: "tenant-b", OwnerID: "owner-b", Name: "KB B1", ACLVersion: 2, CreatedAt: now, UpdatedAt: now})

	// Seed target user ("target") and peer user ("peer") in tenant-a, plus target user in tenant-b.
	for _, m := range []models.Membership{
		{TenantID: "tenant-a", UserID: "target", Role: "member", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", UserID: "peer", Role: "member", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-b", UserID: "target", Role: "admin", CreatedAt: now, UpdatedAt: now},
	} {
		must(&m)
	}
	for _, km := range []models.KnowledgeBaseMember{
		{KnowledgeBaseID: "kb-a1", UserID: "target", Role: "editor", CreatedAt: now, UpdatedAt: now},
		{KnowledgeBaseID: "kb-a1", UserID: "peer", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		{KnowledgeBaseID: "kb-b1", UserID: "target", Role: "editor", CreatedAt: now, UpdatedAt: now},
	} {
		must(&km)
	}
	for _, dm := range []models.DepartmentMember{
		{TenantID: "tenant-a", DepartmentID: "dept-a", UserID: "target", Source: "manual", CreatedAt: now},
		{TenantID: "tenant-a", DepartmentID: "dept-a", UserID: "peer", Source: "manual", CreatedAt: now},
		{TenantID: "tenant-b", DepartmentID: "dept-b", UserID: "target", Source: "manual", CreatedAt: now},
	} {
		must(&dm)
	}
	for _, sm := range []models.SCIMGroupMember{
		{TenantID: "tenant-a", GroupID: "grp-a", UserID: "target", CreatedAt: now},
		{TenantID: "tenant-a", GroupID: "grp-a", UserID: "peer", CreatedAt: now},
		{TenantID: "tenant-b", GroupID: "grp-b", UserID: "target", CreatedAt: now},
	} {
		must(&sm)
	}
	// Include both modern user principal and legacy empty-principal_type FolderACLEntry, plus a group ACL whose principal_id happens not to match user.
	for _, fa := range []models.FolderACLEntry{
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", FolderID: "fld-1", PrincipalType: models.FolderACLPrincipalUser, PrincipalID: "target", UserID: "target", Role: "editor", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", FolderID: "fld-legacy", PrincipalType: "", PrincipalID: "", UserID: "target", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", FolderID: "fld-1", PrincipalType: models.FolderACLPrincipalUser, PrincipalID: "peer", UserID: "peer", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", FolderID: "fld-1", PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: "target", UserID: "", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-b", KnowledgeBaseID: "kb-b1", FolderID: "fld-b", PrincipalType: models.FolderACLPrincipalUser, PrincipalID: "target", UserID: "target", Role: "editor", CreatedAt: now, UpdatedAt: now},
	} {
		must(&fa)
	}
	for _, sa := range []models.DocumentSourceACL{
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a2", DocumentID: "doc-a", ConnectorID: "c1", PrincipalType: models.FolderACLPrincipalUser, PrincipalID: "target", CreatedAt: now},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a2", DocumentID: "doc-a", ConnectorID: "c1", PrincipalType: models.FolderACLPrincipalUser, PrincipalID: "peer", CreatedAt: now},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a2", DocumentID: "doc-a", ConnectorID: "c1", PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: "target", CreatedAt: now},
		{TenantID: "tenant-b", KnowledgeBaseID: "kb-b1", DocumentID: "doc-b", ConnectorID: "c2", PrincipalType: models.FolderACLPrincipalUser, PrincipalID: "target", CreatedAt: now},
	} {
		must(&sa)
	}
	for _, sess := range []models.AuthSession{
		{ID: "sess-a-target", TenantID: "tenant-a", UserID: "target", TokenID: "tok-1", ExpiresAt: now.Add(time.Hour), LastSeenAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: "sess-a-peer", TenantID: "tenant-a", UserID: "peer", TokenID: "tok-2", ExpiresAt: now.Add(time.Hour), LastSeenAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: "sess-b-target", TenantID: "tenant-b", UserID: "target", TokenID: "tok-3", ExpiresAt: now.Add(time.Hour), LastSeenAt: now, CreatedAt: now, UpdatedAt: now},
	} {
		must(&sess)
	}
	for _, key := range []models.APIKey{
		{ID: "key-a-target", TenantID: "tenant-a", CreatedBy: "target", Name: "t-a", KeyPrefix: "rk_a1", KeyHash: "h1", Capabilities: `["chat"]`, KnowledgeBaseIDs: `[]`, CreatedAt: now, UpdatedAt: now},
		{ID: "key-a-peer", TenantID: "tenant-a", CreatedBy: "peer", Name: "p-a", KeyPrefix: "rk_a2", KeyHash: "h2", Capabilities: `["chat"]`, KnowledgeBaseIDs: `[]`, CreatedAt: now, UpdatedAt: now},
		{ID: "key-b-target", TenantID: "tenant-b", CreatedBy: "target", Name: "t-b", KeyPrefix: "rk_b1", KeyHash: "h3", Capabilities: `["chat"]`, KnowledgeBaseIDs: `[]`, CreatedAt: now, UpdatedAt: now},
	} {
		must(&key)
	}
	for _, su := range []models.SCIMUser{
		{TenantID: "tenant-a", UserID: "target", UserName: "target@a.test", Email: "target@a.test", Active: true, CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", UserID: "peer", UserName: "peer@a.test", Email: "peer@a.test", Active: true, CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-b", UserID: "target", UserName: "target@b.test", Email: "target@b.test", Active: true, CreatedAt: now, UpdatedAt: now},
	} {
		must(&su)
	}

	opts := DefaultDeprovisionOptions(now.Add(5 * time.Minute))
	opts.UpdateSCIMUserInactive = true

	var res DeprovisionResult
	if err := tenantdb.InTx(context.Background(), db, "tenant-a", func(tx *gorm.DB) error {
		var err error
		res, err = DeprovisionTenantMemberTx(tx, "tenant-a", "target", opts)
		return err
	}); err != nil {
		t.Fatalf("DeprovisionTenantMemberTx: %v", err)
	}

	if res.MembershipsDeleted != 1 || res.KBMembershipsDeleted != 1 || res.DepartmentMembersDeleted != 1 ||
		res.SCIMGroupMembersDeleted != 1 || res.FolderACLsDeleted != 2 || res.DocumentSourceACLsDeleted != 1 ||
		res.SessionsRevoked != 1 || res.APIKeysRevoked != 1 || res.SCIMUsersDeactivated != 1 {
		t.Fatalf("unexpected DeprovisionResult counts: %+v", res)
	}
	if !reflect.DeepEqual(res.AffectedKnowledgeBaseIDs, []string{"kb-a1", "kb-a2"}) {
		t.Fatalf("AffectedKnowledgeBaseIDs = %v, want [kb-a1 kb-a2]", res.AffectedKnowledgeBaseIDs)
	}

	// Verify KB acl_version bumped ONLY on affected tenant-a KBs.
	checkACLVersion := func(kbID string, want int64) {
		t.Helper()
		var kb models.KnowledgeBase
		if err := db.First(&kb, "id = ?", kbID).Error; err != nil {
			t.Fatalf("load kb %s: %v", kbID, err)
		}
		if kb.ACLVersion != want {
			t.Fatalf("kb %s acl_version = %d, want %d", kbID, kb.ACLVersion, want)
		}
	}
	checkACLVersion("kb-a1", 2)
	checkACLVersion("kb-a2", 4)
	checkACLVersion("kb-a3", 5)
	checkACLVersion("kb-b1", 2)

	// Verify tenant-a peer & tenant-b target are completely intact across all 8 tables!
	count := func(model any, query string, args ...any) int64 {
		t.Helper()
		var n int64
		if err := db.Model(model).Where(query, args...).Count(&n).Error; err != nil {
			t.Fatalf("count %T: %v", model, err)
		}
		return n
	}
	if got := count(&models.Membership{}, "tenant_id = ? AND user_id = ?", "tenant-a", "target"); got != 0 {
		t.Fatalf("tenant-a target membership still present: %d", got)
	}
	if got := count(&models.Membership{}, "tenant_id = ? AND user_id = ?", "tenant-a", "peer"); got != 1 {
		t.Fatalf("tenant-a peer membership damaged: %d", got)
	}
	if got := count(&models.Membership{}, "tenant_id = ? AND user_id = ?", "tenant-b", "target"); got != 1 {
		t.Fatalf("tenant-b target membership damaged: %d", got)
	}
	if got := count(&models.KnowledgeBaseMember{}, "knowledge_base_id = ? AND user_id = ?", "kb-a1", "peer"); got != 1 {
		t.Fatalf("tenant-a peer kb membership damaged: %d", got)
	}
	if got := count(&models.KnowledgeBaseMember{}, "knowledge_base_id = ? AND user_id = ?", "kb-b1", "target"); got != 1 {
		t.Fatalf("tenant-b target kb membership damaged: %d", got)
	}
	if got := count(&models.DepartmentMember{}, "tenant_id = ? AND user_id = ?", "tenant-b", "target"); got != 1 {
		t.Fatalf("tenant-b target department membership damaged: %d", got)
	}
	if got := count(&models.SCIMGroupMember{}, "tenant_id = ? AND user_id = ?", "tenant-b", "target"); got != 1 {
		t.Fatalf("tenant-b target scim group membership damaged: %d", got)
	}
	// Department/group ACLs whose principal_id happens to equal "target" must NOT be deleted as user ACLs.
	if got := count(&models.FolderACLEntry{}, "tenant_id = ? AND principal_type = ? AND principal_id = ?", "tenant-a", models.FolderACLPrincipalDepartment, "target"); got != 1 {
		t.Fatalf("non-user folder ACL deleted: %d", got)
	}
	if got := count(&models.DocumentSourceACL{}, "tenant_id = ? AND principal_type = ? AND principal_id = ?", "tenant-a", models.FolderACLPrincipalGroup, "target"); got != 1 {
		t.Fatalf("non-user source ACL deleted: %d", got)
	}
	if got := count(&models.FolderACLEntry{}, "tenant_id = ? AND user_id = ?", "tenant-b", "target"); got != 1 {
		t.Fatalf("tenant-b target folder ACL damaged: %d", got)
	}
	if got := count(&models.DocumentSourceACL{}, "tenant_id = ? AND principal_id = ?", "tenant-b", "target"); got != 1 {
		t.Fatalf("tenant-b target source ACL damaged: %d", got)
	}
	if got := count(&models.AuthSession{}, "id = ? AND revoked_at IS NOT NULL", "sess-a-target"); got != 1 {
		t.Fatalf("tenant-a target session not revoked")
	}
	if got := count(&models.AuthSession{}, "id IN ? AND revoked_at IS NULL", []string{"sess-a-peer", "sess-b-target"}); got != 2 {
		t.Fatalf("non-target sessions revoked: remaining active = %d", got)
	}
	if got := count(&models.APIKey{}, "id = ? AND revoked_at IS NOT NULL", "key-a-target"); got != 1 {
		t.Fatalf("tenant-a target api key not revoked")
	}
	if got := count(&models.APIKey{}, "id IN ? AND revoked_at IS NULL", []string{"key-a-peer", "key-b-target"}); got != 2 {
		t.Fatalf("non-target api keys revoked: remaining active = %d", got)
	}
	var suA, suB models.SCIMUser
	_ = db.First(&suA, "tenant_id = ? AND user_id = ?", "tenant-a", "target").Error
	_ = db.First(&suB, "tenant_id = ? AND user_id = ?", "tenant-b", "target").Error
	if suA.Active {
		t.Fatal("tenant-a scim_users row should be inactive")
	}
	if !suB.Active {
		t.Fatal("tenant-b scim_users row must remain active")
	}
}

func TestDeprovisionTenantMemberTxOptionsAndPartialSchema(t *testing.T) {
	// Start with minimal schema (no optional tables) to ensure HasTable handles
	// missing tables gracefully AND does not cache false once tables appear later.
	db := openDeprovisionTestDB(t, false)
	now := time.Now().UTC()
	if err := db.Create(&models.Membership{TenantID: "t1", UserID: "u1", Role: "member", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	if err := db.Create(&models.AuthSession{ID: "s1", TenantID: "t1", UserID: "u1", TokenID: "tok1", ExpiresAt: now.Add(time.Hour), LastSeenAt: now, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed session: %v", err)
	}

	// Run with DeleteMembership=false, RevokeSessions=false -> membership & session preserved.
	if err := tenantdb.InTx(context.Background(), db, "t1", func(tx *gorm.DB) error {
		res, err := DeprovisionTenantMemberTx(tx, "t1", "u1", DeprovisionMemberOptions{Now: now})
		if err != nil {
			return err
		}
		if res.MembershipsDeleted != 0 || res.SessionsRevoked != 0 {
			t.Fatalf("expected 0 deletions when flags disabled, got %+v", res)
		}
		return nil
	}); err != nil {
		t.Fatalf("partial schema noop deprovision: %v", err)
	}

	// Now migrate APIKey on the same *sql.DB and ensure positive-only table cache discovers it immediately.
	if err := db.AutoMigrate(&models.APIKey{}); err != nil {
		t.Fatalf("migrate api_keys: %v", err)
	}
	if err := db.Create(&models.APIKey{
		ID: "k1", TenantID: "t1", CreatedBy: "u1", Name: "key", KeyPrefix: "rk_1", KeyHash: "h",
		Capabilities: `["chat"]`, KnowledgeBaseIDs: `[]`, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed api key: %v", err)
	}

	if err := tenantdb.InTx(context.Background(), db, "t1", func(tx *gorm.DB) error {
		res, err := DeprovisionTenantMemberTx(tx, "t1", "u1", DefaultDeprovisionOptions(now))
		if err != nil {
			return err
		}
		if res.MembershipsDeleted != 1 || res.SessionsRevoked != 1 || res.APIKeysRevoked != 1 {
			t.Fatalf("expected membership, session, and newly migrated api key cleaned, got %+v", res)
		}
		return nil
	}); err != nil {
		t.Fatalf("post-migration deprovision: %v", err)
	}

	// Invalid arguments fail closed.
	if _, err := DeprovisionTenantMemberTx(nil, "t1", "u1", DefaultDeprovisionOptions(now)); err == nil {
		t.Fatal("expected error for nil tx")
	}
	if _, err := DeprovisionTenantMemberTx(db, "", "u1", DefaultDeprovisionOptions(now)); err == nil {
		t.Fatal("expected error for empty tenantID")
	}
	if _, err := DeprovisionTenantMemberTx(db, "t1", "", DefaultDeprovisionOptions(now)); err == nil {
		t.Fatal("expected error for empty userID")
	}

	// Verify hasDeprovisionTable caches positive table discovery inside a GORM transaction
	// (where tx.Config.ConnPool is *sql.Tx rather than *sql.DB).
	if err := tenantdb.InTx(context.Background(), db, "t1", func(tx *gorm.DB) error {
		key := deprovisionCacheKey(tx)
		if key == nil {
			t.Fatal("expected non-nil deprovisionCacheKey inside GORM transaction")
		}
		if !hasDeprovisionTable(tx, "memberships", &models.Membership{}) {
			t.Fatal("expected memberships table to be detected inside tx")
		}
		deprovisionTablesMu.RLock()
		_, cached := deprovisionTables[key]["memberships"]
		deprovisionTablesMu.RUnlock()
		if !cached {
			t.Fatal("expected positive HasTable result to be memoized inside GORM transaction")
		}
		return nil
	}); err != nil {
		t.Fatalf("tx cache check: %v", err)
	}
}
