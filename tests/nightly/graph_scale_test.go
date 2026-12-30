//go:build nightly

// Package nightly_test holds scale and load checks that are too slow for every
// pull request. The nightly workflow runs them with -race.
package nightly_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/relationstore"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The relation store loads a snapshot before the bounded BFS runs. A 5k/20k
// snapshot documents the memory/time envelope that D6 (graph paging) must
// improve without regressing m7. When TEST_POSTGRES_URL is set (as in the
// nightly workflow), this test runs against PostgreSQL with full schema
// constraints and tenant scoping; otherwise it falls back to in-memory SQLite.
func TestGraphLoadsLargeSnapshotWithinBudget(t *testing.T) {
	const entityCount = 5000
	const relationCount = 20000

	pgURL := strings.TrimSpace(os.Getenv("TEST_POSTGRES_URL"))
	backend := "sqlite"
	var (
		db  *gorm.DB
		err error
	)
	if pgURL != "" {
		backend = "postgres"
		db, err = gorm.Open(postgres.Open(pgURL), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		if err != nil {
			t.Fatalf("open postgres: %v", err)
		}
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatalf("db handle: %v", err)
		}
		t.Cleanup(func() { _ = sqlDB.Close() })
		sqlDB.SetMaxOpenConns(10)
	} else {
		db, err = gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatalf("db handle: %v", err)
		}
		t.Cleanup(func() { _ = sqlDB.Close() })
		sqlDB.SetMaxOpenConns(1)
		if err := db.AutoMigrate(
			&models.GraphSnapshot{}, &models.GraphEntity{}, &models.GraphEntityAlias{},
			&models.GraphRelation{}, &models.GraphRelationSource{},
		); err != nil {
			t.Fatalf("migrate graph: %v", err)
		}
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	tenantID := "nightly-graph-" + suffix
	userID := "user-graph-" + suffix
	knowledgeBaseID := "kb-graph-" + suffix
	documentID := "doc-graph-" + suffix
	versionID := "ver-graph-" + suffix
	packageID := "pkg-graph-" + suffix
	runID := "run-graph-" + suffix
	snapshotID := "snap-graph-" + suffix
	now := time.Now().UTC()

	entities := make([]models.GraphEntity, 0, entityCount)
	for index := 0; index < entityCount; index++ {
		entities = append(entities, models.GraphEntity{
			ID:              fmt.Sprintf("ge-%s-%05d", suffix, index),
			TenantID:        tenantID,
			KnowledgeBaseID: knowledgeBaseID,
			SnapshotID:      snapshotID,
			CanonicalKey:    fmt.Sprintf("key-%d", index),
			Name:            fmt.Sprintf("Entity %d", index),
			Properties:      "{}",
			ACLVersion:      1,
			Status:          "ACTIVE",
			CreatedAt:       now,
			UpdatedAt:       now,
		})
	}
	relations := make([]models.GraphRelation, 0, relationCount)
	for index := 0; index < relationCount; index++ {
		subjectIndex := index % entityCount
		hop := (index / entityCount) + 1
		objectIndex := (subjectIndex + hop*7) % entityCount
		relations = append(relations, models.GraphRelation{
			ID:              fmt.Sprintf("gr-%s-%05d", suffix, index),
			TenantID:        tenantID,
			KnowledgeBaseID: knowledgeBaseID,
			SnapshotID:      snapshotID,
			SubjectID:       entities[subjectIndex].ID,
			Predicate:       "RELATED_TO",
			ObjectID:        entities[objectIndex].ID,
			Properties:      "{}",
			Confidence:      1,
			ACLVersion:      1,
			Status:          "ACTIVE",
			CreatedAt:       now,
			UpdatedAt:       now,
		})
	}

	snapshot := models.GraphSnapshot{
		ID:              snapshotID,
		TenantID:        tenantID,
		KnowledgeBaseID: knowledgeBaseID,
		ProjectionRunID: runID,
		Version:         1,
		Status:          models.GraphSnapshotActive,
		ACLVersion:      1,
		Stats:           "{}",
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	if pgURL != "" {
		t.Cleanup(func() {
			_ = db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec("SELECT set_config('app.tenant_id', ?, true)", tenantID).Error; err != nil {
					return err
				}
				_ = tx.Exec("DELETE FROM graph_relations WHERE tenant_id = ?", tenantID).Error
				_ = tx.Exec("DELETE FROM graph_entities WHERE tenant_id = ?", tenantID).Error
				_ = tx.Exec("DELETE FROM graph_snapshots WHERE tenant_id = ?", tenantID).Error
				_ = tx.Exec("DELETE FROM projection_runs WHERE tenant_id = ?", tenantID).Error
				_ = tx.Exec("DELETE FROM evidence_packages WHERE tenant_id = ?", tenantID).Error
				_ = tx.Exec("DELETE FROM document_versions WHERE tenant_id = ?", tenantID).Error
				_ = tx.Exec("DELETE FROM documents WHERE tenant_id = ?", tenantID).Error
				_ = tx.Exec("DELETE FROM knowledge_bases WHERE tenant_id = ?", tenantID).Error
				_ = tx.Exec("DELETE FROM users WHERE id = ?", userID).Error
				return tx.Exec("DELETE FROM tenants WHERE id = ?", tenantID).Error
			})
		})
		if err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SELECT set_config('app.tenant_id', ?, true)", tenantID).Error; err != nil {
				return err
			}
			if err := tx.Create(&models.Tenant{
				ID: tenantID, Name: "Nightly Graph", Quota: "{}",
				RetrievalConfig: "{}", ChunkingConfig: "{}", CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				return fmt.Errorf("seed tenant: %w", err)
			}
			if err := tx.Create(&models.User{
				ID: userID, Email: userID + "@example.test", DisplayName: "Nightly Graph",
				CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				return fmt.Errorf("seed user: %w", err)
			}
			if err := tx.Create(&models.KnowledgeBase{
				ID: knowledgeBaseID, TenantID: tenantID, OwnerID: userID, Name: "Nightly Graph KB",
				ChunkingConfig: "{}", ChatFallbackModels: "[]", OCRFallbackModels: "[]",
				RetrievalConfig: "{}", IndexingStrategy: "{}", TableQAEnabled: "auto",
				ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				return fmt.Errorf("seed knowledge base: %w", err)
			}
			if err := tx.Create(&models.Document{
				ID: documentID, TenantID: tenantID, KnowledgeBaseID: knowledgeBaseID, OwnerID: userID,
				Filename: "scale.md", MimeType: "text/markdown", Status: "EVIDENCE_READY",
				LatestVersionID: versionID, CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				return fmt.Errorf("seed document: %w", err)
			}
			if err := tx.Create(&models.DocumentVersion{
				ID: versionID, DocumentID: documentID, TenantID: tenantID, KnowledgeBaseID: knowledgeBaseID,
				Version: 1, ContentHash: "nightly-graph-" + suffix, SizeBytes: 128,
				SourceObjectKey: "nightly/" + versionID + ".md", Status: "EVIDENCE_READY",
				ACLVersion: 1, PageCoverage: "[]", CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				return fmt.Errorf("seed document version: %w", err)
			}
			if err := tx.Create(&models.EvidencePackage{
				ID: packageID, TenantID: tenantID, KnowledgeBaseID: knowledgeBaseID,
				DocumentVersionID: versionID, ContentHash: "nightly-graph-" + suffix,
				ACLVersion: 1, Status: "READY", PackageJSON: "{}",
				CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				return fmt.Errorf("seed evidence package: %w", err)
			}
			if err := tx.Create(&models.ProjectionRun{
				ID: runID, TenantID: tenantID, KnowledgeBaseID: knowledgeBaseID,
				EvidencePackageID: packageID, ProjectionType: "RELATION", Status: "RELATION_READY",
				ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				return fmt.Errorf("seed projection run: %w", err)
			}
			if err := tx.Create(&snapshot).Error; err != nil {
				return fmt.Errorf("seed snapshot: %w", err)
			}
			if err := tx.CreateInBatches(entities, 500).Error; err != nil {
				return fmt.Errorf("seed entities: %w", err)
			}
			if err := tx.CreateInBatches(relations, 500).Error; err != nil {
				return fmt.Errorf("seed relations: %w", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("seed postgres graph data: %v", err)
		}
	} else {
		if err := db.Create(&snapshot).Error; err != nil {
			t.Fatalf("seed snapshot: %v", err)
		}
		if err := db.CreateInBatches(entities, 500).Error; err != nil {
			t.Fatalf("seed entities: %v", err)
		}
		if err := db.CreateInBatches(relations, 500).Error; err != nil {
			t.Fatalf("seed relations: %v", err)
		}
	}

	store := relationstore.New(db)
	ctx := tenantdb.WithTenant(context.Background(), tenantID)
	started := time.Now()
	graph, err := store.Graph(ctx, snapshot.ID)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("load graph (%s): %v", backend, err)
	}
	if len(graph.Entities) != entityCount || len(graph.Relations) != relationCount {
		t.Fatalf("graph size (%s) = %d entities / %d relations", backend, len(graph.Entities), len(graph.Relations))
	}
	if elapsed > 30*time.Second {
		t.Fatalf("graph load (%s) took %s for %d entities / %d relations", backend, elapsed, entityCount, relationCount)
	}
	t.Logf("graph load (%s): %d entities, %d relations in %s", backend, entityCount, relationCount, elapsed)
}
