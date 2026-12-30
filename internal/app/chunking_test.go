package app

import (
	"context"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/tenantconfig"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type allowAllTenantConfigAuthz struct{}

func (allowAllTenantConfigAuthz) RequireTenantOperator(context.Context, authz.Principal) error {
	return nil
}

func TestTenantChunkingResolverSelectsStrategy(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.Tenant{}, &models.KnowledgeBase{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Create(&models.Tenant{
		ID: "tenant-1", Name: "T1", ChunkingConfig: `{"size":600,"overlap":60,"min_size":40}`,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	kbs := []models.KnowledgeBase{
		{ID: "kb-default", TenantID: "tenant-1", OwnerID: "owner", Name: "Default", ChunkingConfig: `{}`, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		{ID: "kb-marker", TenantID: "tenant-1", OwnerID: "owner", Name: "Marker", ChunkingConfig: `{"strategy":"marker_aware_window"}`, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		{ID: "kb-token", TenantID: "tenant-1", OwnerID: "owner", Name: "Token", ChunkingConfig: `{"strategy":"token_aware"}`, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		{ID: "kb-hier", TenantID: "tenant-1", OwnerID: "owner", Name: "Hier", ChunkingConfig: `{"strategy":"hierarchical"}`, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		{ID: "kb-invalid", TenantID: "tenant-1", OwnerID: "owner", Name: "Invalid", ChunkingConfig: `{"strategy":"bogus"}`, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
	}
	for _, kb := range kbs {
		if err := db.Create(&kb).Error; err != nil {
			t.Fatalf("seed kb %s: %v", kb.ID, err)
		}
	}

	svc := tenantconfig.NewService(db, allowAllTenantConfigAuthz{}, tenantconfig.Deployment{
		Chunk: tenantconfig.ChunkPolicy{Size: 900, Overlap: 120, MinSize: 50, Markers: []string{"\n\n", "\n"}},
	})
	resolver := TenantChunkingResolver(svc)
	ctx := context.Background()

	// Default and explicit marker_aware_window stay on RuneChunker.
	for _, kbID := range []string{"kb-default", "kb-marker"} {
		chunker, err := resolver.ChunkerFor(ctx, "tenant-1", kbID)
		if err != nil {
			t.Fatalf("ChunkerFor(%s): %v", kbID, err)
		}
		runeChunker, ok := chunker.(ingestion.RuneChunker)
		if !ok {
			t.Fatalf("ChunkerFor(%s) type = %T, want ingestion.RuneChunker", kbID, chunker)
		}
		if runeChunker.Strategy() != ingestion.StrategyMarkerAwareWindow {
			t.Fatalf("ChunkerFor(%s) strategy = %q, want %q", kbID, runeChunker.Strategy(), ingestion.StrategyMarkerAwareWindow)
		}
	}

	// token_aware selects TokenAwareChunker with strategy=token_aware.
	tokenChunker, err := resolver.ChunkerFor(ctx, "tenant-1", "kb-token")
	if err != nil {
		t.Fatalf("ChunkerFor(kb-token): %v", err)
	}
	typedToken, ok := tokenChunker.(ingestion.TokenAwareChunker)
	if !ok {
		t.Fatalf("ChunkerFor(kb-token) type = %T, want ingestion.TokenAwareChunker", tokenChunker)
	}
	if typedToken.Strategy() != ingestion.StrategyTokenAware {
		t.Fatalf("ChunkerFor(kb-token) strategy = %q, want %q", typedToken.Strategy(), ingestion.StrategyTokenAware)
	}

	// hierarchical selects TokenAwareChunker with strategy=hierarchical.
	hierChunker, err := resolver.ChunkerFor(ctx, "tenant-1", "kb-hier")
	if err != nil {
		t.Fatalf("ChunkerFor(kb-hier): %v", err)
	}
	typedHier, ok := hierChunker.(ingestion.TokenAwareChunker)
	if !ok {
		t.Fatalf("ChunkerFor(kb-hier) type = %T, want ingestion.TokenAwareChunker", hierChunker)
	}
	if typedHier.Strategy() != ingestion.StrategyHierarchical {
		t.Fatalf("ChunkerFor(kb-hier) strategy = %q, want %q", typedHier.Strategy(), ingestion.StrategyHierarchical)
	}

	// Invalid strategy propagates validation error.
	if _, err := resolver.ChunkerFor(ctx, "tenant-1", "kb-invalid"); err == nil {
		t.Fatal("expected error for invalid strategy")
	}
}
