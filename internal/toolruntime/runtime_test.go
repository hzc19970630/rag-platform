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
		Filename: "budget.xlsx", MimeType: "text/csv", LatestVersionID: "ver-1", FolderID: fldAllowed,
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
