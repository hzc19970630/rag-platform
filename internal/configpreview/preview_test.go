package configpreview

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/configschema"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/quality"
	"github.com/hzc19970630/rag-platform/internal/tenantconfig"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type fakeAuthz struct {
	allow bool
}

func (f fakeAuthz) RequireTenantOperator(context.Context, authz.Principal) error {
	if !f.allow {
		return apperror.ErrForbidden
	}
	return nil
}

func (f fakeAuthz) AuthorizeResource(context.Context, authz.Principal, authz.ResourceTarget, string) (bool, error) {
	return f.allow, nil
}

func testDeployment() tenantconfig.Deployment {
	return tenantconfig.Deployment{
		Retrieval: configschema.NewTier(map[string]any{"top_k": 8}, map[string]bool{"top_k": true}),
		Chunking:  configschema.NewTier(map[string]any{"size": 900}, map[string]bool{"size": true}),
		Chunk:     tenantconfig.ChunkPolicy{Size: 900, Overlap: 120, Markers: []string{"\n\n"}},
	}
}

func openPreviewDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, statement := range []string{
		`CREATE TABLE tenants (id TEXT PRIMARY KEY, name TEXT, quota TEXT, ocr_vision_model TEXT NOT NULL DEFAULT '', retrieval_config TEXT, chunking_config TEXT, created_at DATETIME, updated_at DATETIME)`,
		`CREATE TABLE knowledge_bases (id TEXT PRIMARY KEY, tenant_id TEXT, owner_id TEXT, name TEXT, description TEXT, embedding_model TEXT, embedding_dimension INTEGER, chat_model TEXT, chat_model_version TEXT, rerank_model TEXT, rerank_model_version TEXT, chat_fallback_models TEXT NOT NULL DEFAULT '[]', ocr_fallback_models TEXT NOT NULL DEFAULT '[]', acl_version INTEGER, retrieval_config TEXT, indexing_strategy TEXT, table_qa_enabled TEXT NOT NULL DEFAULT 'auto', preset_name TEXT NOT NULL DEFAULT '', preset_version TEXT NOT NULL DEFAULT '', chunking_config TEXT NOT NULL DEFAULT '{}', created_at DATETIME, updated_at DATETIME)`,
		`CREATE TABLE documents (id TEXT PRIMARY KEY, tenant_id TEXT, knowledge_base_id TEXT, deleted_at DATETIME)`,
		`CREATE TABLE chunks (id TEXT PRIMARY KEY, tenant_id TEXT, knowledge_base_id TEXT)`,
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatalf("create table: %v", err)
		}
	}
	if err := db.Create(&models.Tenant{ID: "tenant-1", Name: "one", RetrievalConfig: `{"top_k":8}`, ChunkingConfig: `{}`}).Error; err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if err := db.Create(&models.KnowledgeBase{ID: "kb-1", TenantID: "tenant-1", Name: "one", RetrievalConfig: `{}`, IndexingStrategy: `{}`}).Error; err != nil {
		t.Fatalf("seed kb1: %v", err)
	}
	if err := db.Create(&models.KnowledgeBase{ID: "kb-2", TenantID: "tenant-1", Name: "two", RetrievalConfig: `{"top_k":4}`, IndexingStrategy: `{}`}).Error; err != nil {
		t.Fatalf("seed kb2: %v", err)
	}
	for _, statement := range []string{
		`INSERT INTO documents (id, tenant_id, knowledge_base_id) VALUES ('d1','tenant-1','kb-1'),('d2','tenant-1','kb-1'),('d3','tenant-1','kb-2')`,
		`INSERT INTO chunks (id, tenant_id, knowledge_base_id) VALUES ('c1','tenant-1','kb-1'),('c2','tenant-1','kb-1'),('c3','tenant-1','kb-1'),('c4','tenant-1','kb-2')`,
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatalf("seed counts: %v", err)
		}
	}
	return db
}

func raw(t *testing.T, values map[string]any) map[string]json.RawMessage {
	t.Helper()
	result := map[string]json.RawMessage{}
	for key, value := range values {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("encode %s: %v", key, err)
		}
		result[key] = encoded
	}
	return result
}

func service(t *testing.T, db *gorm.DB, allow bool) *Service {
	t.Helper()
	return NewService(Options{
		DB: db, Authz: fakeAuthz{allow: allow}, Deployment: testDeployment(),
		EmbeddingModel: "embed-a", EmbeddingDimension: 3,
	})
}

func TestTenantRetrievalPreviewRespectsKnowledgeBaseOverrides(t *testing.T) {
	db := openPreviewDB(t)
	preview, err := service(t, db, true).Preview(context.Background(), authz.Principal{TenantID: "tenant-1"}, Input{
		Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"top_k": 6}),
	})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if preview.Impact != ImpactHot || preview.RebuildRequired || preview.RebuildOptional {
		t.Fatalf("preview summary = %+v", preview)
	}
	if len(preview.Changes) != 1 || preview.Changes[0].Key != "top_k" || string(preview.Changes[0].NewValue) != "6" {
		t.Fatalf("changes = %+v", preview.Changes)
	}
	if preview.Affected.KnowledgeBases != 1 || preview.Affected.Documents != 2 || preview.Affected.Chunks != 3 {
		t.Fatalf("affected = %+v", preview.Affected)
	}
	if len(preview.Actions) != 1 || preview.Actions[0] != ActionApplyNow {
		t.Fatalf("actions = %+v", preview.Actions)
	}
}

func TestTenantChunkingPreviewIsOptionalRebuild(t *testing.T) {
	db := openPreviewDB(t)
	preview, err := service(t, db, true).Preview(context.Background(), authz.Principal{TenantID: "tenant-1"}, Input{
		Scope: ScopeTenant, Chunking: raw(t, map[string]any{"size": 512}),
	})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if preview.Impact != ImpactNextIngest || !preview.RebuildOptional || preview.RebuildRequired {
		t.Fatalf("preview summary = %+v", preview)
	}
	if preview.Affected.KnowledgeBases != 2 || preview.Affected.Documents != 3 || preview.Affected.Chunks != 4 {
		t.Fatalf("affected = %+v", preview.Affected)
	}
	if preview.EstimatedDurationTier != "low" || preview.EstimatedCostTier != "low" {
		t.Fatalf("estimate = %s/%s", preview.EstimatedDurationTier, preview.EstimatedCostTier)
	}
}

func TestKnowledgeBasePreviewUsesKnowledgeBaseSource(t *testing.T) {
	db := openPreviewDB(t)
	preview, err := service(t, db, true).Preview(context.Background(), authz.Principal{TenantID: "tenant-1"}, Input{
		Scope: ScopeKnowledgeBase, KnowledgeBaseID: "kb-1", Retrieval: raw(t, map[string]any{"top_k": 4}),
	})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if len(preview.Changes) != 1 || preview.Changes[0].Source != configschema.SourceKnowledgeBase {
		t.Fatalf("changes = %+v", preview.Changes)
	}
	if preview.Affected.KnowledgeBases != 1 || preview.Affected.Documents != 2 || preview.Affected.Chunks != 3 {
		t.Fatalf("affected = %+v", preview.Affected)
	}
}

func TestEmbeddingChangeIsBlocked(t *testing.T) {
	db := openPreviewDB(t)
	dimension := 1024
	preview, err := service(t, db, true).Preview(context.Background(), authz.Principal{TenantID: "tenant-1"}, Input{
		Scope: ScopeKnowledgeBase, KnowledgeBaseID: "kb-1", EmbeddingDimension: &dimension,
	})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if !preview.RebuildRequired || preview.Impact != ImpactRebuild {
		t.Fatalf("summary = %+v", preview)
	}
	if len(preview.Blockers) != 1 || preview.Blockers[0].Code != BlockerEmbeddingContract {
		t.Fatalf("blockers = %+v", preview.Blockers)
	}
	if len(preview.Actions) != 1 || preview.Actions[0] != ActionMigrateEmbedding {
		t.Fatalf("actions = %+v", preview.Actions)
	}
}

func TestPreviewRejectsUnknownKeyAndDeniedWriter(t *testing.T) {
	db := openPreviewDB(t)
	if _, err := service(t, db, true).Preview(context.Background(), authz.Principal{TenantID: "tenant-1"}, Input{
		Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"typo_key": 1}),
	}); err == nil {
		t.Fatal("expected unknown key error")
	}
	if _, err := service(t, db, false).Preview(context.Background(), authz.Principal{TenantID: "tenant-1"}, Input{
		Scope: ScopeKnowledgeBase, KnowledgeBaseID: "kb-1", Retrieval: raw(t, map[string]any{"top_k": 4}),
	}); err != apperror.ErrForbidden {
		t.Fatalf("denied writer error = %v", err)
	}
}

func TestPreviewWithNoChanges(t *testing.T) {
	db := openPreviewDB(t)
	preview, err := service(t, db, true).Preview(context.Background(), authz.Principal{TenantID: "tenant-1"}, Input{
		Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"top_k": 8}),
	})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if preview.Impact != ImpactNone || len(preview.Changes) != 0 || preview.Affected.KnowledgeBases != 0 {
		t.Fatalf("preview = %+v", preview)
	}
}

func TestQualityBlockerRequiresPassedEvalOnlyWhenEnablingRerank(t *testing.T) {
	db := openPreviewDB(t)
	if err := db.AutoMigrate(&models.RetrievalEvalRun{}); err != nil {
		t.Fatalf("migrate retrieval_eval_runs: %v", err)
	}
	svc := service(t, db, true)
	ctx := context.Background()
	principal := authz.Principal{TenantID: "tenant-1"}

	// 1. Enabling rerank (false -> true) with no eval run is blocked.
	preview, err := svc.Preview(ctx, principal, Input{
		Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"top_k": 8, "rerank_enabled": true}),
	})
	if err != nil {
		t.Fatalf("preview enable rerank without eval: %v", err)
	}
	if len(preview.Blockers) != 1 || preview.Blockers[0].Code != "quality_eval_required" {
		t.Fatalf("expected quality_eval_required blocker without eval, got %+v", preview.Blockers)
	}

	// 2. A recent failed or regressed eval run MUST NOT satisfy the gate.
	now := time.Now().UTC()
	for _, row := range []models.RetrievalEvalRun{
		{ID: "eval-failed", TenantID: "tenant-1", Kind: "rerank_compare", Status: "failed", Metrics: `{}`, Report: `{}`, CreatedAt: now},
		{ID: "eval-regressed", TenantID: "tenant-1", Kind: "rerank_compare", Status: "regressed", Metrics: `{}`, Report: `{}`, CreatedAt: now},
		{ID: "eval-stale", TenantID: "tenant-1", Kind: "rerank_compare", Status: "passed", Metrics: `{}`, Report: `{}`, CreatedAt: now.Add(-10 * 24 * time.Hour)},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("seed eval %s: %v", row.ID, err)
		}
	}
	preview, err = svc.Preview(ctx, principal, Input{
		Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"top_k": 8, "rerank_enabled": true}),
	})
	if err != nil {
		t.Fatalf("preview enable rerank with non-passed evals: %v", err)
	}
	if len(preview.Blockers) != 1 || preview.Blockers[0].Code != "quality_eval_required" {
		t.Fatalf("failed/regressed/stale evals must still block, got %+v", preview.Blockers)
	}

	// 3. Disabling rerank (true -> false) MUST NOT be blocked even with zero passed evals.
	if err := db.Model(&models.Tenant{}).Where("id = ?", "tenant-1").
		Update("retrieval_config", `{"top_k":8,"rerank_enabled":true}`).Error; err != nil {
		t.Fatalf("enable rerank on tenant: %v", err)
	}
	preview, err = svc.Preview(ctx, principal, Input{
		Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"top_k": 8, "rerank_enabled": false}),
	})
	if err != nil {
		t.Fatalf("preview disable rerank: %v", err)
	}
	if len(preview.Blockers) != 0 {
		t.Fatalf("disabling rerank must never be blocked, got %+v", preview.Blockers)
	}

	// 4. Enabling rerank with a recent passed eval run clears the blocker.
	if err := db.Model(&models.Tenant{}).Where("id = ?", "tenant-1").
		Update("retrieval_config", `{"top_k":8,"rerank_enabled":false}`).Error; err != nil {
		t.Fatalf("disable rerank on tenant: %v", err)
	}
	if err := db.Create(&models.RetrievalEvalRun{
		ID: "eval-passed", TenantID: "tenant-1", Kind: "rerank_compare", Status: "passed",
		Metrics: `{"recallAtK":0.9}`, Report: `{}`, CreatedAt: now.Add(time.Second),
	}).Error; err != nil {
		t.Fatalf("seed passed eval: %v", err)
	}
	preview, err = svc.Preview(ctx, principal, Input{
		Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"top_k": 8, "rerank_enabled": true}),
	})
	if err != nil {
		t.Fatalf("preview enable rerank with passed eval: %v", err)
	}
	if len(preview.Blockers) != 0 {
		t.Fatalf("recent passed eval must clear blocker, got %+v", preview.Blockers)
	}
}

func TestChunkingPreviewAlignsWithKnowledgeBaseChunkingOverrides(t *testing.T) {
	db := openPreviewDB(t)
	// kb-2 overrides chunking.size=600 (in addition to its retrieval override top_k=4).
	if err := db.Model(&models.KnowledgeBase{}).Where("id = ?", "kb-2").
		Update("chunking_config", `{"size":600}`).Error; err != nil {
		t.Fatalf("seed kb-2 chunking override: %v", err)
	}
	svc := service(t, db, true)
	ctx := context.Background()
	principal := authz.Principal{TenantID: "tenant-1"}

	// Tenant chunking size change affects only kb-1 (kb-2 overrides chunking.size).
	tenantPreview, err := svc.Preview(ctx, principal, Input{
		Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"top_k": 8}), Chunking: raw(t, map[string]any{"size": 512}),
	})
	if err != nil {
		t.Fatalf("tenant chunking preview: %v", err)
	}
	if tenantPreview.Affected.KnowledgeBases != 1 || tenantPreview.Affected.Documents != 2 || tenantPreview.Affected.Chunks != 3 {
		t.Fatalf("tenant chunking affected = %+v, want only kb-1 (1/2/3)", tenantPreview.Affected)
	}

	// KB chunking preview is supported and does not falsely report retrieval changes.
	kbChunkingPreview, err := svc.Preview(ctx, principal, Input{
		Scope: ScopeKnowledgeBase, KnowledgeBaseID: "kb-2", Chunking: raw(t, map[string]any{"size": 450}),
	})
	if err != nil {
		t.Fatalf("kb chunking preview: %v", err)
	}
	if kbChunkingPreview.Impact != ImpactNextIngest || !kbChunkingPreview.RebuildOptional || kbChunkingPreview.RebuildRequired {
		t.Fatalf("kb chunking summary = %+v", kbChunkingPreview)
	}
	if len(kbChunkingPreview.Changes) != 1 || kbChunkingPreview.Changes[0].Domain != configschema.DomainChunking ||
		kbChunkingPreview.Changes[0].Key != "size" || string(kbChunkingPreview.Changes[0].OldValue) != "600" ||
		string(kbChunkingPreview.Changes[0].NewValue) != "450" || kbChunkingPreview.Changes[0].Source != configschema.SourceKnowledgeBase {
		t.Fatalf("kb chunking changes = %+v", kbChunkingPreview.Changes)
	}
	if kbChunkingPreview.Affected.KnowledgeBases != 1 || kbChunkingPreview.Affected.Documents != 1 || kbChunkingPreview.Affected.Chunks != 1 {
		t.Fatalf("kb chunking affected = %+v", kbChunkingPreview.Affected)
	}

	// Retrieval-only KB preview on kb-2 must NOT falsely report clearing kb-2's chunking_config.
	kbRetrievalPreview, err := svc.Preview(ctx, principal, Input{
		Scope: ScopeKnowledgeBase, KnowledgeBaseID: "kb-2", Retrieval: raw(t, map[string]any{"top_k": 5}),
	})
	if err != nil {
		t.Fatalf("kb retrieval preview: %v", err)
	}
	if len(kbRetrievalPreview.Changes) != 1 || kbRetrievalPreview.Changes[0].Domain != configschema.DomainRetrieval {
		t.Fatalf("retrieval-only preview must not include chunking diff: %+v", kbRetrievalPreview.Changes)
	}

	// Regression test for S9: embedding-only KB preview on kb-2 (which has
	// RetrievalConfig {"top_k":4}) must NOT falsely report a retrieval change.
	dim := 1024
	kbEmbeddingPreview, err := svc.Preview(ctx, principal, Input{
		Scope: ScopeKnowledgeBase, KnowledgeBaseID: "kb-2", EmbeddingDimension: &dim,
	})
	if err != nil {
		t.Fatalf("kb embedding preview: %v", err)
	}
	if len(kbEmbeddingPreview.Changes) != 1 || kbEmbeddingPreview.Changes[0].Domain != "embedding" || kbEmbeddingPreview.Changes[0].Key != "dimension" {
		t.Fatalf("embedding-only KB preview reported spurious changes: %+v", kbEmbeddingPreview.Changes)
	}
}

func TestQualityBlockerFailsClosedOnRealDatabaseErrors(t *testing.T) {
	// 1. Pre-0033 database without retrieval_eval_runs still allows preview without error.
	db := openPreviewDB(t)
	svc := service(t, db, true)
	principal := authz.Principal{TenantID: "tenant-1"}
	preview, err := svc.Preview(context.Background(), principal, Input{
		Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"top_k": 8, "rerank_enabled": true}),
	})
	if err != nil {
		t.Fatalf("missing retrieval_eval_runs table should remain tolerated: %v", err)
	}
	if len(preview.Blockers) != 0 {
		t.Fatalf("expected no blockers when pre-0033 table is absent, got %+v", preview.Blockers)
	}

	// 2. Real database error (malformed schema / query failure) MUST fail closed instead of bypassing the gate.
	if err := db.Exec(`CREATE TABLE retrieval_eval_runs (id TEXT PRIMARY KEY)`).Error; err != nil {
		t.Fatalf("create broken eval table: %v", err)
	}
	if _, err := svc.Preview(context.Background(), principal, Input{
		Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"top_k": 8, "rerank_enabled": true}),
	}); err == nil {
		t.Fatal("tenant preview must fail closed on real database error in qualityBlocker")
	}
	if _, err := svc.Preview(context.Background(), principal, Input{
		Scope: ScopeKnowledgeBase, KnowledgeBaseID: "kb-1", Retrieval: raw(t, map[string]any{"rerank_enabled": true}),
	}); err == nil {
		t.Fatal("knowledge-base preview must fail closed on real database error in qualityBlocker")
	}

	// 3. Verify missing-table error classification.
	for _, missingErr := range []error{
		&pgconn.PgError{Code: "42P01", Message: `relation "retrieval_eval_runs" does not exist`},
		errors.New(`ERROR: relation "retrieval_eval_runs" does not exist (SQLSTATE 42P01)`),
		errors.New(`no such table: retrieval_eval_runs`),
	} {
		if !isMissingTableError(missingErr) {
			t.Fatalf("expected missing-table error to match: %v", missingErr)
		}
	}
	for _, realErr := range []error{
		errors.New("connection refused"),
		errors.New("no such column: status"),
		errors.New(`permission denied for table retrieval_eval_runs`),
		&pgconn.PgError{Code: "42703", Message: `column "status" does not exist`},
		context.DeadlineExceeded,
	} {
		if isMissingTableError(realErr) {
			t.Fatalf("real DB error must NOT be treated as missing table: %v", realErr)
		}
	}
}

func TestTenantPreviewRespectsOmittedDomainsAndQualityEvalDoesNotRequireRebuild(t *testing.T) {
	db := openPreviewDB(t)
	if err := db.AutoMigrate(&models.RetrievalEvalRun{}); err != nil {
		t.Fatalf("migrate retrieval_eval_runs: %v", err)
	}
	// Seed non-default tenant overrides for both retrieval and chunking.
	if err := db.Model(&models.Tenant{}).Where("id = ?", "tenant-1").Updates(map[string]any{
		"retrieval_config": `{"top_k":12}`,
		"chunking_config":  `{"size":600,"overlap":60}`,
	}).Error; err != nil {
		t.Fatalf("seed tenant overrides: %v", err)
	}

	svc := service(t, db, true)
	ctx := context.Background()
	principal := authz.Principal{TenantID: "tenant-1"}

	// 1. Tenant embedding-only preview must NOT falsely preview deleting retrieval or chunking overrides!
	embPreview, err := svc.Preview(ctx, principal, Input{
		Scope:          ScopeTenant,
		EmbeddingModel: "embed-b",
	})
	if err != nil {
		t.Fatalf("embedding-only tenant preview: %v", err)
	}
	if len(embPreview.Changes) != 1 || embPreview.Changes[0].Domain != "embedding" || embPreview.Changes[0].Key != "model" {
		t.Fatalf("embedding-only tenant preview reported spurious override deletions: %+v", embPreview.Changes)
	}
	if !embPreview.RebuildRequired {
		t.Fatalf("embedding contract change must require rebuild: %+v", embPreview)
	}

	// 2. Tenant chunking-only preview must NOT falsely preview deleting tenant retrieval override (top_k=12)!
	chunkOnly, err := svc.Preview(ctx, principal, Input{
		Scope:    ScopeTenant,
		Chunking: raw(t, map[string]any{"size": 500, "overlap": 50}),
	})
	if err != nil {
		t.Fatalf("chunking-only tenant preview: %v", err)
	}
	for _, ch := range chunkOnly.Changes {
		if ch.Domain == configschema.DomainRetrieval {
			t.Fatalf("chunking-only tenant preview falsely reported retrieval change: %+v", chunkOnly.Changes)
		}
	}

	// 3. Enabling rerank without passed eval triggers quality_eval_required blocker,
	//    but RebuildRequired MUST be false (rerank is a hot query-time parameter, not a rebuild!).
	rerankPreview, err := svc.Preview(ctx, principal, Input{
		Scope:     ScopeTenant,
		Retrieval: raw(t, map[string]any{"top_k": 12, "rerank_enabled": true}),
	})
	if err != nil {
		t.Fatalf("rerank preview: %v", err)
	}
	if len(rerankPreview.Blockers) != 1 || rerankPreview.Blockers[0].Code != "quality_eval_required" {
		t.Fatalf("expected quality_eval_required blocker, got %+v", rerankPreview.Blockers)
	}
	if rerankPreview.RebuildRequired {
		t.Fatalf("quality_eval_required must NOT set RebuildRequired=true: %+v", rerankPreview)
	}
	if len(rerankPreview.Actions) != 0 {
		t.Fatalf("blocked quality_eval_required change must not advertise apply_now or rebuild_required, got %v", rerankPreview.Actions)
	}

	// 4. Partial KB chunking overlap update exceeding effective tenant size (600) must be rejected.
	if _, err := svc.Preview(ctx, principal, Input{
		Scope:           ScopeKnowledgeBase,
		KnowledgeBaseID: "kb-1",
		Chunking:        raw(t, map[string]any{"overlap": 700}),
	}); err == nil {
		t.Fatal("expected partial KB overlap >= tenant effective size (600) to be rejected")
	}
}

func TestQualityBlockerMatchesRequireRecentEvalLatestRunSemantics(t *testing.T) {
	ctx := context.Background()
	principal := authz.Principal{TenantID: "tenant-1"}
	base := time.Now().UTC().Add(-2 * time.Hour)

	t.Run("older passed followed by newer failed within 7d is blocked", func(t *testing.T) {
		db := openPreviewDB(t)
		if err := db.AutoMigrate(&models.RetrievalEvalRun{}); err != nil {
			t.Fatalf("migrate retrieval_eval_runs: %v", err)
		}
		for _, row := range []models.RetrievalEvalRun{
			{ID: "eval-1-pass", TenantID: "tenant-1", Kind: "rerank_compare", Status: quality.EvalStatusPassed, Metrics: `{}`, Report: `{}`, CreatedAt: base},
			{ID: "eval-2-fail", TenantID: "tenant-1", Kind: "rerank_compare", Status: quality.EvalStatusFailed, Metrics: `{}`, Report: `{}`, CreatedAt: base.Add(time.Minute)},
		} {
			if err := db.Create(&row).Error; err != nil {
				t.Fatalf("seed %s: %v", row.ID, err)
			}
		}
		svc := service(t, db, true)
		preview, err := svc.Preview(ctx, principal, Input{
			Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"top_k": 8, "rerank_enabled": true}),
		})
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		if len(preview.Blockers) != 1 || preview.Blockers[0].Code != "quality_eval_required" {
			t.Fatalf("expected newer failed run to close quality gate, got blockers=%+v", preview.Blockers)
		}
		if gateErr := quality.NewService(db).RequireRecentEval(ctx, "tenant-1", ""); !errors.Is(gateErr, apperror.ErrConflict) {
			t.Fatalf("quality.RequireRecentEval = %v, want ErrConflict", gateErr)
		}
	})

	t.Run("older passed followed by newer regressed within 7d is blocked", func(t *testing.T) {
		db := openPreviewDB(t)
		if err := db.AutoMigrate(&models.RetrievalEvalRun{}); err != nil {
			t.Fatalf("migrate retrieval_eval_runs: %v", err)
		}
		for _, row := range []models.RetrievalEvalRun{
			{ID: "eval-1-pass", TenantID: "tenant-1", Kind: "rerank_compare", Status: quality.EvalStatusPassed, Metrics: `{}`, Report: `{}`, CreatedAt: base},
			{ID: "eval-2-reg", TenantID: "tenant-1", Kind: "rerank_compare", Status: quality.EvalStatusRegressed, Metrics: `{}`, Report: `{}`, CreatedAt: base.Add(time.Minute)},
		} {
			if err := db.Create(&row).Error; err != nil {
				t.Fatalf("seed %s: %v", row.ID, err)
			}
		}
		svc := service(t, db, true)
		preview, err := svc.Preview(ctx, principal, Input{
			Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"top_k": 8, "rerank_enabled": true}),
		})
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		if len(preview.Blockers) != 1 || preview.Blockers[0].Code != "quality_eval_required" {
			t.Fatalf("expected newer regressed run to close quality gate, got blockers=%+v", preview.Blockers)
		}
		if gateErr := quality.NewService(db).RequireRecentEval(ctx, "tenant-1", ""); !errors.Is(gateErr, apperror.ErrConflict) {
			t.Fatalf("quality.RequireRecentEval = %v, want ErrConflict", gateErr)
		}
	})

	t.Run("KB-scoped vs tenant-wide matches quality.RequireRecentEval 1:1", func(t *testing.T) {
		db := openPreviewDB(t)
		if err := db.AutoMigrate(&models.RetrievalEvalRun{}); err != nil {
			t.Fatalf("migrate retrieval_eval_runs: %v", err)
		}
		// Tenant-wide passed at t0; kb-1 regressed at t0+1m.
		for _, row := range []models.RetrievalEvalRun{
			{ID: "eval-tenant-pass", TenantID: "tenant-1", KnowledgeBaseID: "", Kind: "m3", Status: quality.EvalStatusPassed, Metrics: `{}`, Report: `{}`, CreatedAt: base},
			{ID: "eval-kb1-reg", TenantID: "tenant-1", KnowledgeBaseID: "kb-1", Kind: "m3", Status: quality.EvalStatusRegressed, Metrics: `{}`, Report: `{}`, CreatedAt: base.Add(time.Minute)},
		} {
			if err := db.Create(&row).Error; err != nil {
				t.Fatalf("seed %s: %v", row.ID, err)
			}
		}
		qSvc := quality.NewService(db)
		svc := service(t, db, true)
		svc.SetQualityGate(qSvc)

		// kb-1 sees its newer regressed run -> blocked (matches RequireRecentEval("tenant-1", "kb-1")).
		pKB1, err := svc.Preview(ctx, principal, Input{
			Scope: ScopeKnowledgeBase, KnowledgeBaseID: "kb-1", Retrieval: raw(t, map[string]any{"rerank_enabled": true}),
		})
		if err != nil {
			t.Fatalf("preview kb-1: %v", err)
		}
		if len(pKB1.Blockers) != 1 || pKB1.Blockers[0].Code != "quality_eval_required" {
			t.Fatalf("kb-1 preview blockers = %+v, want quality_eval_required", pKB1.Blockers)
		}
		if err := qSvc.RequireRecentEval(ctx, "tenant-1", "kb-1"); !errors.Is(err, apperror.ErrConflict) {
			t.Fatalf("RequireRecentEval(kb-1) = %v, want ErrConflict", err)
		}

		// kb-2 sees only tenant-wide passed run -> unblocked (matches RequireRecentEval("tenant-1", "kb-2")).
		pKB2, err := svc.Preview(ctx, principal, Input{
			Scope: ScopeKnowledgeBase, KnowledgeBaseID: "kb-2", Retrieval: raw(t, map[string]any{"rerank_enabled": true}),
		})
		if err != nil {
			t.Fatalf("preview kb-2: %v", err)
		}
		if len(pKB2.Blockers) != 0 {
			t.Fatalf("kb-2 preview blockers = %+v, want none", pKB2.Blockers)
		}
		if err := qSvc.RequireRecentEval(ctx, "tenant-1", "kb-2"); err != nil {
			t.Fatalf("RequireRecentEval(kb-2) = %v, want nil", err)
		}

		// Tenant-wide preview matches RequireRecentEval("tenant-1", ""): sees latest tenant row (eval-kb1-reg) -> blocked.
		pTenant, err := svc.Preview(ctx, principal, Input{
			Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"top_k": 8, "rerank_enabled": true}),
		})
		if err != nil {
			t.Fatalf("preview tenant: %v", err)
		}
		wantTenantBlocked := errors.Is(qSvc.RequireRecentEval(ctx, "tenant-1", ""), apperror.ErrConflict)
		gotTenantBlocked := len(pTenant.Blockers) == 1 && pTenant.Blockers[0].Code == "quality_eval_required"
		if gotTenantBlocked != wantTenantBlocked {
			t.Fatalf("tenant preview blocked=%v, RequireRecentEval blocked=%v", gotTenantBlocked, wantTenantBlocked)
		}
	})
}

func TestQualityBlockerEffectiveInheritedRerankParity(t *testing.T) {
	ctx := context.Background()
	principal := authz.Principal{TenantID: "tenant-1"}

	db := openPreviewDB(t)
	if err := db.AutoMigrate(&models.RetrievalEvalRun{}); err != nil {
		t.Fatalf("migrate retrieval_eval_runs: %v", err)
	}
	// Deployment has rerank_enabled=true explicitly configured; tenant starts with {}.
	if err := db.Model(&models.Tenant{}).Where("id = ?", "tenant-1").Update("retrieval_config", `{}`).Error; err != nil {
		t.Fatalf("reset tenant retrieval_config: %v", err)
	}
	deploymentTrue := testDeployment()
	deploymentTrue.Retrieval = configschema.NewTier(
		map[string]any{"top_k": 8, "rerank_enabled": true},
		map[string]bool{"top_k": true, "rerank_enabled": true},
	)
	svc := NewService(Options{
		DB: db, Authz: fakeAuthz{allow: true}, Deployment: deploymentTrue,
		EmbeddingModel: "embed-a", EmbeddingDimension: 3,
	})

	// 1. Tenant already inherits rerank_enabled=true -> explicitly setting true produces NO blocker.
	pInherit, err := svc.Preview(ctx, principal, Input{
		Scope: ScopeTenant, Retrieval: raw(t, map[string]any{"rerank_enabled": true, "top_k": 6}),
	})
	if err != nil {
		t.Fatalf("preview tenant inherited true: %v", err)
	}
	if len(pInherit.Blockers) != 0 {
		t.Fatalf("expected 0 blockers when tenant already inherits rerank_enabled=true, got %+v", pInherit.Blockers)
	}

	// 2. Tenant overrides rerank_enabled=false, then clears to {} -> re-enables rerank -> quality_eval_required blocker.
	if err := db.Model(&models.Tenant{}).Where("id = ?", "tenant-1").Update("retrieval_config", `{"rerank_enabled":false}`).Error; err != nil {
		t.Fatalf("seed tenant rerank_enabled=false: %v", err)
	}
	pClearTenant, err := svc.Preview(ctx, principal, Input{
		Scope: ScopeTenant, Retrieval: map[string]json.RawMessage{},
	})
	if err != nil {
		t.Fatalf("preview clear tenant false override: %v", err)
	}
	if len(pClearTenant.Blockers) != 1 || pClearTenant.Blockers[0].Code != "quality_eval_required" {
		t.Fatalf("expected quality_eval_required when clearing tenant false override under deployment true, got %+v", pClearTenant.Blockers)
	}

	// 3. KB overrides rerank_enabled=false while tenant has rerank_enabled=true -> clearing KB to {} triggers blocker.
	if err := db.Model(&models.Tenant{}).Where("id = ?", "tenant-1").Update("retrieval_config", `{"rerank_enabled":true}`).Error; err != nil {
		t.Fatalf("seed tenant rerank_enabled=true: %v", err)
	}
	if err := db.Model(&models.KnowledgeBase{}).Where("id = ?", "kb-1").Update("retrieval_config", `{"rerank_enabled":false}`).Error; err != nil {
		t.Fatalf("seed kb-1 rerank_enabled=false: %v", err)
	}
	pClearKB, err := svc.Preview(ctx, principal, Input{
		Scope: ScopeKnowledgeBase, KnowledgeBaseID: "kb-1", Retrieval: map[string]json.RawMessage{},
	})
	if err != nil {
		t.Fatalf("preview clear kb false override: %v", err)
	}
	if len(pClearKB.Blockers) != 1 || pClearKB.Blockers[0].Code != "quality_eval_required" {
		t.Fatalf("expected quality_eval_required when clearing kb false override under tenant true, got %+v", pClearKB.Blockers)
	}
}
