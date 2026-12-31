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

	// Default KB (no explicit strategy) resolves to TokenAwareChunker (token_aware).
	defaultChunker, err := resolver.ChunkerFor(ctx, "tenant-1", "kb-default")
	if err != nil {
		t.Fatalf("ChunkerFor(kb-default): %v", err)
	}
	typedDefault, ok := defaultChunker.(ingestion.TokenAwareChunker)
	if !ok {
		t.Fatalf("ChunkerFor(kb-default) type = %T, want ingestion.TokenAwareChunker", defaultChunker)
	}
	if typedDefault.Strategy() != ingestion.StrategyTokenAware {
		t.Fatalf("ChunkerFor(kb-default) strategy = %q, want %q", typedDefault.Strategy(), ingestion.StrategyTokenAware)
	}

	// Explicit marker_aware_window selects RuneChunker.
	markerChunker, err := resolver.ChunkerFor(ctx, "tenant-1", "kb-marker")
	if err != nil {
		t.Fatalf("ChunkerFor(kb-marker): %v", err)
	}
	runeChunker, ok := markerChunker.(ingestion.RuneChunker)
	if !ok {
		t.Fatalf("ChunkerFor(kb-marker) type = %T, want ingestion.RuneChunker", markerChunker)
	}
	if runeChunker.Strategy() != ingestion.StrategyMarkerAwareWindow {
		t.Fatalf("ChunkerFor(kb-marker) strategy = %q, want %q", runeChunker.Strategy(), ingestion.StrategyMarkerAwareWindow)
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

func TestChunkerForPolicyMapping(t *testing.T) {
	base := tenantconfig.ChunkPolicy{Size: 900, Overlap: 120, MinSize: 50, Markers: []string{"\n\n", "\n"}}
	cases := []struct {
		strategy     string
		wantRune     bool
		wantStrategy string
	}{
		{strategy: "", wantRune: false, wantStrategy: ingestion.StrategyTokenAware},
		{strategy: ingestion.StrategyTokenAware, wantRune: false, wantStrategy: ingestion.StrategyTokenAware},
		{strategy: ingestion.StrategyHierarchical, wantRune: false, wantStrategy: ingestion.StrategyHierarchical},
		{strategy: ingestion.StrategyMarkerAwareWindow, wantRune: true, wantStrategy: ingestion.StrategyMarkerAwareWindow},
		{strategy: "rune", wantRune: true, wantStrategy: ingestion.StrategyMarkerAwareWindow},
	}
	for _, tc := range cases {
		policy := base
		policy.Strategy = tc.strategy
		ch, strat := ChunkerForPolicy(policy)
		if strat != tc.wantStrategy {
			t.Fatalf("ChunkerForPolicy(%q) strategy = %q, want %q", tc.strategy, strat, tc.wantStrategy)
		}
		if tc.wantRune {
			if _, ok := ch.(ingestion.RuneChunker); !ok {
				t.Fatalf("ChunkerForPolicy(%q) type = %T, want RuneChunker", tc.strategy, ch)
			}
		} else {
			if _, ok := ch.(ingestion.TokenAwareChunker); !ok {
				t.Fatalf("ChunkerForPolicy(%q) type = %T, want TokenAwareChunker", tc.strategy, ch)
			}
		}
	}
}
