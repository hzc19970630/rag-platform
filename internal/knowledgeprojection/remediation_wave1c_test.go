package knowledgeprojection

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/evidencestore"
	"github.com/hzc19970630/rag-platform/internal/platform/llm"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	pgrelationstore "github.com/hzc19970630/rag-platform/internal/platform/relationstore"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/hzc19970630/rag-platform/internal/relationstore"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type metaOnlyEvidenceReader struct {
	metas         []evidencestore.PackageMeta
	metaCalls     int
	fullLoadCalls int
}

func (r *metaOnlyEvidenceReader) CurrentPackageMeta(context.Context, string, string) ([]evidencestore.PackageMeta, error) {
	r.metaCalls++
	return r.metas, nil
}

func (r *metaOnlyEvidenceReader) CurrentPackages(context.Context, string, string) ([]evidence.Package, error) {
	r.fullLoadCalls++
	return nil, fmt.Errorf("CurrentPackages must not be called when CurrentPackageMeta is available")
}

func (r *metaOnlyEvidenceReader) CurrentPackage(context.Context, string, string, string) (evidence.Package, bool, error) {
	return evidence.Package{}, false, nil
}

func TestEnsureProjectionStateUsesCurrentPackageMetaWithoutLoadingPackageJSON(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("test db handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&models.KnowledgeProjectionState{}, &models.EvidencePackage{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	reader := &metaOnlyEvidenceReader{
		metas: []evidencestore.PackageMeta{{ID: "pkg-1", ContentHash: "hash-1"}},
	}
	service := NewService(Options{DB: db, Evidence: reader, Generator: testGenerator(t, "local-extractive")})
	kb := models.KnowledgeBase{
		ID: "kb-1", TenantID: "tenant-1", ACLVersion: 1,
		IndexingStrategy: `{"wiki_enabled":true,"graph_enabled":false,"required_capabilities":["evidence"]}`,
	}
	strategy, err := retrieval.ParseIndexingStrategy(kb.IndexingStrategy)
	if err != nil {
		t.Fatalf("parse strategy: %v", err)
	}

	state, err := service.ensureProjectionState(context.Background(), kb, strategy)
	if err != nil {
		t.Fatalf("ensureProjectionState: %v", err)
	}
	if reader.metaCalls != 1 || reader.fullLoadCalls != 0 {
		t.Fatalf("expected metaCalls=1 fullLoadCalls=0, got meta=%d full=%d", reader.metaCalls, reader.fullLoadCalls)
	}
	wantHash, _ := packagesSourceHash([]ingestion.EvidencePackage{{ID: "pkg-1", ContentHash: "hash-1"}}, 1, service.generator.PromptVersion(), service.generator.Model())
	if state.WikiExpectedHash != wantHash {
		t.Fatalf("WikiExpectedHash = %q, want %q", state.WikiExpectedHash, wantHash)
	}
}

func TestProjectionUnitStageNeverRevivesSupersededRun(t *testing.T) {
	db := openRelationUnitTestDB(t)
	run := seedRelationRun(t, db, ProjectionSuperseded)
	units := seedRelationUnits(t, db, run, StageProcessing)
	now := time.Now().UTC()
	if err := db.Create(&models.ProjectionStageRun{
		ProjectionRunID: run.ID, ProjectionType: ProjectionTypeRelation, Stage: StageExtract,
		Status: StageProcessing, IdempotencyKey: run.ID + ":" + StageExtract, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create extract stage: %v", err)
	}

	payload := `{"schema_version":"RelationProjectionPackageV1","entities":[],"relations":[]}`
	unit := units[0]
	task := Task{
		SchemaVersion: SchemaRelationTask, TenantID: run.TenantID, KnowledgeBaseID: run.KnowledgeBaseID,
		EvidencePackageID: unit.PackageID, ProjectionRunID: run.ID, ProjectionType: ProjectionTypeRelation,
		Stage: StageExtract, UnitID: unit.ID, IdempotencyKey: unit.ID,
	}

	// 1. Late Succeed on superseded run must NOT emit StageFinalize and must keep run SUPERSEDED.
	var emitted *models.OutboxEvent
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		emitted, err = (projectionUnitStage{task: task, run: run, payload: &payload}).Succeed(tx, now)
		return err
	}); err != nil {
		t.Fatalf("Succeed on superseded run: %v", err)
	}
	if emitted != nil {
		t.Fatalf("superseded run must not emit StageFinalize outbox event, got %+v", emitted)
	}
	var stored models.ProjectionRun
	if err := db.First(&stored, "id = ?", run.ID).Error; err != nil {
		t.Fatalf("reload run: %v", err)
	}
	if stored.Status != ProjectionSuperseded {
		t.Fatalf("Succeed revived superseded run to %s", stored.Status)
	}

	// 2. Late Fail (retryable or terminal) on superseded run must keep run SUPERSEDED.
	if err := db.Transaction(func(tx *gorm.DB) error {
		return (projectionUnitStage{task: task, run: run, terminal: false}).Fail(tx, "transient", "late err", now)
	}); err != nil {
		t.Fatalf("Fail on superseded run: %v", err)
	}
	if err := db.First(&stored, "id = ?", run.ID).Error; err != nil {
		t.Fatalf("reload run after fail: %v", err)
	}
	if stored.Status != ProjectionSuperseded {
		t.Fatalf("Fail revived superseded run to %s", stored.Status)
	}
}

func TestEvaluateJoinChecksActiveWikiGenerationAndActiveGraphSnapshot(t *testing.T) {
	service, db := newProjectionViewsFixture(t)
	if err := db.AutoMigrate(&models.GraphSnapshot{}, &models.GraphEntity{}, &models.GraphEntityAlias{}, &models.GraphRelation{}, &models.GraphRelationSource{}); err != nil {
		t.Fatalf("migrate graph tables: %v", err)
	}
	service.store = pgrelationstore.New(db)
	registry, err := prompts.Load(filepath.Join("..", "..", "config", "prompt_templates"))
	if err != nil {
		t.Fatalf("load prompts: %v", err)
	}
	extractor, err := NewExtractor(llm.NewLocalChatter(), registry)
	if err != nil {
		t.Fatalf("new extractor: %v", err)
	}
	service.relation = extractor
	service.generator = testGenerator(t, "local-extractive")

	ctx := context.Background()
	now := time.Now().UTC()
	if err := db.Model(&models.KnowledgeBase{}).Where("id = ?", "kb1").
		Update("indexing_strategy", `{"wiki_enabled":true,"graph_enabled":true,"required_capabilities":["evidence","wiki","graph"]}`).Error; err != nil {
		t.Fatalf("enable wiki+graph: %v", err)
	}
	var kb models.KnowledgeBase
	if err := db.First(&kb, "id = ?", "kb1").Error; err != nil {
		t.Fatalf("load kb: %v", err)
	}
	_ = service.upsertWikiExpectedHash(ctx, kb, "wiki-hash")
	_ = service.upsertRelationExpectedHash(ctx, kb, "rel-hash")

	wikiRun := seedProjectionRun(t, db, "run-wiki-1", ProjectionTypeWiki, ProjectionReady)
	_ = db.Model(&models.ProjectionRun{}).Where("id = ?", wikiRun.ID).Update("source_hash", "wiki-hash").Error
	relRun := seedProjectionRun(t, db, "run-rel-1", ProjectionTypeRelation, RelationReady)
	_ = db.Model(&models.ProjectionRun{}).Where("id = ?", relRun.ID).Update("source_hash", "rel-hash").Error

	// Wiki generation in REVIEW + Graph snapshot in PENDING_REVIEW -> BOTH not ready!
	if err := db.Create(&models.WikiGeneration{
		ID: "gen-1", TenantID: "t1", KnowledgeBaseID: "kb1", GenerationNo: 1,
		Status: status.GenerationReview, ProjectionRunID: wikiRun.ID, SourceHash: "wiki-hash",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed review generation: %v", err)
	}
	if err := db.Create(&models.GraphSnapshot{
		ID: "gs-1", TenantID: "t1", KnowledgeBaseID: "kb1", ProjectionRunID: relRun.ID,
		Version: 1, Status: models.GraphSnapshotPending, SourceHash: "rel-hash", ACLVersion: 1,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed pending snapshot: %v", err)
	}

	joinSt, err := service.JoinStatus(ctx, "t1", "kb1")
	if err != nil {
		t.Fatalf("JoinStatus pending review: %v", err)
	}
	if joinSt != JoinKnowledgePartial {
		t.Fatalf("JoinStatus with REVIEW wiki & PENDING_REVIEW graph = %s, want %s", joinSt, JoinKnowledgePartial)
	}
	caps, err := service.CapabilityStatus(ctx, "t1", "kb1")
	if err != nil {
		t.Fatalf("CapabilityStatus pending review: %v", err)
	}
	if caps.WikiReady || caps.RelationReady {
		t.Fatalf("expected WikiReady=false & RelationReady=false before activation, got %+v", caps)
	}

	// Activate wiki generation -> wikiReady=true, relationReady still false, join still partial.
	if err := db.Model(&models.WikiGeneration{}).Where("id = ?", "gen-1").Update("status", status.Active).Error; err != nil {
		t.Fatalf("activate wiki gen: %v", err)
	}
	caps, err = service.CapabilityStatus(ctx, "t1", "kb1")
	if err != nil || !caps.WikiReady || caps.RelationReady {
		t.Fatalf("after wiki activation caps = %+v, err=%v", caps, err)
	}
	if joinSt, err = service.JoinStatus(ctx, "t1", "kb1"); err != nil || joinSt != JoinKnowledgePartial {
		t.Fatalf("JoinStatus with pending graph = %s, %v", joinSt, err)
	}

	// Approve graph snapshot to ACTIVE -> both ready and KNOWLEDGE_READY!
	if err := db.Model(&models.GraphSnapshot{}).Where("id = ?", "gs-1").Update("status", models.GraphSnapshotActive).Error; err != nil {
		t.Fatalf("activate graph snapshot: %v", err)
	}
	caps, err = service.CapabilityStatus(ctx, "t1", "kb1")
	if err != nil || !caps.WikiReady || !caps.RelationReady {
		t.Fatalf("after both active caps = %+v, err=%v", caps, err)
	}
	if joinSt, err = service.JoinStatus(ctx, "t1", "kb1"); err != nil || joinSt != JoinKnowledgeReady {
		t.Fatalf("JoinStatus when both active = %s, %v", joinSt, err)
	}

	// Stale graph snapshot -> relationReady flips back to false!
	if err := db.Model(&models.GraphSnapshot{}).Where("id = ?", "gs-1").Update("status", models.GraphSnapshotStale).Error; err != nil {
		t.Fatalf("stale graph snapshot: %v", err)
	}
	caps, err = service.CapabilityStatus(ctx, "t1", "kb1")
	if err != nil || !caps.WikiReady || caps.RelationReady {
		t.Fatalf("after stale graph caps = %+v, err=%v", caps, err)
	}
}

func TestCurrentEvidenceBatchesOver1000ChunkIDs(t *testing.T) {
	service, db := newWikiSecurityFixture(t)
	const total = 1050
	now := time.Now().UTC()
	chunks := make([]models.Chunk, 0, total)
	refs := make([]relationstore.SourceRef, 0, total)
	for i := 0; i < total; i++ {
		cid := fmt.Sprintf("chunk-batch-%04d", i)
		chunks = append(chunks, models.Chunk{
			ID: cid, TenantID: "t1", KnowledgeBaseID: "kb1", DocumentVersionID: "dv1",
			Ordinal: i + 10, Content: "batch chunk", ContentHash: "h-" + cid,
			Status: ingestion.StatusEvidenceReady, CreatedAt: now, UpdatedAt: now,
		})
		refs = append(refs, relationstore.SourceRef{
			RelationID: "rel-1", TenantID: "t1", KnowledgeBaseID: "kb1",
			DocumentID: "d1", DocumentVersionID: "dv1", ChunkID: cid,
		})
	}
	if err := db.CreateInBatches(&chunks, 200).Error; err != nil {
		t.Fatalf("seed batch chunks: %v", err)
	}
	valid, err := service.currentEvidence(context.Background(), refs)
	if err != nil {
		t.Fatalf("currentEvidence >1000 chunks: %v", err)
	}
	if len(valid) != total {
		t.Fatalf("valid count = %d, want %d", len(valid), total)
	}
}
