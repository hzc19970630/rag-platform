package toolruntime

import (
	"context"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/agenttools"
	"github.com/hzc19970630/rag-platform/internal/agenttools/builtin"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestRuntimeEnabledEnforcesFolderScopesForAutoTableQA(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.KnowledgeBase{}, &models.Document{}, &models.TableAsset{}); err != nil {
		t.Fatalf("migrate tables: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Create(&[]models.KnowledgeBase{
		{ID: "kb-auto", TenantID: "t1", OwnerID: "u1", Name: "Auto KB", ACLVersion: 1, TableQAEnabled: "auto", CreatedAt: now, UpdatedAt: now},
		{ID: "kb-on", TenantID: "t1", OwnerID: "u1", Name: "On KB", ACLVersion: 1, TableQAEnabled: "on", CreatedAt: now, UpdatedAt: now},
		{ID: "kb-off", TenantID: "t1", OwnerID: "u1", Name: "Off KB", ACLVersion: 1, TableQAEnabled: "off", CreatedAt: now, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("seed kbs: %v", err)
	}
	fldAllowed := "fld-allowed"
	if err := db.Create(&models.Document{
		ID: "doc-1", TenantID: "t1", KnowledgeBaseID: "kb-auto", OwnerID: "u1",
		Filename: "budget.xlsx", MimeType: "text/csv", Status: status.EvidenceReady, LatestVersionID: "ver-1", FolderID: fldAllowed,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed doc: %v", err)
	}
	if err := db.Create(&models.TableAsset{
		ID: "tbl-1", TenantID: "t1", KnowledgeBaseID: "kb-auto", DocumentID: "doc-1", DocumentVersionID: "ver-1",
		Sheet: "Sheet1", Header: `["a"]`, RowCount: 1, ColumnCount: 1, MaterializeStatus: "READY", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed asset: %v", err)
	}

	reg := agenttools.NewRegistry()
	if err := reg.Register(agenttools.Tool{
		Spec:    builtin.Specs()[0],
		Version: "v1",
		Execute: func(context.Context, agenttools.Call) (agenttools.Result, error) { return agenttools.Result{}, nil },
	}); err != nil {
		t.Fatalf("register tool: %v", err)
	}
	rt := New(db, reg, true)
	ctx := context.Background()

	// Unrestricted scope sees live table asset -> auto enables tools.
	if !rt.Enabled(ctx, authz.AuthorizationScope{TenantID: "t1"}, "kb-auto") {
		t.Fatal("expected unrestricted scope to enable auto tools")
	}
	// Explicit on/off overrides work as expected.
	if !rt.Enabled(ctx, authz.AuthorizationScope{TenantID: "t1"}, "kb-on") {
		t.Fatal("expected table_qa_enabled=on to enable tools")
	}
	if rt.Enabled(ctx, authz.AuthorizationScope{TenantID: "t1"}, "kb-off") {
		t.Fatal("expected table_qa_enabled=off to disable tools")
	}

	// Restricted scope with a different folder cannot see doc-1's table asset.
	otherFolderScope := authz.AuthorizationScope{
		TenantID: "t1",
		FolderScopes: map[string]authz.FolderAccess{
			"kb-auto": {FolderIDs: []string{"fld-other"}},
		},
	}
	if rt.Enabled(ctx, otherFolderScope, "kb-auto") {
		t.Fatal("folder-restricted user without doc-1 folder must not enable auto table tools")
	}

	// Restricted scope with empty FolderIDs fails closed.
	emptyFolderScope := authz.AuthorizationScope{
		TenantID: "t1",
		FolderScopes: map[string]authz.FolderAccess{
			"kb-auto": {},
		},
	}
	if rt.Enabled(ctx, emptyFolderScope, "kb-auto") {
		t.Fatal("empty folder grant must not enable auto table tools")
	}

	// Restricted scope containing doc-1's folder enables auto tools.
	allowedFolderScope := authz.AuthorizationScope{
		TenantID: "t1",
		FolderScopes: map[string]authz.FolderAccess{
			"kb-auto": {FolderIDs: []string{fldAllowed}},
		},
	}
	if !rt.Enabled(ctx, allowedFolderScope, "kb-auto") {
		t.Fatal("folder-restricted user granted doc-1 folder should enable auto table tools")
	}
}

func TestRuntimeEnabledEnforcesSourceACLForAutoTableQA(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.KnowledgeBase{}, &models.Document{}, &models.TableAsset{}, &models.DocumentSourceACL{}); err != nil {
		t.Fatalf("migrate tables: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Create(&models.KnowledgeBase{
		ID: "kb-acl", TenantID: "t1", OwnerID: "u1", Name: "ACL KB", ACLVersion: 1, TableQAEnabled: "auto", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed kb: %v", err)
	}
	if err := db.Create(&models.Document{
		ID: "doc-acl", TenantID: "t1", KnowledgeBaseID: "kb-acl", OwnerID: "u1",
		Filename: "restricted-budget.xlsx", MimeType: "text/csv", Status: status.EvidenceReady, LatestVersionID: "ver-1",
		SourceACLEnforced: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed doc: %v", err)
	}
	if err := db.Create(&models.TableAsset{
		ID: "tbl-acl", TenantID: "t1", KnowledgeBaseID: "kb-acl", DocumentID: "doc-acl", DocumentVersionID: "ver-1",
		Sheet: "Sheet1", Header: `["a"]`, RowCount: 1, ColumnCount: 1, MaterializeStatus: "READY", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed asset: %v", err)
	}
	if err := db.Create(&models.DocumentSourceACL{
		TenantID: "t1", KnowledgeBaseID: "kb-acl", DocumentID: "doc-acl",
		PrincipalType: "user", PrincipalID: "user-allowed", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed source acl: %v", err)
	}

	reg := agenttools.NewRegistry()
	if err := reg.Register(agenttools.Tool{
		Spec:    builtin.Specs()[0],
		Version: "v1",
		Execute: func(context.Context, agenttools.Call) (agenttools.Result, error) { return agenttools.Result{}, nil },
	}); err != nil {
		t.Fatalf("register tool: %v", err)
	}
	rt := New(db, reg, true)
	ctx := context.Background()

	// Source-ACL-restricted user without a grant on doc-acl must NOT enable auto tools.
	deniedScope := authz.AuthorizationScope{
		TenantID:               "t1",
		SubjectID:              "user-denied",
		SourceACLRestrictedKBs: map[string]bool{"kb-acl": true},
	}
	if rt.Enabled(ctx, deniedScope, "kb-acl") {
		t.Fatal("user without source ACL grant must not enable auto table tools")
	}

	// Source-ACL-restricted user WITH a grant on doc-acl enables auto tools.
	allowedScope := authz.AuthorizationScope{
		TenantID:               "t1",
		SubjectID:              "user-allowed",
		SourceACLRestrictedKBs: map[string]bool{"kb-acl": true},
	}
	if !rt.Enabled(ctx, allowedScope, "kb-acl") {
		t.Fatal("user with source ACL grant should enable auto table tools")
	}

	// Admin with BypassSourceACL enables auto tools.
	adminScope := authz.AuthorizationScope{
		TenantID:               "t1",
		SubjectID:              "admin-1",
		BypassSourceACL:        true,
		SourceACLRestrictedKBs: map[string]bool{"kb-acl": true},
	}
	if !rt.Enabled(ctx, adminScope, "kb-acl") {
		t.Fatal("admin with BypassSourceACL should enable auto table tools")
	}
}

func TestRuntimeEnabledIgnoresQuarantinedAndArchivedDocumentTableAssets(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.KnowledgeBase{}, &models.Document{}, &models.TableAsset{}); err != nil {
		t.Fatalf("migrate tables: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Create(&models.KnowledgeBase{
		ID: "kb-q", TenantID: "t1", OwnerID: "u1", Name: "Quarantine KB", ACLVersion: 1, TableQAEnabled: "auto", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed kb: %v", err)
	}
	for _, doc := range []models.Document{
		{ID: "doc-quar", TenantID: "t1", KnowledgeBaseID: "kb-q", OwnerID: "u1", Filename: "q.xlsx", Status: "QUARANTINED", LatestVersionID: "v-quar", CreatedAt: now, UpdatedAt: now},
		{ID: "doc-arch", TenantID: "t1", KnowledgeBaseID: "kb-q", OwnerID: "u1", Filename: "a.xlsx", Status: "ARCHIVED", LatestVersionID: "v-arch", CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&doc).Error; err != nil {
			t.Fatalf("seed doc %s: %v", doc.ID, err)
		}
		if err := db.Create(&models.TableAsset{
			ID: "tbl-" + doc.ID, TenantID: "t1", KnowledgeBaseID: "kb-q", DocumentID: doc.ID, DocumentVersionID: doc.LatestVersionID,
			Sheet: "Sheet1", Header: `["a"]`, RowCount: 1, ColumnCount: 1, MaterializeStatus: "READY", CreatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed asset %s: %v", doc.ID, err)
		}
	}

	reg := agenttools.NewRegistry()
	if err := reg.Register(agenttools.Tool{
		Spec:    builtin.Specs()[0],
		Version: "v1",
		Execute: func(context.Context, agenttools.Call) (agenttools.Result, error) { return agenttools.Result{}, nil },
	}); err != nil {
		t.Fatalf("register tool: %v", err)
	}
	rt := New(db, reg, true)
	if rt.Enabled(context.Background(), authz.AuthorizationScope{TenantID: "t1"}, "kb-q") {
		t.Fatal("quarantined/archived documents must NOT enable auto table tools")
	}
}
