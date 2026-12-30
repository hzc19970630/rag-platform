package evidencestore

import (
	"context"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestCurrentPackageMetaSkipsPackageJSONAndFiltersCurrentReady(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&models.Document{}, &models.DocumentVersion{}, &models.EvidencePackage{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	now := time.Now().UTC()
	deleted := now
	docs := []models.Document{
		{ID: "d-ok", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "ok.md", MimeType: "text/markdown", Status: status.EvidenceReady, LatestVersionID: "dv-ok", CreatedAt: now, UpdatedAt: now},
		{ID: "d-del", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "del.md", MimeType: "text/markdown", Status: status.EvidenceReady, LatestVersionID: "dv-del", DeletedAt: &deleted, CreatedAt: now, UpdatedAt: now},
		{ID: "d-t2", TenantID: "t2", KnowledgeBaseID: "kb1", OwnerID: "u2", Filename: "t2.md", MimeType: "text/markdown", Status: status.EvidenceReady, LatestVersionID: "dv-t2", CreatedAt: now, UpdatedAt: now},
	}
	if err := db.Create(&docs).Error; err != nil {
		t.Fatalf("seed docs: %v", err)
	}
	versions := []models.DocumentVersion{
		{ID: "dv-ok", DocumentID: "d-ok", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 2, ContentHash: "h-ok", SourceObjectKey: "k1", Status: status.EvidenceReady, CreatedAt: now, UpdatedAt: now},
		{ID: "dv-old", DocumentID: "d-ok", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1, ContentHash: "h-old", SourceObjectKey: "k0", Status: status.EvidenceReady, CreatedAt: now, UpdatedAt: now},
		{ID: "dv-del", DocumentID: "d-del", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1, ContentHash: "h-del", SourceObjectKey: "k2", Status: status.EvidenceReady, CreatedAt: now, UpdatedAt: now},
		{ID: "dv-t2", DocumentID: "d-t2", TenantID: "t2", KnowledgeBaseID: "kb1", Version: 1, ContentHash: "h-t2", SourceObjectKey: "k3", Status: status.EvidenceReady, CreatedAt: now, UpdatedAt: now},
	}
	if err := db.Create(&versions).Error; err != nil {
		t.Fatalf("seed versions: %v", err)
	}
	// Deliberately store INVALID JSON in package_json for pkg-ok: CurrentPackageMeta
	// must succeed without loading or decoding package_json, whereas CurrentPackages
	// would fail decoding it.
	packages := []models.EvidencePackage{
		{ID: "pkg-ok", TenantID: "t1", KnowledgeBaseID: "kb1", DocumentVersionID: "dv-ok", ContentHash: "hash-ok", Status: status.EvidenceReady, PackageJSON: "{NOT-VALID-JSON", CreatedAt: now, UpdatedAt: now},
		{ID: "pkg-old", TenantID: "t1", KnowledgeBaseID: "kb1", DocumentVersionID: "dv-old", ContentHash: "hash-old", Status: status.EvidenceReady, PackageJSON: "{}", CreatedAt: now, UpdatedAt: now},
		{ID: "pkg-del", TenantID: "t1", KnowledgeBaseID: "kb1", DocumentVersionID: "dv-del", ContentHash: "hash-del", Status: status.EvidenceReady, PackageJSON: "{}", CreatedAt: now, UpdatedAt: now},
		{ID: "pkg-t2", TenantID: "t2", KnowledgeBaseID: "kb1", DocumentVersionID: "dv-t2", ContentHash: "hash-t2", Status: status.EvidenceReady, PackageJSON: "{}", CreatedAt: now, UpdatedAt: now},
	}
	if err := db.Create(&packages).Error; err != nil {
		t.Fatalf("seed packages: %v", err)
	}

	store := New(db)
	metas, err := store.CurrentPackageMeta(context.Background(), "t1", "kb1")
	if err != nil {
		t.Fatalf("CurrentPackageMeta: %v", err)
	}
	if len(metas) != 1 || metas[0].ID != "pkg-ok" || metas[0].ContentHash != "hash-ok" {
		t.Fatalf("unexpected package metas: %+v", metas)
	}
	// Confirm CurrentPackages fails on the invalid JSON, proving CurrentPackageMeta
	// truly avoided decoding package_json.
	if _, err := store.CurrentPackages(context.Background(), "t1", "kb1"); err == nil {
		t.Fatal("expected CurrentPackages to fail on corrupt package_json")
	}
}
