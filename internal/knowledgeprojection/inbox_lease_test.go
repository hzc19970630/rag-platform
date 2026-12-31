package knowledgeprojection

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/pipeline"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newInboxTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql db: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := models.MigrateAllSQLite(db); err != nil {
		t.Fatalf("migrate inbox: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Create(&models.ProjectionRun{
		ID: "run", TenantID: "tenant-1", KnowledgeBaseID: "kb-1", EvidencePackageID: "pkg-1",
		ProjectionType: ProjectionTypeWiki, Status: ProjectionRunning, ACLVersion: 1,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed projection run: %v", err)
	}
	return db
}

func leaseProjectionTask(key string) Task {
	return Task{
		SchemaVersion: SchemaWikiTask, ProjectionRunID: "run", ProjectionType: ProjectionTypeWiki,
		Stage: StageCollect, IdempotencyKey: key,
	}
}

func TestProjectionClaimRejectsLiveLease(t *testing.T) {
	db := newInboxTestDB(t)
	task := leaseProjectionTask("run:collect")
	first := &Service{db: db}
	claimed, err := first.claimInbox(context.Background(), task)
	if err != nil || !claimed {
		t.Fatalf("first claim = %v, %v", claimed, err)
	}
	var before models.TaskInbox
	if err := db.First(&before, "idempotency_key = ?", task.IdempotencyKey).Error; err != nil {
		t.Fatalf("load inbox: %v", err)
	}
	if before.LeaseOwner == "" || before.LeaseUntil == nil || !before.LeaseUntil.After(time.Now()) {
		t.Fatalf("first claim must record a live lease, got owner=%q until=%v", before.LeaseOwner, before.LeaseUntil)
	}

	claimed, err = (&Service{db: db}).claimInbox(context.Background(), task)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if claimed {
		t.Fatal("a live projection lease must not be claimed twice")
	}
	var after models.TaskInbox
	if err := db.First(&after, "idempotency_key = ?", task.IdempotencyKey).Error; err != nil {
		t.Fatalf("reload inbox: %v", err)
	}
	if after.LeaseOwner != before.LeaseOwner {
		t.Fatalf("rejected claim changed the owner: %q -> %q", before.LeaseOwner, after.LeaseOwner)
	}
}

func TestProjectionClaimTakesOverExpiredLease(t *testing.T) {
	db := newInboxTestDB(t)
	task := leaseProjectionTask("run:collect")
	first := &Service{db: db}
	if claimed, err := first.claimInbox(context.Background(), task); err != nil || !claimed {
		t.Fatalf("first claim = %v, %v", claimed, err)
	}
	expired := time.Now().Add(-time.Minute)
	if err := db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", task.IdempotencyKey).
		Updates(map[string]any{"lease_until": &expired}).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	claimed, err := (&Service{db: db}).claimInbox(context.Background(), task)
	if err != nil || !claimed {
		t.Fatalf("expired lease must be claimable: %v, %v", claimed, err)
	}
}

func TestProjectionClaimNeverClaimsSucceeded(t *testing.T) {
	future := time.Now().Add(time.Hour)
	expired := time.Now().Add(-time.Hour)
	cases := map[string]*time.Time{
		"live lease":    &future,
		"expired lease": &expired,
		"no lease":      nil,
	}
	for name, leaseUntil := range cases {
		t.Run(name, func(t *testing.T) {
			db := newInboxTestDB(t)
			task := leaseProjectionTask("run:collect")
			now := time.Now()
			if err := db.Create(&models.TaskInbox{
				IdempotencyKey: task.IdempotencyKey, TaskType: "projection.wiki.collect", Status: inboxSucceeded,
				LeaseUntil: leaseUntil, ProcessedAt: &now, CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				t.Fatalf("seed inbox: %v", err)
			}
			claimed, err := (&Service{db: db}).claimInbox(context.Background(), task)
			if err != nil {
				t.Fatalf("claim succeeded row: %v", err)
			}
			if claimed {
				t.Fatal("SUCCEEDED projection inbox must never be claimed again")
			}
		})
	}
}

func TestProjectionClaimElectsSingleOwner(t *testing.T) {
	db := newInboxTestDB(t)
	task := leaseProjectionTask("run:collect")
	workers := 8
	var wait sync.WaitGroup
	results := make(chan bool, workers)
	for i := 0; i < workers; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			claimed, err := (&Service{db: db}).claimInbox(context.Background(), task)
			if err != nil {
				t.Errorf("claim: %v", err)
				results <- false
				return
			}
			results <- claimed
		}()
	}
	wait.Wait()
	close(results)
	winners := 0
	for claimed := range results {
		if claimed {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("expected exactly one claim winner, got %d", winners)
	}
}

type leaseStealingEvidenceReader struct {
	inner  evidence.Reader
	onRead func()
}

func (r *leaseStealingEvidenceReader) CurrentPackages(ctx context.Context, tenantID, knowledgeBaseID string) ([]ingestion.EvidencePackage, error) {
	if r.onRead != nil {
		r.onRead()
	}
	return r.inner.CurrentPackages(ctx, tenantID, knowledgeBaseID)
}

func (r *leaseStealingEvidenceReader) CurrentPackage(ctx context.Context, tenantID, knowledgeBaseID, packageID string) (ingestion.EvidencePackage, bool, error) {
	if r.onRead != nil {
		r.onRead()
	}
	return r.inner.CurrentPackage(ctx, tenantID, knowledgeBaseID, packageID)
}

func TestProjectionWorkersFenceStartFailCommitAndCompleteOnLostLease(t *testing.T) {
	ctx := context.Background()

	// 1. Wiki GENERATE stage loses lease mid-stage -> aborts with context.Canceled,
	//    writes 0 wiki pages, and leaves other-worker's inbox intact.
	t.Run("wiki_generate_lost_lease", func(t *testing.T) {
		svc, db := newTriggerFixture(t)
		svc.leaseTTL = time.Hour
		now := time.Now().UTC()
		run := models.ProjectionRun{
			ID: "pr-wiki-1", TenantID: "t1", KnowledgeBaseID: "kb1", EvidencePackageID: "pkg-1",
			ProjectionType: ProjectionTypeWiki, Status: ProjectionRunning, ACLVersion: 1,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := db.Create(&run).Error; err != nil {
			t.Fatalf("seed wiki run: %v", err)
		}
		stageKey := run.ID + ":" + StageGenerate
		if err := db.Create(&models.ProjectionStageRun{
			ProjectionRunID: run.ID, ProjectionType: ProjectionTypeWiki, Stage: StageGenerate,
			Status: StagePending, IdempotencyKey: stageKey, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed wiki stage: %v", err)
		}
		svc.evidence = &leaseStealingEvidenceReader{
			inner: svc.evidence,
			onRead: func() {
				_ = db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", stageKey).
					Update("lease_owner", "other-worker").Error
			},
		}
		var beforePages, beforeVersions int64
		db.Model(&models.WikiPage{}).Count(&beforePages)
		db.Model(&models.WikiPageVersion{}).Count(&beforeVersions)
		task := Task{
			SchemaVersion: SchemaWikiTask, TenantID: "t1", KnowledgeBaseID: "kb1",
			EvidencePackageID: "pkg-1", ProjectionRunID: run.ID, ProjectionType: ProjectionTypeWiki,
			Stage: StageGenerate, IdempotencyKey: stageKey,
		}
		if err := svc.Process(ctx, task); !errors.Is(err, context.Canceled) {
			t.Fatalf("wiki generate with lost lease = %v, want context.Canceled", err)
		}
		var afterPages, afterVersions int64
		db.Model(&models.WikiPage{}).Count(&afterPages)
		db.Model(&models.WikiPageVersion{}).Count(&afterVersions)
		if afterPages != beforePages || afterVersions != beforeVersions {
			t.Fatalf("stale wiki generate persisted pages/versions after losing lease: pages %d->%d versions %d->%d",
				beforePages, afterPages, beforeVersions, afterVersions)
		}
		var inbox models.TaskInbox
		if err := db.First(&inbox, "idempotency_key = ?", stageKey).Error; err != nil {
			t.Fatalf("load inbox: %v", err)
		}
		if inbox.Status != inboxProcessing || inbox.LeaseOwner != "other-worker" {
			t.Fatalf("stale wiki worker clobbered other-worker inbox: %+v", inbox)
		}
	})

	// 2. Relation COLLECT stage loses lease mid-stage -> aborts with context.Canceled,
	//    does NOT update projection_runs.source_hash or clobber other-worker's inbox.
	t.Run("relation_collect_lost_lease", func(t *testing.T) {
		svc, db := newTriggerFixture(t)
		svc.leaseTTL = time.Hour
		now := time.Now().UTC()
		run := models.ProjectionRun{
			ID: "pr-rel-collect", TenantID: "t1", KnowledgeBaseID: "kb1", EvidencePackageID: "pkg-1",
			ProjectionType: ProjectionTypeRelation, Status: RelationPending, ACLVersion: 1,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := db.Create(&run).Error; err != nil {
			t.Fatalf("seed relation run: %v", err)
		}
		stageKey := run.ID + ":" + StageCollect
		if err := db.Create(&models.ProjectionStageRun{
			ProjectionRunID: run.ID, ProjectionType: ProjectionTypeRelation, Stage: StageCollect,
			Status: StagePending, IdempotencyKey: stageKey, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed relation stage: %v", err)
		}
		svc.evidence = &leaseStealingEvidenceReader{
			inner: svc.evidence,
			onRead: func() {
				_ = db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", stageKey).
					Update("lease_owner", "other-worker").Error
			},
		}
		task := Task{
			SchemaVersion: SchemaRelationTask, TenantID: "t1", KnowledgeBaseID: "kb1",
			EvidencePackageID: "pkg-1", ProjectionRunID: run.ID, ProjectionType: ProjectionTypeRelation,
			Stage: StageCollect, IdempotencyKey: stageKey,
		}
		if err := svc.Process(ctx, task); !errors.Is(err, context.Canceled) {
			t.Fatalf("relation collect with lost lease = %v, want context.Canceled", err)
		}
		var reloaded models.ProjectionRun
		if err := db.First(&reloaded, "id = ?", run.ID).Error; err != nil {
			t.Fatalf("reload run: %v", err)
		}
		if reloaded.SourceHash != "" {
			t.Fatalf("stale relation collect committed source_hash=%q after losing lease", reloaded.SourceHash)
		}
		var inbox models.TaskInbox
		if err := db.First(&inbox, "idempotency_key = ?", stageKey).Error; err != nil {
			t.Fatalf("load inbox: %v", err)
		}
		if inbox.Status != inboxProcessing || inbox.LeaseOwner != "other-worker" {
			t.Fatalf("stale relation collect clobbered other-worker inbox: %+v", inbox)
		}
	})

	// 3. Relation unit loses lease mid-extract -> aborts with context.Canceled,
	//    does NOT mark unit succeeded, and leaves other-worker's inbox intact.
	t.Run("relation_unit_lost_lease", func(t *testing.T) {
		svc, db := newTriggerFixture(t)
		svc.leaseTTL = time.Hour
		now := time.Now().UTC()
		run := models.ProjectionRun{
			ID: "pr-rel-1", TenantID: "t1", KnowledgeBaseID: "kb1", EvidencePackageID: "pkg-1",
			ProjectionType: ProjectionTypeRelation, Status: RelationExtracting, ACLVersion: 1,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := db.Create(&run).Error; err != nil {
			t.Fatalf("seed relation run: %v", err)
		}
		unitID := run.ID + ":extract:pkg-1:0"
		if err := db.Create(&models.ProjectionUnit{
			ID: unitID, ProjectionRunID: run.ID, PackageID: "pkg-1", BatchIndex: 0,
			ChunkIDs: `["c1"]`, Status: StagePending, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed projection unit: %v", err)
		}
		svc.evidence = &leaseStealingEvidenceReader{
			inner: svc.evidence,
			onRead: func() {
				_ = db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", unitID).
					Update("lease_owner", "other-worker").Error
			},
		}
		task := Task{
			SchemaVersion: SchemaRelationTask, TenantID: "t1", KnowledgeBaseID: "kb1",
			EvidencePackageID: "pkg-1", ProjectionRunID: run.ID, ProjectionType: ProjectionTypeRelation,
			Stage: StageExtract, UnitID: unitID, IdempotencyKey: unitID,
		}
		if err := svc.Process(ctx, task); !errors.Is(err, context.Canceled) {
			t.Fatalf("relation unit with lost lease = %v, want context.Canceled", err)
		}
		var unit models.ProjectionUnit
		if err := db.First(&unit, "id = ?", unitID).Error; err != nil {
			t.Fatalf("load unit: %v", err)
		}
		if unit.Status == StageSucceeded || unit.Payload != nil {
			t.Fatalf("stale relation unit committed payload after losing lease: %+v", unit)
		}
		var inbox models.TaskInbox
		if err := db.First(&inbox, "idempotency_key = ?", unitID).Error; err != nil {
			t.Fatalf("load inbox: %v", err)
		}
		if inbox.Status != inboxProcessing || inbox.LeaseOwner != "other-worker" {
			t.Fatalf("stale relation unit clobbered other-worker inbox: %+v", inbox)
		}
	})
}

func TestProjectionGlobalLockOrderAndFencedCancelSuperseded(t *testing.T) {
	ctx := context.Background()
	projRank := map[string]int{
		"task_inbox":            1,
		"projection_runs":       2,
		"projection_units":      3,
		"projection_stage_runs": 4,
	}

	// 1. AbandonRelationUnit, projectionUnitStage.Start, projectionStage.Start, and
	//    projectionStage.Fail obey: task_inbox -> projection_runs -> projection_units -> projection_stage_runs.
	t.Run("lock_order_abandon_and_stage_transitions", func(t *testing.T) {
		svc, db := newTriggerFixture(t)
		now := time.Now().UTC()
		run := models.ProjectionRun{
			ID: "pr-order-1", TenantID: "t1", KnowledgeBaseID: "kb1", EvidencePackageID: "pkg-1",
			ProjectionType: ProjectionTypeRelation, Status: RelationExtracting, ACLVersion: 1,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := db.Create(&run).Error; err != nil {
			t.Fatalf("seed run: %v", err)
		}
		unitID := run.ID + ":extract:pkg-1:0"
		if err := db.Create(&models.ProjectionUnit{
			ID: unitID, ProjectionRunID: run.ID, PackageID: "pkg-1", BatchIndex: 0,
			ChunkIDs: `["c1"]`, Status: StagePending, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed unit: %v", err)
		}
		stageKey := run.ID + ":" + StageExtract
		if err := db.Create(&models.ProjectionStageRun{
			ProjectionRunID: run.ID, ProjectionType: ProjectionTypeRelation, Stage: StageExtract,
			Status: StagePending, IdempotencyKey: stageKey, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed stage: %v", err)
		}
		t1 := "t1"
		if err := db.Create(&models.TaskInbox{
			IdempotencyKey: unitID, TenantID: &t1, TaskType: "projection.relation.extract",
			Status: inboxProcessing, LeaseOwner: "w1", CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed inbox: %v", err)
		}

		var mu sync.Mutex
		var firstSeen []string
		seenSet := map[string]bool{}
		reset := func() {
			mu.Lock()
			firstSeen = nil
			seenSet = map[string]bool{}
			mu.Unlock()
		}
		capture := func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Statement.Table == "" {
				return
			}
			// Only track transactional queries/updates (lock acquisitions),
			// ignoring lock-free read-only pre-checks outside InTx.
			if _, inTx := tx.Statement.ConnPool.(gorm.TxCommitter); !inTx {
				return
			}
			tbl := tx.Statement.Table
			if _, tracked := projRank[tbl]; !tracked {
				return
			}
			mu.Lock()
			if !seenSet[tbl] {
				seenSet[tbl] = true
				firstSeen = append(firstSeen, tbl)
			}
			mu.Unlock()
		}
		_ = db.Callback().Query().After("gorm:query").Register("test:proj_lock_q", capture)
		_ = db.Callback().Update().After("gorm:update").Register("test:proj_lock_u", capture)

		assertOrder := func(name string) {
			t.Helper()
			mu.Lock()
			seq := append([]string(nil), firstSeen...)
			mu.Unlock()
			last := 0
			for _, tbl := range seq {
				r := projRank[tbl]
				if r < last {
					t.Fatalf("%s inverted projection lock order: %v", name, seq)
				}
				last = r
			}
		}

		// a) projectionUnitStage.Start: projection_runs -> projection_units
		reset()
		unitTask := Task{
			TenantID: "t1", KnowledgeBaseID: "kb1", ProjectionRunID: run.ID,
			ProjectionType: ProjectionTypeRelation, Stage: StageExtract, UnitID: unitID, IdempotencyKey: unitID,
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			return (projectionUnitStage{task: unitTask, run: &run}).Start(tx, now)
		}); err != nil {
			t.Fatalf("projectionUnitStage.Start: %v", err)
		}
		assertOrder("projectionUnitStage.Start")

		// b) projectionStage.Start & Fail: projection_runs -> projection_stage_runs
		stageTask := Task{
			TenantID: "t1", KnowledgeBaseID: "kb1", ProjectionRunID: run.ID,
			ProjectionType: ProjectionTypeRelation, Stage: StageExtract, IdempotencyKey: stageKey,
		}
		reset()
		if err := db.Transaction(func(tx *gorm.DB) error {
			return (projectionStage{task: stageTask, run: &run}).Start(tx, now)
		}); err != nil {
			t.Fatalf("projectionStage.Start: %v", err)
		}
		assertOrder("projectionStage.Start")

		reset()
		if err := db.Transaction(func(tx *gorm.DB) error {
			return (projectionStage{task: stageTask, run: &run}).Fail(tx, "err", "boom", now)
		}); err != nil {
			t.Fatalf("projectionStage.Fail: %v", err)
		}
		assertOrder("projectionStage.Fail")

		// c) AbandonRelationUnit: task_inbox -> projection_runs -> projection_units -> projection_stage_runs
		_ = db.Model(&models.ProjectionRun{}).Where("id = ?", run.ID).Update("status", RelationExtracting).Error
		reset()
		if err := svc.AbandonRelationUnit(ctx, "t1", run.ID, unitID, errors.New("exhausted")); err != nil {
			t.Fatalf("AbandonRelationUnit: %v", err)
		}
		assertOrder("AbandonRelationUnit")
		var abandonedUnit models.ProjectionUnit
		if err := db.First(&abandonedUnit, "id = ?", unitID).Error; err != nil {
			t.Fatalf("reload abandoned unit: %v", err)
		}
		if abandonedUnit.Status != StageFailed {
			t.Fatalf("abandoned unit status = %s, want FAILED", abandonedUnit.Status)
		}

		// d) AbandonRelationUnit is a no-op if unit already SUCCEEDED.
		_ = db.Model(&models.ProjectionRun{}).Where("id = ?", run.ID).Update("status", RelationExtracting).Error
		_ = db.Model(&models.ProjectionUnit{}).Where("id = ?", unitID).Update("status", StageSucceeded).Error
		if err := svc.AbandonRelationUnit(ctx, "t1", run.ID, unitID, errors.New("late abandon")); err != nil {
			t.Fatalf("AbandonRelationUnit on SUCCEEDED unit: %v", err)
		}
		_ = db.First(&abandonedUnit, "id = ?", unitID)
		if abandonedUnit.Status != StageSucceeded {
			t.Fatalf("SUCCEEDED unit was overwritten by AbandonRelationUnit: %s", abandonedUnit.Status)
		}
	})

	// 2. cancelForSourceChange and markRunSupersededFenced must abort with ErrLeaseLost
	//    when the worker's lease was stolen before committing.
	t.Run("cancel_and_mark_superseded_fence_lost_lease", func(t *testing.T) {
		svc, db := newTriggerFixture(t)
		svc.leaseTTL = time.Hour
		now := time.Now().UTC()
		run := models.ProjectionRun{
			ID: "pr-fence-cancel", TenantID: "t1", KnowledgeBaseID: "kb1", EvidencePackageID: "pkg-1",
			ProjectionType: ProjectionTypeRelation, Status: RelationExtracting, ACLVersion: 1,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := db.Create(&run).Error; err != nil {
			t.Fatalf("seed run: %v", err)
		}
		leaseKey := run.ID + ":" + StageFinalize
		if claimed, err := svc.runtime().Claim(ctx, leaseKey, "projection.relation.finalize", 1); err != nil || !claimed {
			t.Fatalf("claim lease = (%v, %v)", claimed, err)
		}
		// Steal the lease with another worker.
		if err := db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", leaseKey).
			Update("lease_owner", "other-worker").Error; err != nil {
			t.Fatalf("steal lease: %v", err)
		}
		kb := models.KnowledgeBase{ID: "kb1", TenantID: "t1"}
		if err := svc.cancelForSourceChange(ctx, &run, kb, true, "hash-new", leaseKey); !errors.Is(err, pipeline.ErrLeaseLost) {
			t.Fatalf("cancelForSourceChange with lost lease = %v, want ErrLeaseLost", err)
		}
		if err := svc.markRunSupersededFenced(ctx, &run, "stale epoch", leaseKey); !errors.Is(err, pipeline.ErrLeaseLost) {
			t.Fatalf("markRunSupersededFenced with lost lease = %v, want ErrLeaseLost", err)
		}
		var reloaded models.ProjectionRun
		if err := db.First(&reloaded, "id = ?", run.ID).Error; err != nil {
			t.Fatalf("reload run: %v", err)
		}
		if reloaded.Status != RelationExtracting {
			t.Fatalf("stale cancel/supersede mutated run status to %q", reloaded.Status)
		}
	})
}
