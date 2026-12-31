package quality

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openQualityDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+filepath.Join(t.TempDir(), "quality.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&models.Conversation{}, &models.Message{}, &models.RetrievalFeedback{}, &models.RetrievalEvalRun{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	conversation := models.Conversation{ID: "conv-1", TenantID: "tenant-1", KnowledgeBaseID: "kb-1", UserID: "user-1", CreatedAt: now, UpdatedAt: now}
	if err := db.Create(&conversation).Error; err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	message := models.Message{
		ID: "msg-1", ConversationID: "conv-1", TenantID: "tenant-1", KnowledgeBaseID: "kb-1",
		UserID: "user-1", RequestID: "req-1", Role: "assistant", Status: "DELIVERING",
		Content: "answer", CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&message).Error; err != nil {
		t.Fatalf("create message: %v", err)
	}
	return db
}

func TestRatingUpdatesOneRowAndClickIsIdempotent(t *testing.T) {
	db := openQualityDB(t)
	service := NewService(db)
	principal := authz.Principal{SubjectID: "user-1", TenantID: "tenant-1"}
	ctx := context.Background()

	if _, err := service.Submit(ctx, principal, "conv-1", "msg-1", SubmitInput{Kind: KindHelpful}); err != nil {
		t.Fatalf("submit helpful: %v", err)
	}
	if _, err := service.Submit(ctx, principal, "conv-1", "msg-1", SubmitInput{Kind: KindUnhelpful}); err != nil {
		t.Fatalf("submit unhelpful: %v", err)
	}
	var ratings int64
	if err := db.Model(&models.RetrievalFeedback{}).Where("kind IN ?", []string{KindHelpful, KindUnhelpful}).Count(&ratings).Error; err != nil {
		t.Fatalf("count ratings: %v", err)
	}
	if ratings != 1 {
		t.Fatalf("expected one rating row, got %d", ratings)
	}

	for i := 0; i < 2; i++ {
		if _, err := service.Submit(ctx, principal, "conv-1", "msg-1", SubmitInput{Kind: KindCitationClick, ChunkID: "chunk-1"}); err != nil {
			t.Fatalf("submit click %d: %v", i, err)
		}
	}
	var clicks int64
	if err := db.Model(&models.RetrievalFeedback{}).Where("kind = ?", KindCitationClick).Count(&clicks).Error; err != nil {
		t.Fatalf("count clicks: %v", err)
	}
	if clicks != 1 {
		t.Fatalf("expected one click row, got %d", clicks)
	}

	summary, err := service.Summary(ctx, "tenant-1", "kb-1", time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if summary.Helpful != 0 || summary.Unhelpful != 1 || summary.CitationClicks != 1 || summary.Messages != 1 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if summary.HelpfulRate != 0 {
		t.Fatalf("helpful rate = %v, want 0", summary.HelpfulRate)
	}
}

func TestFeedbackRejectsAnotherTenant(t *testing.T) {
	db := openQualityDB(t)
	service := NewService(db)
	_, err := service.Submit(context.Background(), authz.Principal{SubjectID: "user-1", TenantID: "tenant-2"}, "conv-1", "msg-1", SubmitInput{Kind: KindHelpful})
	if !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
}

func TestFeedbackRejectsUserMessageAndUnknownKind(t *testing.T) {
	db := openQualityDB(t)
	service := NewService(db)
	principal := authz.Principal{SubjectID: "user-1", TenantID: "tenant-1"}
	if _, err := service.Submit(context.Background(), principal, "conv-1", "msg-1", SubmitInput{Kind: "thumbs"}); err == nil {
		t.Fatal("expected invalid kind")
	}
	if _, err := service.Submit(context.Background(), principal, "conv-1", "missing", SubmitInput{Kind: KindHelpful}); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("expected not found for missing message, got %v", err)
	}
}

func TestEvalRunMarksRegressionAgainstPreviousRun(t *testing.T) {
	db := openQualityDB(t)
	service := NewService(db)
	ctx := context.Background()
	first, err := service.RecordEvalRun(ctx, "tenant-1", EvalRunInput{
		Kind: "m3", KnowledgeBaseID: "kb-1", Status: EvalStatusPassed,
		Metrics: map[string]float64{"documentHitRate": 0.92, "citationAccuracy": 1},
		Report:  []byte(`{"schemaVersion":"test"}`),
	})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if first.Status != EvalStatusPassed {
		t.Fatalf("first status = %s", first.Status)
	}
	second, err := service.RecordEvalRun(ctx, "tenant-1", EvalRunInput{
		Kind: "m3", KnowledgeBaseID: "kb-1", Status: EvalStatusPassed,
		Metrics: map[string]float64{"documentHitRate": 0.80, "citationAccuracy": 1},
		Report:  []byte(`{"schemaVersion":"test"}`),
	})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if second.Status != EvalStatusRegressed {
		t.Fatalf("second status = %s, want regressed", second.Status)
	}
	summary, err := service.Summary(ctx, "tenant-1", "kb-1", time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if summary.QualityStatus != EvalStatusRegressed || summary.LatestEval == nil {
		t.Fatalf("unexpected quality summary: %+v", summary)
	}
}

func TestRequireRecentEvalBlocksUntilAReportExists(t *testing.T) {
	db := openQualityDB(t)
	service := NewService(db)
	ctx := context.Background()
	if err := service.RequireRecentEval(ctx, "tenant-1", "kb-1"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("expected conflict without an eval run, got %v", err)
	}
	if _, err := service.RecordEvalRun(ctx, "tenant-1", EvalRunInput{
		Kind: "m3", KnowledgeBaseID: "kb-1", Status: EvalStatusPassed,
		Metrics: map[string]float64{"documentHitRate": 0.9}, Report: []byte(`{}`),
	}); err != nil {
		t.Fatalf("record eval run: %v", err)
	}
	if err := service.RequireRecentEval(ctx, "tenant-1", "kb-1"); err != nil {
		t.Fatalf("recent run must satisfy the gate: %v", err)
	}
}

func TestRequireRecentEvalRejectsFailedAndRegressedRuns(t *testing.T) {
	db := openQualityDB(t)
	service := NewService(db)
	ctx := context.Background()

	// A failed evaluation run must NOT satisfy the high-risk config change gate.
	if _, err := service.RecordEvalRun(ctx, "tenant-1", EvalRunInput{
		Kind: "m3", KnowledgeBaseID: "kb-1", Status: EvalStatusFailed,
		Metrics: map[string]float64{"documentHitRate": 0.4}, Report: []byte(`{}`),
	}); err != nil {
		t.Fatalf("record failed eval: %v", err)
	}
	if err := service.RequireRecentEval(ctx, "tenant-1", "kb-1"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("failed eval run must not pass gate, got %v", err)
	}

	// A regressed evaluation run (seeded directly as the only recent run) must NOT satisfy the gate.
	now := time.Now().UTC()
	if err := db.Create(&models.RetrievalEvalRun{
		ID: "eval-regressed", TenantID: "tenant-1", KnowledgeBaseID: "kb-2", Kind: "m3",
		Status: EvalStatusRegressed, Metrics: `{"documentHitRate":0.6}`, Report: `{}`, CreatedAt: now.Add(-3 * time.Hour),
	}).Error; err != nil {
		t.Fatalf("seed regressed eval: %v", err)
	}
	if err := service.RequireRecentEval(ctx, "tenant-1", "kb-2"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("regressed eval run must not pass gate, got %v", err)
	}

	// Only a newer passed evaluation run unlocks the gate.
	passedRun, err := service.RecordEvalRun(ctx, "tenant-1", EvalRunInput{
		Kind: "m3", KnowledgeBaseID: "kb-2", Status: EvalStatusPassed,
		Metrics: map[string]float64{"documentHitRate": 0.95}, Report: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("record passed eval: %v", err)
	}
	if err := service.RequireRecentEval(ctx, "tenant-1", "kb-2"); err != nil {
		t.Fatalf("passed eval run must satisfy the gate: %v", err)
	}

	// A newer regressed run MUST close the gate even when an older passed run
	// exists in the 7-day window!
	if err := db.Model(&models.RetrievalEvalRun{}).Where("id = ?", passedRun.ID).
		Update("created_at", now.Add(-time.Hour)).Error; err != nil {
		t.Fatalf("age passed kb-2 run: %v", err)
	}
	regressed, err := service.RecordEvalRun(ctx, "tenant-1", EvalRunInput{
		Kind: "m3", KnowledgeBaseID: "kb-2", Status: EvalStatusPassed,
		Metrics: map[string]float64{"documentHitRate": 0.70}, Report: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("record regressed eval: %v", err)
	}
	if regressed.Status != EvalStatusRegressed {
		t.Fatalf("expected regression status, got %q", regressed.Status)
	}
	if err := service.RequireRecentEval(ctx, "tenant-1", "kb-2"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("newer regressed eval must close gate despite older passed run, got %v", err)
	}

	// Likewise, a newer failed run after an older passed run MUST close the gate.
	if err := db.Create(&models.RetrievalEvalRun{
		ID: "eval-kb3-passed", TenantID: "tenant-1", KnowledgeBaseID: "kb-3", Kind: "m3",
		Status: EvalStatusPassed, Metrics: `{"documentHitRate":0.95}`, Report: `{}`, CreatedAt: now.Add(-time.Hour),
	}).Error; err != nil {
		t.Fatalf("seed older passed eval: %v", err)
	}
	if _, err := service.RecordEvalRun(ctx, "tenant-1", EvalRunInput{
		Kind: "m3", KnowledgeBaseID: "kb-3", Status: EvalStatusFailed,
		Metrics: map[string]float64{"documentHitRate": 0.40}, Report: []byte(`{}`),
	}); err != nil {
		t.Fatalf("record newer failed eval: %v", err)
	}
	if err := service.RequireRecentEval(ctx, "tenant-1", "kb-3"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("newer failed eval must close gate despite older passed run, got %v", err)
	}
}

func TestEvalRunRefusalRateHigherIsBetterAndRejectsNonFiniteMetrics(t *testing.T) {
	db := openQualityDB(t)
	service := NewService(db)
	ctx := context.Background()

	// refusalRate measures the fraction of expectRefusal (unanswerable) cases
	// that were correctly refused (higher is better, target >= 1.0).
	baseline, err := service.RecordEvalRun(ctx, "tenant-1", EvalRunInput{
		Kind: "m3", KnowledgeBaseID: "kb-refusal", Status: EvalStatusPassed,
		Metrics: map[string]float64{"refusalRate": 1.0, "documentHitRate": 0.92},
		Report:  []byte(`{}`),
	})
	if err != nil || baseline.Status != EvalStatusPassed {
		t.Fatalf("baseline = (%+v, %v)", baseline, err)
	}

	// Dropping refusalRate from 1.0 -> 0.83 (unanswerable questions answered
	// instead of refused) MUST be marked regressed.
	regressed, err := service.RecordEvalRun(ctx, "tenant-1", EvalRunInput{
		Kind: "m3", KnowledgeBaseID: "kb-refusal", Status: EvalStatusPassed,
		Metrics: map[string]float64{"refusalRate": 0.83, "documentHitRate": 0.92},
		Report:  []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("record regressed refusalRate: %v", err)
	}
	if regressed.Status != EvalStatusRegressed {
		t.Fatalf("dropped refusalRate status = %q, want %q", regressed.Status, EvalStatusRegressed)
	}

	// Recovering refusalRate from 0.83 -> 1.0 MUST pass cleanly.
	recovered, err := service.RecordEvalRun(ctx, "tenant-1", EvalRunInput{
		Kind: "m3", KnowledgeBaseID: "kb-refusal", Status: EvalStatusPassed,
		Metrics: map[string]float64{"refusalRate": 1.0, "documentHitRate": 0.92},
		Report:  []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("record recovered refusalRate: %v", err)
	}
	if recovered.Status != EvalStatusPassed {
		t.Fatalf("recovered refusalRate status = %q, want %q", recovered.Status, EvalStatusPassed)
	}

	// Non-finite metrics must be rejected as validation errors.
	if _, err := service.RecordEvalRun(ctx, "tenant-1", EvalRunInput{
		Kind: "m3", KnowledgeBaseID: "kb-refusal", Status: EvalStatusPassed,
		Metrics: map[string]float64{"documentHitRate": math.NaN()},
		Report:  []byte(`{}`),
	}); err == nil {
		t.Fatal("expected NaN metric to be rejected")
	}
	if _, err := service.RecordEvalRun(ctx, "tenant-1", EvalRunInput{
		Kind: "m3", KnowledgeBaseID: "kb-refusal", Status: EvalStatusPassed,
		Metrics: map[string]float64{"documentHitRate": math.Inf(1)},
		Report:  []byte(`{}`),
	}); err == nil {
		t.Fatal("expected Inf metric to be rejected")
	}
}

func TestRequireRecentEvalTenantWideIgnoresSingleKBEvals(t *testing.T) {
	db := openQualityDB(t)
	service := NewService(db)
	ctx := context.Background()
	now := time.Now().UTC()

	// 1. A passed single-KB eval MUST NOT bypass a tenant-wide check (knowledgeBaseID == "").
	if err := db.Create(&models.RetrievalEvalRun{
		ID: "eval-kb1-pass", TenantID: "tenant-1", KnowledgeBaseID: "kb-1", Kind: "m3",
		Status: EvalStatusPassed, Metrics: `{"documentHitRate":0.95}`, Report: `{}`, CreatedAt: now.Add(-2 * time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed kb-1 passed eval: %v", err)
	}
	if err := service.RequireRecentEval(ctx, "tenant-1", ""); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("single-KB passed eval bypassed tenant-wide RequireRecentEval: got %v, want ErrConflict", err)
	}
	if err := service.RequireRecentEval(ctx, "tenant-1", "kb-1"); err != nil {
		t.Fatalf("kb-1 eval must still satisfy kb-1 check: %v", err)
	}

	// 2. A newer failed/regressed single-KB eval MUST NOT DoS a tenant-wide check
	//    when a recent tenant-wide passed eval exists.
	if err := db.Create(&models.RetrievalEvalRun{
		ID: "eval-tenant-pass", TenantID: "tenant-1", KnowledgeBaseID: "", Kind: "m3",
		Status: EvalStatusPassed, Metrics: `{"documentHitRate":0.92}`, Report: `{}`, CreatedAt: now.Add(-time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed tenant-wide passed eval: %v", err)
	}
	if err := db.Create(&models.RetrievalEvalRun{
		ID: "eval-kb1-fail", TenantID: "tenant-1", KnowledgeBaseID: "kb-1", Kind: "m3",
		Status: EvalStatusFailed, Metrics: `{"documentHitRate":0.30}`, Report: `{}`, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed kb-1 failed eval: %v", err)
	}
	if err := service.RequireRecentEval(ctx, "tenant-1", ""); err != nil {
		t.Fatalf("single-KB failed eval DoSed tenant-wide RequireRecentEval: %v", err)
	}
	if err := service.RequireRecentEval(ctx, "tenant-1", "kb-1"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("kb-1 check must still fail on newer kb-1 failure, got %v", err)
	}
	if err := service.RequireRecentEval(ctx, "tenant-1", "kb-2"); err != nil {
		t.Fatalf("kb-2 check must still pass via tenant-wide eval, got %v", err)
	}
}
