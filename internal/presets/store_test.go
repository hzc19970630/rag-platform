package presets

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openPresetStore(t *testing.T) (*Resolver, *Catalog) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+filepath.Join(t.TempDir(), "presets.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := db.AutoMigrate(&models.TenantPreset{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	builtin, err := LoadBuiltin()
	if err != nil {
		t.Fatalf("load builtin: %v", err)
	}
	return NewResolver(builtin, NewStore(db)), builtin
}

func TestTenantPresetCloneEditAndBuiltinImmutability(t *testing.T) {
	resolver, builtin := openPresetStore(t)
	ctx := context.Background()
	base, err := builtin.Get("general-enterprise", "1.0.0")
	if err != nil {
		t.Fatalf("builtin: %v", err)
	}
	base.Name = "team-pack"
	base.Version = "1.0.0"
	if _, err := resolver.Create(ctx, "tenant-1", "owner", base); err != nil {
		t.Fatalf("create custom: %v", err)
	}
	if _, err := resolver.Create(ctx, "tenant-1", "owner", base); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("duplicate must fail, got %v", err)
	}
	base.Retrieval["top_k"] = []byte("10")
	if _, err := resolver.Update(ctx, "tenant-1", "team-pack", "1.0.0", base); err != nil {
		t.Fatalf("update custom: %v", err)
	}
	loaded, err := resolver.Get(ctx, "tenant-1", "team-pack", "1.0.0")
	if err != nil || string(loaded.Retrieval["top_k"]) != "10" {
		t.Fatalf("updated pack = %+v, %v", loaded, err)
	}

	builtinManifest, _ := builtin.Get("general-enterprise", "1.0.0")
	if _, err := resolver.Update(ctx, "tenant-1", "general-enterprise", "1.0.0", builtinManifest); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("builtin update must fail, got %v", err)
	}
	if err := resolver.Delete(ctx, "tenant-1", "general-enterprise", "1.0.0"); err == nil || !strings.Contains(err.Error(), "cannot be deleted") {
		t.Fatalf("builtin delete must fail, got %v", err)
	}
	if _, err := resolver.Clone(ctx, "tenant-1", "owner", "general-enterprise", "1.0.0", "cloned-pack", "2.0.0"); err != nil {
		t.Fatalf("clone: %v", err)
	}
	entries, err := resolver.List(ctx, "tenant-1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	sources := map[string]int{}
	for _, entry := range entries {
		sources[entry.Source]++
	}
	if sources[SourceBuiltin] == 0 || sources[SourceTenant] < 2 {
		t.Fatalf("unexpected entries: %+v", entries)
	}
	if source := resolver.Source(ctx, "tenant-1", "cloned-pack", "2.0.0"); source != SourceTenant {
		t.Fatalf("clone source = %q", source)
	}
}

func TestStoreSemverSortingAndLatestResolution(t *testing.T) {
	resolver, builtin := openPresetStore(t)
	ctx := context.Background()
	base, err := builtin.Get("general-enterprise", "1.0.0")
	if err != nil {
		t.Fatalf("builtin: %v", err)
	}
	base.Name = "semver-pack"
	for _, ver := range []string{"1.0.0", "9.0.0", "10.0.0", "2.0.0", "10.10.0", "10.2.0"} {
		manifest := base
		manifest.Version = ver
		if _, err := resolver.Create(ctx, "tenant-1", "owner", manifest); err != nil {
			t.Fatalf("create %s: %v", ver, err)
		}
	}

	// Empty version resolves highest Semver (10.10.0), not lexicographical max ("9.0.0").
	latest, err := resolver.Get(ctx, "tenant-1", "semver-pack", "")
	if err != nil {
		t.Fatalf("get latest: %v", err)
	}
	if latest.Version != "10.10.0" {
		t.Fatalf("latest version = %q, want 10.10.0", latest.Version)
	}

	rows, err := resolver.Store.list(ctx, "tenant-1")
	if err != nil {
		t.Fatalf("store.list: %v", err)
	}
	gotStoreOrder := make([]string, 0, len(rows))
	for _, row := range rows {
		gotStoreOrder = append(gotStoreOrder, row.Version)
	}
	wantOrder := []string{"10.10.0", "10.2.0", "10.0.0", "9.0.0", "2.0.0", "1.0.0"}
	if !reflect.DeepEqual(gotStoreOrder, wantOrder) {
		t.Fatalf("store.list order = %v, want %v", gotStoreOrder, wantOrder)
	}
}

func TestBuiltinPresetNameIsReservedAcrossAllVersions(t *testing.T) {
	resolver, builtin := openPresetStore(t)
	ctx := context.Background()
	shadow, err := builtin.Get("general-enterprise", "1.0.0")
	if err != nil {
		t.Fatalf("builtin: %v", err)
	}
	shadow.Version = "2.0.0"

	if _, err := resolver.Create(ctx, "tenant-1", "owner", shadow); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("creating built-in name with new version must be rejected, got %v", err)
	}
	if _, err := resolver.Clone(ctx, "tenant-1", "owner", "general-enterprise", "1.0.0", "general-enterprise", "2.0.0"); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("cloning onto built-in name with new version must be rejected, got %v", err)
	}
	if _, err := resolver.Update(ctx, "tenant-1", "general-enterprise", "2.0.0", shadow); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("updating built-in name with new version must be rejected, got %v", err)
	}
	if err := resolver.Delete(ctx, "tenant-1", "general-enterprise", "2.0.0"); err == nil || !strings.Contains(err.Error(), "cannot be deleted") {
		t.Fatalf("deleting built-in name with new version must be rejected, got %v", err)
	}

	// Even if a legacy tenant_presets row exists for a built-in name, Resolver must never expose it.
	raw, _ := json.Marshal(shadow)
	now := time.Now()
	if err := resolver.Store.db.Create(&models.TenantPreset{
		ID: "preset-rogue", TenantID: "tenant-1", Name: "general-enterprise", Version: "2.0.0",
		Manifest: string(raw), CreatedBy: "rogue", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed rogue row: %v", err)
	}
	if _, err := resolver.Get(ctx, "tenant-1", "general-enterprise", "2.0.0"); err == nil {
		t.Fatal("rogue tenant preset must not shadow a built-in preset name")
	}
	if src := resolver.Source(ctx, "tenant-1", "general-enterprise", "2.0.0"); src != "" {
		t.Fatalf("rogue built-in version source = %q, want empty", src)
	}
	entries, err := resolver.List(ctx, "tenant-1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, entry := range entries {
		if entry.Manifest.Name == "general-enterprise" && entry.Source != SourceBuiltin {
			t.Fatalf("rogue tenant preset leaked into List: %+v", entry)
		}
	}
}
