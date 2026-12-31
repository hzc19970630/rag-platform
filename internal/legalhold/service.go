package legalhold

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

// Service owns B32 legal holds, tenant/KB retention policies, and asynchronous
// eDiscovery exports.
type Service struct {
	db                  *gorm.DB
	maintenanceDB       *gorm.DB
	authz               *authz.Service
	objects             ObjectStore
	publisher           ExportPublisher
	signingKey          []byte
	verifyKeys          [][]byte
	signingKeyErr       error
	downloadTTL         time.Duration
	exportTTL           time.Duration
	defaultRetDays      int
	maxExportDocs       int
	maxExportAudits     int
	maxExportBundleSize int64
	now                 func() time.Time
	hasLegalHoldsTable  atomic.Bool
	hasRetentionTable   atomic.Bool
	hasExportsTable     atomic.Bool
	hasDocVersionsTable atomic.Bool
	hasDocumentsTable   atomic.Bool
	hasTableAssetsTable atomic.Bool
}

// SetMaintenanceDB configures the BYPASSRLS handle used for cross-tenant
// retention-policy discovery, eDiscovery expiry sweeps, and unrecognized-prefix
// fail-closed hold checks.
func (s *Service) SetMaintenanceDB(db *gorm.DB) {
	if s != nil {
		s.maintenanceDB = db
	}
}

func (s *Service) maintDB() *gorm.DB {
	if s != nil && s.maintenanceDB != nil {
		return s.maintenanceDB
	}
	return s.db
}

const (
	sqlInBatchSize              = 500
	defaultMaxExportAuditEvents = 10000
)

func (s *Service) maxExportAuditEvents() int {
	if s != nil && s.maxExportAudits > 0 {
		return s.maxExportAudits
	}
	return defaultMaxExportAuditEvents
}

var (
	errSameApproverDenied = errors.New("dual-control release requires a different approver")
	// ErrDownloadSigningKeyRequired is returned when RequireExplicitDownloadSigningKey
	// is enabled and no explicit DownloadSigningKey was supplied.
	ErrDownloadSigningKeyRequired = errors.New("legalhold: explicit download signing key is required")
	// ErrExportBundleTooLarge is returned when an eDiscovery export archive exceeds
	// the configured MaxExportBundleBytes disk safety budget.
	ErrExportBundleTooLarge = errors.New("legalhold: ediscovery export bundle exceeds maximum size limit")
)

func (s *Service) contextDB(ctx context.Context) *gorm.DB {
	if s == nil || s.db == nil {
		if tx := tenantdb.TxFrom(ctx); tx != nil {
			return tx.WithContext(ctx)
		}
		return nil
	}
	return tenantdb.FromContext(ctx, s.db)
}

func (s *Service) hasTable(db *gorm.DB, cached *atomic.Bool, model any) bool {
	if s == nil || db == nil {
		return false
	}
	if cached.Load() {
		return true
	}
	if db.Migrator().HasTable(model) {
		cached.Store(true)
		return true
	}
	return false
}

func forEachBatch(ids []string, size int, fn func(batch []string) error) error {
	if size <= 0 {
		size = sqlInBatchSize
	}
	for start := 0; start < len(ids); start += size {
		end := start + size
		if end > len(ids) {
			end = len(ids)
		}
		if err := fn(ids[start:end]); err != nil {
			return err
		}
	}
	return nil
}

// ValidateOptions checks static configuration invariants for legalhold.Service.
func ValidateOptions(opts Options) error {
	if opts.RequireExplicitDownloadSigningKey && strings.TrimSpace(opts.DownloadSigningKey) == "" {
		return ErrDownloadSigningKeyRequired
	}
	return nil
}

// NewServiceChecked validates opts before constructing Service, failing closed
// when RequireExplicitDownloadSigningKey is set without a signing key.
func NewServiceChecked(db *gorm.DB, authorization *authz.Service, objects ObjectStore, publisher ExportPublisher, opts Options) (*Service, error) {
	if err := ValidateOptions(opts); err != nil {
		return nil, err
	}
	svc := NewService(db, authorization, objects, publisher, opts)
	if svc.signingKeyErr != nil {
		return nil, svc.signingKeyErr
	}
	return svc, nil
}

func NewService(db *gorm.DB, authorization *authz.Service, objects ObjectStore, publisher ExportPublisher, opts Options) *Service {
	downloadTTL := opts.DownloadTTL
	if downloadTTL <= 0 {
		downloadTTL = DefaultDownloadTTL
	}
	exportTTL := opts.ExportTTL
	if exportTTL <= 0 {
		exportTTL = DefaultExportTTL
	}
	defaultRetDays := opts.DefaultRetDays
	if defaultRetDays <= 0 {
		defaultRetDays = 30
	}
	maxDocs := opts.MaxExportDocs
	if maxDocs <= 0 {
		maxDocs = MaxExportDocuments
	}
	maxBundleBytes := opts.MaxExportBundleBytes
	if maxBundleBytes <= 0 {
		maxBundleBytes = DefaultMaxExportBundleBytes
	}
	signingKey := strings.TrimSpace(opts.DownloadSigningKey)
	var signingKeyBytes []byte
	var signingKeyErr error
	if signingKey == "" {
		if opts.RequireExplicitDownloadSigningKey {
			signingKeyErr = ErrDownloadSigningKeyRequired
		} else {
			buf := make([]byte, 32)
			if _, err := rand.Read(buf); err != nil {
				signingKeyErr = fmt.Errorf("generate download signing key: %w", err)
			} else {
				signingKeyBytes = []byte(hex.EncodeToString(buf))
			}
		}
	} else {
		signingKeyBytes = []byte(signingKey)
	}
	var verifyKeys [][]byte
	seenKeys := make(map[string]struct{}, len(opts.DownloadVerifyKeys)+1)
	if len(signingKeyBytes) > 0 {
		seenKeys[string(signingKeyBytes)] = struct{}{}
	}
	for _, rawKey := range opts.DownloadVerifyKeys {
		k := strings.TrimSpace(rawKey)
		if k == "" {
			continue
		}
		if _, dup := seenKeys[k]; dup {
			continue
		}
		seenKeys[k] = struct{}{}
		verifyKeys = append(verifyKeys, []byte(k))
	}
	return &Service{
		db:                  db,
		authz:               authorization,
		objects:             objects,
		publisher:           publisher,
		signingKey:          signingKeyBytes,
		verifyKeys:          verifyKeys,
		signingKeyErr:       signingKeyErr,
		downloadTTL:         downloadTTL,
		exportTTL:           exportTTL,
		defaultRetDays:      defaultRetDays,
		maxExportDocs:       maxDocs,
		maxExportBundleSize: maxBundleBytes,
		now:                 time.Now,
	}
}

// SigningKeyError reports any configuration error preventing download token
// signing (for example missing DownloadSigningKey when RequireExplicitDownloadSigningKey
// is enabled).
func (s *Service) SigningKeyError() error {
	if s == nil {
		return ErrDownloadSigningKeyRequired
	}
	return s.signingKeyErr
}

func (s *Service) currentTime() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// CreateHold creates a tenant-, knowledge-base-, document-, or version-scoped
// legal hold. Only session-authenticated tenant operators may place holds.
func (s *Service) CreateHold(ctx context.Context, principal authz.Principal, input CreateHoldInput) (HoldView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return HoldView{}, err
	}
	scopeType := strings.ToLower(strings.TrimSpace(input.ScopeType))
	scopeID := strings.TrimSpace(input.ScopeID)
	caseNumber := strings.TrimSpace(input.CaseNumber)
	reason := strings.TrimSpace(input.Reason)
	custodian := strings.TrimSpace(input.Custodian)
	if caseNumber == "" || len(caseNumber) > 128 {
		return HoldView{}, apperror.Invalidf("caseNumber is required and must be at most 128 characters")
	}
	if reason == "" {
		return HoldView{}, apperror.Invalidf("reason is required")
	}
	now := s.currentTime()
	startsAt := now
	if input.StartsAt != nil && !input.StartsAt.IsZero() {
		startsAt = input.StartsAt.UTC()
	}
	var endsAt *time.Time
	if input.EndsAt != nil && !input.EndsAt.IsZero() {
		end := input.EndsAt.UTC()
		if !end.After(startsAt) {
			return HoldView{}, apperror.Invalidf("endsAt must be after startsAt")
		}
		endsAt = &end
	}

	resolvedKBID := ""
	switch scopeType {
	case ScopeTenant:
		scopeID = ""
	case ScopeKnowledgeBase:
		if scopeID == "" {
			return HoldView{}, apperror.Invalidf("scopeId is required for knowledge_base scope")
		}
		var kb models.KnowledgeBase
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", scopeID).First(&kb).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return HoldView{}, apperror.ErrNotFound
			}
			return HoldView{}, fmt.Errorf("validate hold knowledge base: %w", err)
		}
		resolvedKBID = kb.ID
	case ScopeDocument:
		if scopeID == "" {
			return HoldView{}, apperror.Invalidf("scopeId is required for document scope")
		}
		var doc models.Document
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", scopeID).First(&doc).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return HoldView{}, apperror.ErrNotFound
			}
			return HoldView{}, fmt.Errorf("validate hold document: %w", err)
		}
		resolvedKBID = doc.KnowledgeBaseID
	case ScopeDocumentVersion:
		if scopeID == "" {
			return HoldView{}, apperror.Invalidf("scopeId is required for document_version scope")
		}
		var ver models.DocumentVersion
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", scopeID).First(&ver).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return HoldView{}, apperror.ErrNotFound
			}
			return HoldView{}, fmt.Errorf("validate hold document version: %w", err)
		}
		resolvedKBID = ver.KnowledgeBaseID
	default:
		return HoldView{}, apperror.Invalidf("scopeType must be tenant, knowledge_base, document or document_version")
	}

	dualControl := false
	if input.DualControl != nil {
		dualControl = *input.DualControl
	} else {
		policy, err := s.resolvePolicyForKB(ctx, principal.TenantID, resolvedKBID)
		if err != nil {
			return HoldView{}, err
		}
		dualControl = policy.DualControlRelease
	}

	id, err := newComplianceID("lh")
	if err != nil {
		return HoldView{}, err
	}
	row := models.LegalHold{
		ID:          id,
		TenantID:    principal.TenantID,
		ScopeType:   scopeType,
		ScopeID:     scopeID,
		CaseNumber:  caseNumber,
		Reason:      reason,
		Custodian:   custodian,
		CreatedBy:   principal.SubjectID,
		StartsAt:    startsAt,
		EndsAt:      endsAt,
		Status:      HoldStatusActive,
		DualControl: dualControl,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := tx.Create(&row).Error; err != nil {
			return fmt.Errorf("create legal hold: %w", err)
		}
		return recordAuditTx(tx, principal, "legal_hold_created", "legal_hold", row.ID, true,
			fmt.Sprintf("case=%s;scope=%s:%s;custodian=%s;dualControl=%t", caseNumber, scopeType, scopeID, custodian, dualControl))
	})
	if err != nil {
		return HoldView{}, err
	}
	return toHoldView(row, now), nil
}

// ListHolds returns tenant-scoped legal holds with optional status/case filter.
func (s *Service) ListHolds(ctx context.Context, principal authz.Principal, status, caseNumber string) ([]HoldView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return nil, err
	}
	var rows []models.LegalHold
	query := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID)
	if trimmed := strings.ToUpper(strings.TrimSpace(status)); trimmed != "" {
		query = query.Where("status = ?", trimmed)
	}
	if trimmed := strings.TrimSpace(caseNumber); trimmed != "" {
		query = query.Where("case_number = ?", trimmed)
	}
	if err := query.Order("created_at DESC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list legal holds: %w", err)
	}
	now := s.currentTime()
	views := make([]HoldView, 0, len(rows))
	for _, row := range rows {
		views = append(views, toHoldView(row, now))
	}
	return views, nil
}

// GetHold loads one tenant-scoped legal hold.
func (s *Service) GetHold(ctx context.Context, principal authz.Principal, holdID string) (HoldView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return HoldView{}, err
	}
	var row models.LegalHold
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", holdID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return HoldView{}, apperror.ErrNotFound
		}
		return HoldView{}, fmt.Errorf("load legal hold: %w", err)
	}
	return toHoldView(row, s.currentTime()), nil
}

// ReleaseHold releases a legal hold (single-control or two-person approval when
// dual_control is enabled). While RELEASE_PENDING, the hold stays enforced.
func (s *Service) ReleaseHold(ctx context.Context, principal authz.Principal, holdID string, input ReleaseHoldInput) (HoldView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return HoldView{}, err
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" {
		return HoldView{}, apperror.Invalidf("release reason is required")
	}
	now := s.currentTime()
	var row models.LegalHold
	err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", holdID).First(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return fmt.Errorf("load legal hold: %w", err)
		}
		if row.Status == HoldStatusReleased {
			return fmt.Errorf("%w: legal hold is already released", apperror.ErrConflict)
		}
		if row.DualControl && row.Status == HoldStatusActive {
			requestedBy := principal.SubjectID
			res := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.LegalHold{}).
				Where("id = ? AND status = ?", row.ID, HoldStatusActive).
				Updates(map[string]any{
					"status":                 HoldStatusReleasePending,
					"release_requested_by":   &requestedBy,
					"release_requested_at":   &now,
					"release_request_reason": reason,
					"updated_at":             now,
				})
			if res.Error != nil {
				return fmt.Errorf("request dual-control release: %w", res.Error)
			}
			if res.RowsAffected == 0 {
				return fmt.Errorf("%w: legal hold state changed concurrently", apperror.ErrConflict)
			}
			row.Status = HoldStatusReleasePending
			row.ReleaseRequestedBy = &requestedBy
			row.ReleaseRequestedAt = &now
			row.ReleaseRequestReason = reason
			row.UpdatedAt = now
			return recordAuditTx(tx, principal, "legal_hold_release_requested", "legal_hold", row.ID, true,
				fmt.Sprintf("case=%s;reason=%s", row.CaseNumber, reason))
		}
		if row.DualControl && row.Status == HoldStatusReleasePending &&
			row.ReleaseRequestedBy != nil && *row.ReleaseRequestedBy == principal.SubjectID {
			return errSameApproverDenied
		}

		releasedBy := principal.SubjectID
		updateQuery := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.LegalHold{}).
			Where("id = ? AND status = ?", row.ID, row.Status)
		if row.DualControl && row.Status == HoldStatusReleasePending {
			updateQuery = updateQuery.Where("(release_requested_by IS NULL OR release_requested_by <> ?)", principal.SubjectID)
		}
		res := updateQuery.Updates(map[string]any{
			"status":         HoldStatusReleased,
			"released_by":    &releasedBy,
			"released_at":    &now,
			"release_reason": reason,
			"updated_at":     now,
		})
		if res.Error != nil {
			return fmt.Errorf("release legal hold: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("%w: legal hold state changed concurrently", apperror.ErrConflict)
		}
		row.Status = HoldStatusReleased
		row.ReleasedBy = &releasedBy
		row.ReleasedAt = &now
		row.ReleaseReason = reason
		row.UpdatedAt = now
		return recordAuditTx(tx, principal, "legal_hold_released", "legal_hold", row.ID, true,
			fmt.Sprintf("case=%s;reason=%s;dualControl=%t", row.CaseNumber, reason, row.DualControl))
	})
	if errors.Is(err, errSameApproverDenied) {
		_ = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
			return recordAuditTx(tx, principal, "legal_hold_released", "legal_hold", row.ID, false,
				fmt.Sprintf("dual_control_same_approver_denied;case=%s", row.CaseNumber))
		})
		return HoldView{}, fmt.Errorf("%w: dual-control release requires approval by a different administrator", apperror.ErrForbidden)
	}
	if err != nil {
		return HoldView{}, err
	}
	return toHoldView(row, now), nil
}

func (s *Service) requireOperator(ctx context.Context, principal authz.Principal) error {
	if s.authz != nil {
		return s.authz.RequireTenantOperator(ctx, principal)
	}
	_, err := authz.CheckTenantAdminSession(ctx, s.db, principal, "owner", "admin")
	return err
}

func matchFromHold(hold models.LegalHold) *HoldMatch {
	return &HoldMatch{
		HoldID:     hold.ID,
		CaseNumber: hold.CaseNumber,
		ScopeType:  hold.ScopeType,
		CreatedBy:  hold.CreatedBy,
	}
}

func toHoldView(row models.LegalHold, now time.Time) HoldView {
	effective := (row.Status == HoldStatusActive || row.Status == HoldStatusReleasePending) &&
		!row.StartsAt.After(now) &&
		(row.EndsAt == nil || row.EndsAt.After(now))
	requestedBy := ""
	if row.ReleaseRequestedBy != nil {
		requestedBy = *row.ReleaseRequestedBy
	}
	releasedBy := ""
	if row.ReleasedBy != nil {
		releasedBy = *row.ReleasedBy
	}
	return HoldView{
		ID:                   row.ID,
		TenantID:             row.TenantID,
		ScopeType:            row.ScopeType,
		ScopeID:              row.ScopeID,
		CaseNumber:           row.CaseNumber,
		Reason:               row.Reason,
		Custodian:            row.Custodian,
		CreatedBy:            row.CreatedBy,
		StartsAt:             row.StartsAt,
		EndsAt:               row.EndsAt,
		Status:               row.Status,
		EffectiveActive:      effective,
		DualControl:          row.DualControl,
		ReleaseRequestedBy:   requestedBy,
		ReleaseRequestedAt:   row.ReleaseRequestedAt,
		ReleaseRequestReason: row.ReleaseRequestReason,
		ReleasedBy:           releasedBy,
		ReleasedAt:           row.ReleasedAt,
		ReleaseReason:        row.ReleaseReason,
		CreatedAt:            row.CreatedAt,
		UpdatedAt:            row.UpdatedAt,
	}
}

func recordAuditTx(tx *gorm.DB, principal authz.Principal, action, resourceType, resourceID string, allowed bool, reason string) error {
	return tx.Create(&models.AuditLog{
		TenantID:     principal.TenantID,
		ActorID:      principal.SubjectID,
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Allowed:      allowed,
		Reason:       reason,
		RequestID:    principal.RequestID,
		IPAddress:    principal.IPAddress,
		UserAgent:    principal.UserAgent,
	}).Error
}

func newComplianceID(prefix string) (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate %s id: %w", prefix, err)
	}
	return prefix + "-" + hex.EncodeToString(buf), nil
}
