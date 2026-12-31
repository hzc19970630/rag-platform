package conversation

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// StaleJob is the minimal identity the sweep needs to append a terminal event
// to a job whose worker disappeared.
type StaleJob struct {
	ID        string
	TenantID  string
	UserID    string
	RequestID string
}

// AnswerJobStore is the narrow persistence port for the async answer hand-off.
// It owns the conditional claim, the lease fields and the shared event
// sequence; the service owns every state decision.
type AnswerJobStore interface {
	CreateOrLoad(ctx context.Context, job models.AnswerJob) (models.AnswerJob, bool, error)
	Claim(ctx context.Context, jobID, tenantID string, leaseUntil, now time.Time) (models.AnswerJob, bool, error)
	Exists(ctx context.Context, jobID, tenantID string) (bool, error)
	Load(ctx context.Context, jobID string) (models.AnswerJob, error)
	Update(ctx context.Context, jobID, tenantID string, values map[string]any) error
	SweepStale(ctx context.Context, now time.Time, limit int) ([]StaleJob, error)
	NextSequence(ctx context.Context, jobID, tenantID string) (int, error)
}

type PostgresAnswerJobStore struct {
	db            *gorm.DB
	maintenanceDB *gorm.DB
}

func NewPostgresAnswerJobStore(db *gorm.DB) *PostgresAnswerJobStore {
	return &PostgresAnswerJobStore{db: db}
}

func (s *PostgresAnswerJobStore) SetMaintenanceDB(db *gorm.DB) {
	if s != nil {
		s.maintenanceDB = db
	}
}

func (s *PostgresAnswerJobStore) maintDB() *gorm.DB {
	if s != nil && s.maintenanceDB != nil {
		return s.maintenanceDB
	}
	return s.db
}

func (s *PostgresAnswerJobStore) CreateOrLoad(ctx context.Context, job models.AnswerJob) (models.AnswerJob, bool, error) {
	ctx = tenantdb.WithTenant(ctx, job.TenantID)
	result := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&job)
	if result.Error != nil {
		return models.AnswerJob{}, false, fmt.Errorf("create answer job: %w", result.Error)
	}
	if result.RowsAffected == 1 {
		return job, true, nil
	}
	var existing models.AnswerJob
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), job.TenantID).
		Where("user_id = ? AND conversation_id = ? AND request_id = ?",
			job.UserID, job.ConversationID, job.RequestID).
		First(&existing).Error; err != nil {
		return models.AnswerJob{}, false, fmt.Errorf("load concurrent answer job: %w", err)
	}
	return existing, false, nil
}

// fencedAnswerJobStore is an optional extension on AnswerJobStore providing
// lease-owner-fenced state transitions so a stalled worker cannot overwrite
// terminal states, clobber another worker's lease, or emit post-loss events.
type fencedAnswerJobStore interface {
	UpdateIfOwned(ctx context.Context, jobID, tenantID, leaseOwner string, values map[string]any) (bool, error)
	UpdateNonTerminal(ctx context.Context, jobID, tenantID string, values map[string]any) (bool, error)
	RequeueIfFailed(ctx context.Context, jobID, tenantID string, values map[string]any) (bool, error)
	NextSequenceIfOwned(ctx context.Context, jobID, tenantID, leaseOwner string) (int, bool, error)
	VerifyLease(ctx context.Context, jobID, tenantID, leaseOwner string) (bool, error)
}

// leaseRenewingAnswerJobStore is an optional extension on AnswerJobStore
// allowing a worker to extend its lease while long tool/LLM runs are in flight.
type leaseRenewingAnswerJobStore interface {
	RenewLease(ctx context.Context, jobID, tenantID, leaseOwner string, leaseUntil, now time.Time) (bool, error)
}

// leaseFencedTxStore is an optional extension on AnswerJobStore that locks the
// owned answer_jobs lease row for the duration of a single transaction so
// terminal message, citation, and event persistence cannot race a lease loss.
type leaseFencedTxStore interface {
	WithOwnedLeaseTx(ctx context.Context, jobID, tenantID, leaseOwner string, fn func(txCtx context.Context) error) (bool, error)
}

// cancellableAnswerJobStore is an optional extension on AnswerJobStore that
// supports tenant-scoped request lookup and atomic transition from non-terminal
// states (QUEUED/PENDING/RUNNING) to CANCELLED.
type cancellableAnswerJobStore interface {
	FindByRequest(ctx context.Context, tenantID, userID, requestID string) (models.AnswerJob, bool, error)
	FindByRequestAnyUser(ctx context.Context, tenantID, requestID string) (models.AnswerJob, bool, error)
	CancelNonTerminal(ctx context.Context, jobID, tenantID string, now time.Time) (bool, error)
}

func newClaimToken(jobID string) (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return jobID + ":" + hex.EncodeToString(buf), nil
}

func (s *PostgresAnswerJobStore) Claim(ctx context.Context, jobID, tenantID string, leaseUntil, now time.Time) (models.AnswerJob, bool, error) {
	claimToken, err := newClaimToken(jobID)
	if err != nil {
		return models.AnswerJob{}, false, fmt.Errorf("generate answer job claim token: %w", err)
	}
	var job models.AnswerJob
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tx.Raw(`
			UPDATE answer_jobs
			SET status = ?, attempts = attempts + 1, lease_owner = ?, lease_until = ?, updated_at = ?
			WHERE id = ? AND tenant_id = ?
			  AND (status = ? OR (status = ? AND (lease_until IS NULL OR lease_until < ?)))
			RETURNING id, tenant_id, user_id, conversation_id, request_id, status, attempts,
			          lease_owner, lease_until, next_sequence, scope_json, error_code, created_at, updated_at`,
			AnswerJobRunning, claimToken, leaseUntil, now,
			jobID, tenantID,
			AnswerJobQueued, AnswerJobRunning, now,
		).Scan(&job).Error
	}); err != nil {
		return models.AnswerJob{}, false, fmt.Errorf("claim answer job: %w", err)
	}
	if job.ID == "" {
		return models.AnswerJob{}, false, nil
	}
	return job, true, nil
}

func (s *PostgresAnswerJobStore) Exists(ctx context.Context, jobID, tenantID string) (bool, error) {
	var exists bool
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tx.Raw(
			"SELECT EXISTS (SELECT 1 FROM answer_jobs WHERE id = ? AND tenant_id = ?)",
			jobID, tenantID,
		).Scan(&exists).Error
	}); err != nil {
		return false, fmt.Errorf("probe answer job: %w", err)
	}
	return exists, nil
}

func (s *PostgresAnswerJobStore) Load(ctx context.Context, jobID string) (models.AnswerJob, error) {
	var job models.AnswerJob
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok && tenantID != "" {
		if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
			return tenantdb.MustScoped(tx, tenantID).Where("id = ?", jobID).First(&job).Error
		}); err != nil {
			return models.AnswerJob{}, fmt.Errorf("load answer job %s: %w", jobID, err)
		}
		return job, nil
	}
	if err := s.db.WithContext(ctx).Where("id = ?", jobID).First(&job).Error; err != nil {
		return models.AnswerJob{}, fmt.Errorf("load answer job %s: %w", jobID, err)
	}
	return job, nil
}

func (s *PostgresAnswerJobStore) Update(ctx context.Context, jobID, tenantID string, values map[string]any) error {
	if err := tenantdb.MustScoped(tenantdb.FromContext(ctx, s.db), tenantID).Model(&models.AnswerJob{}).
		Where("id = ?", jobID).Updates(values).Error; err != nil {
		return fmt.Errorf("update answer job %s: %w", jobID, err)
	}
	return nil
}

func (s *PostgresAnswerJobStore) UpdateIfOwned(ctx context.Context, jobID, tenantID, leaseOwner string, values map[string]any) (bool, error) {
	if leaseOwner == "" {
		return false, nil
	}
	res := tenantdb.MustScoped(tenantdb.FromContext(ctx, s.db), tenantID).Model(&models.AnswerJob{}).
		Where("id = ? AND status = ? AND lease_owner = ?", jobID, AnswerJobRunning, leaseOwner).
		Updates(values)
	if res.Error != nil {
		return false, fmt.Errorf("fenced update answer job %s: %w", jobID, res.Error)
	}
	return res.RowsAffected > 0, nil
}

func (s *PostgresAnswerJobStore) UpdateNonTerminal(ctx context.Context, jobID, tenantID string, values map[string]any) (bool, error) {
	now := time.Now()
	res := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.AnswerJob{}).
		Where(
			"id = ? AND status NOT IN ? AND NOT (status = ? AND lease_owner <> '' AND lease_until IS NOT NULL AND lease_until > ?)",
			jobID, []string{AnswerJobCompleted, AnswerJobFailed, AnswerJobCancelled, AnswerTimedOut}, AnswerJobRunning, now,
		).
		Updates(values)
	if res.Error != nil {
		return false, fmt.Errorf("non-terminal update answer job %s: %w", jobID, res.Error)
	}
	return res.RowsAffected > 0, nil
}

func (s *PostgresAnswerJobStore) FindByRequest(ctx context.Context, tenantID, userID, requestID string) (models.AnswerJob, bool, error) {
	var job models.AnswerJob
	err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("user_id = ? AND request_id = ?", userID, requestID).
		Order("created_at DESC, id DESC").
		First(&job).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.AnswerJob{}, false, nil
		}
		return models.AnswerJob{}, false, fmt.Errorf("find answer job by request %s: %w", requestID, err)
	}
	return job, true, nil
}

func (s *PostgresAnswerJobStore) FindByRequestAnyUser(ctx context.Context, tenantID, requestID string) (models.AnswerJob, bool, error) {
	var job models.AnswerJob
	err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("request_id = ?", requestID).
		Order("created_at DESC, id DESC").
		First(&job).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.AnswerJob{}, false, nil
		}
		return models.AnswerJob{}, false, fmt.Errorf("find answer job %s: %w", requestID, err)
	}
	return job, true, nil
}

func (s *PostgresAnswerJobStore) CancelNonTerminal(ctx context.Context, jobID, tenantID string, now time.Time) (bool, error) {
	res := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.AnswerJob{}).
		Where("id = ? AND status NOT IN ?", jobID, []string{
			AnswerJobCompleted, AnswerJobFailed, AnswerJobCancelled, AnswerTimedOut,
		}).
		Updates(map[string]any{
			"status":      AnswerJobCancelled,
			"error_code":  CodeCancelled,
			"lease_owner": "",
			"lease_until": nil,
			"updated_at":  now,
		})
	if res.Error != nil {
		return false, fmt.Errorf("cancel answer job %s: %w", jobID, res.Error)
	}
	return res.RowsAffected > 0, nil
}

func (s *PostgresAnswerJobStore) RequeueIfFailed(ctx context.Context, jobID, tenantID string, values map[string]any) (bool, error) {
	res := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.AnswerJob{}).
		Where("id = ? AND status = ?", jobID, AnswerJobFailed).
		Updates(values)
	if res.Error != nil {
		return false, fmt.Errorf("requeue failed answer job %s: %w", jobID, res.Error)
	}
	return res.RowsAffected > 0, nil
}

func (s *PostgresAnswerJobStore) NextSequenceIfOwned(ctx context.Context, jobID, tenantID, leaseOwner string) (int, bool, error) {
	if leaseOwner == "" {
		return 0, false, nil
	}
	var sequence int
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tx.Raw(
			`UPDATE answer_jobs SET next_sequence = next_sequence + 1, updated_at = ? WHERE id = ? AND tenant_id = ? AND status = ? AND lease_owner = ? RETURNING next_sequence`,
			time.Now(), jobID, tenantID, AnswerJobRunning, leaseOwner,
		).Scan(&sequence).Error
	}); err != nil {
		return 0, false, fmt.Errorf("allocate fenced answer event sequence: %w", err)
	}
	if sequence <= 0 {
		return 0, false, nil
	}
	return sequence, true, nil
}

func (s *PostgresAnswerJobStore) VerifyLease(ctx context.Context, jobID, tenantID, leaseOwner string) (bool, error) {
	if leaseOwner == "" {
		return false, nil
	}
	var owned bool
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tx.Raw(
			"SELECT EXISTS (SELECT 1 FROM answer_jobs WHERE id = ? AND tenant_id = ? AND status = ? AND lease_owner = ?)",
			jobID, tenantID, AnswerJobRunning, leaseOwner,
		).Scan(&owned).Error
	}); err != nil {
		return false, fmt.Errorf("verify answer job lease %s: %w", jobID, err)
	}
	return owned, nil
}

func (s *PostgresAnswerJobStore) RenewLease(ctx context.Context, jobID, tenantID, leaseOwner string, leaseUntil, now time.Time) (bool, error) {
	if leaseOwner == "" {
		return false, nil
	}
	var renewed bool
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		res := tenantdb.MustScoped(tx, tenantID).Model(&models.AnswerJob{}).
			Where("id = ? AND status = ? AND lease_owner = ?", jobID, AnswerJobRunning, leaseOwner).
			Updates(map[string]any{"lease_until": leaseUntil, "updated_at": now})
		if res.Error != nil {
			return fmt.Errorf("renew answer job lease %s: %w", jobID, res.Error)
		}
		renewed = res.RowsAffected > 0
		return nil
	}); err != nil {
		return false, err
	}
	return renewed, nil
}

func (s *PostgresAnswerJobStore) WithOwnedLeaseTx(ctx context.Context, jobID, tenantID, leaseOwner string, fn func(txCtx context.Context) error) (bool, error) {
	if leaseOwner == "" {
		return false, nil
	}
	owned := false
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		var job models.AnswerJob
		q := tenantdb.MustScoped(tx, tenantID)
		if tx.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Where("id = ? AND status = ? AND lease_owner = ?", jobID, AnswerJobRunning, leaseOwner).First(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return fmt.Errorf("lock answer job lease %s: %w", jobID, err)
		}
		owned = true
		txCtx := tenantdb.WithTxTenant(tenantdb.WithTx(ctx, tx), tenantID)
		return fn(txCtx)
	})
	if err != nil {
		return false, err
	}
	return owned, nil
}

func (s *PostgresAnswerJobStore) SweepStale(ctx context.Context, now time.Time, limit int) ([]StaleJob, error) {
	if limit <= 0 {
		return nil, nil
	}
	var rows []StaleJob
	// This sweep is deliberately cross-tenant: it runs in the maintenance loop
	// on the BYPASSRLS role and only touches another tenant's job when its lease
	// has expired. Repeat the expiry predicate on the outer UPDATE so PostgreSQL
	// EvalPlanQual re-checks it after row locking and stays mutually exclusive
	// with a concurrent Claim().
	db := s.maintDB()
	lockClause := ""
	if db.Dialector != nil && db.Dialector.Name() == "postgres" {
		lockClause = "FOR UPDATE SKIP LOCKED"
	}
	err := tenantdb.Unscoped(db.WithContext(ctx), "maintenance: sweep stale answer jobs across tenants").Raw(`
		UPDATE answer_jobs SET status = ?, error_code = ?, lease_owner = '', lease_until = NULL, updated_at = ?
		WHERE status = ? AND lease_until IS NOT NULL AND lease_until < ?
		  AND id IN (
			SELECT id FROM answer_jobs
			WHERE status = ? AND lease_until IS NOT NULL AND lease_until < ?
			ORDER BY lease_until LIMIT ?
			`+lockClause+`
		)
		RETURNING id, tenant_id, user_id, request_id`,
		AnswerJobFailed, CodeWorkerLost, now,
		AnswerJobRunning, now,
		AnswerJobRunning, now, limit).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("sweep stale answer jobs: %w", err)
	}
	return rows, nil
}

func (s *PostgresAnswerJobStore) NextSequence(ctx context.Context, jobID, tenantID string) (int, error) {
	var sequence int
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tx.Raw(
			`UPDATE answer_jobs SET next_sequence = next_sequence + 1, updated_at = ? WHERE id = ? AND tenant_id = ? RETURNING next_sequence`,
			time.Now(), jobID, tenantID,
		).Scan(&sequence).Error
	}); err != nil {
		return 0, fmt.Errorf("allocate answer event sequence: %w", err)
	}
	if sequence <= 0 {
		return 0, fmt.Errorf("allocate answer event sequence: missing answer job %s", jobID)
	}
	return sequence, nil
}
