package legalhold

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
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
	authz               *authz.Service
	objects             ObjectStore
	publisher           ExportPublisher
	signingKey          []byte
	downloadTTL         time.Duration
	exportTTL           time.Duration
	defaultRetDays      int
	maxExportDocs       int
	now                 func() time.Time
	hasLegalHoldsTable  atomic.Bool
	hasRetentionTable   atomic.Bool
	hasExportsTable     atomic.Bool
	hasDocVersionsTable atomic.Bool
	hasDocumentsTable   atomic.Bool
}

const sqlInBatchSize = 500

var errSameApproverDenied = errors.New("dual-control release requires a different approver")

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
	signingKey := strings.TrimSpace(opts.DownloadSigningKey)
	if signingKey == "" {
		buf := make([]byte, 32)
		_, _ = rand.Read(buf)
		signingKey = hex.EncodeToString(buf)
	}
	return &Service{
		db:             db,
		authz:          authorization,
		objects:        objects,
		publisher:      publisher,
		signingKey:     []byte(signingKey),
		downloadTTL:    downloadTTL,
		exportTTL:      exportTTL,
		defaultRetDays: defaultRetDays,
		maxExportDocs:  maxDocs,
		now:            time.Now,
	}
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

// ListRetentionPolicies returns the tenant default policy (synthesizing the
// deployment default if none is persisted yet) plus any per-KB overrides.
func (s *Service) ListRetentionPolicies(ctx context.Context, principal authz.Principal) ([]RetentionPolicyView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return nil, err
	}
	var rows []models.RetentionPolicy
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Order("knowledge_base_id ASC").
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list retention policies: %w", err)
	}
	tenantDays := s.defaultRetDays
	tenantAction := ExpiryActionDelete
	hasTenantRow := false
	for _, row := range rows {
		if row.KnowledgeBaseID == "" {
			hasTenantRow = true
			if row.RetentionDays > 0 {
				tenantDays = row.RetentionDays
			}
			if row.ExpiryAction != "" {
				tenantAction = row.ExpiryAction
			}
		}
	}
	views := make([]RetentionPolicyView, 0, len(rows)+1)
	if !hasTenantRow {
		views = append(views, RetentionPolicyView{
			TenantID:               principal.TenantID,
			KnowledgeBaseID:        "",
			RetentionDays:          0,
			EffectiveRetentionDays: s.defaultRetDays,
			ExpiryAction:           ExpiryActionDelete,
			AutoExpireDays:         0,
			DualControlRelease:     false,
			Source:                 "default",
		})
	}
	for _, row := range rows {
		effectiveDays := tenantDays
		if row.RetentionDays > 0 {
			effectiveDays = row.RetentionDays
		}
		action := row.ExpiryAction
		if action == "" {
			action = tenantAction
		}
		source := "tenant"
		if row.KnowledgeBaseID != "" {
			source = "knowledge_base"
		}
		views = append(views, RetentionPolicyView{
			ID:                     row.ID,
			TenantID:               row.TenantID,
			KnowledgeBaseID:        row.KnowledgeBaseID,
			RetentionDays:          row.RetentionDays,
			EffectiveRetentionDays: effectiveDays,
			ExpiryAction:           action,
			AutoExpireDays:         row.AutoExpireDays,
			DualControlRelease:     row.DualControlRelease,
			Source:                 source,
			UpdatedBy:              row.UpdatedBy,
			UpdatedAt:              row.UpdatedAt,
		})
	}
	return views, nil
}

// UpsertRetentionPolicy updates the tenant default (knowledgeBaseId == "") or
// a specific knowledge-base retention policy.
func (s *Service) UpsertRetentionPolicy(ctx context.Context, principal authz.Principal, input RetentionPolicyInput) (RetentionPolicyView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return RetentionPolicyView{}, err
	}
	kbID := strings.TrimSpace(input.KnowledgeBaseID)
	if kbID != "" {
		var kb models.KnowledgeBase
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", kbID).First(&kb).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return RetentionPolicyView{}, apperror.ErrNotFound
			}
			return RetentionPolicyView{}, fmt.Errorf("validate retention policy kb: %w", err)
		}
	}
	if input.RetentionDays < 0 || input.RetentionDays > 36500 {
		return RetentionPolicyView{}, apperror.Invalidf("retentionDays must be between 0 and 36500")
	}
	if input.AutoExpireDays < 0 || input.AutoExpireDays > 36500 {
		return RetentionPolicyView{}, apperror.Invalidf("autoExpireDays must be between 0 and 36500")
	}
	action := strings.ToLower(strings.TrimSpace(input.ExpiryAction))
	if action == "" {
		action = ExpiryActionDelete
	}
	if action != ExpiryActionDelete && action != ExpiryActionKeepMetadataOnly {
		return RetentionPolicyView{}, apperror.Invalidf("expiryAction must be delete or keep_metadata_only")
	}
	now := s.currentTime()
	var saved models.RetentionPolicy
	err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		var existing models.RetentionPolicy
		err := tenantdb.MustScoped(tx, principal.TenantID).Where("knowledge_base_id = ?", kbID).First(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			id, idErr := newComplianceID("rp")
			if idErr != nil {
				return idErr
			}
			saved = models.RetentionPolicy{
				ID:                 id,
				TenantID:           principal.TenantID,
				KnowledgeBaseID:    kbID,
				RetentionDays:      input.RetentionDays,
				ExpiryAction:       action,
				AutoExpireDays:     input.AutoExpireDays,
				DualControlRelease: input.DualControlRelease,
				UpdatedBy:          principal.SubjectID,
				CreatedAt:          now,
				UpdatedAt:          now,
			}
			if err := tx.Create(&saved).Error; err != nil {
				return fmt.Errorf("create retention policy: %w", err)
			}
		} else if err != nil {
			return fmt.Errorf("load retention policy: %w", err)
		} else {
			if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.RetentionPolicy{}).
				Where("id = ?", existing.ID).
				Updates(map[string]any{
					"retention_days":       input.RetentionDays,
					"expiry_action":        action,
					"auto_expire_days":     input.AutoExpireDays,
					"dual_control_release": input.DualControlRelease,
					"updated_by":           principal.SubjectID,
					"updated_at":           now,
				}).Error; err != nil {
				return fmt.Errorf("update retention policy: %w", err)
			}
			existing.RetentionDays = input.RetentionDays
			existing.ExpiryAction = action
			existing.AutoExpireDays = input.AutoExpireDays
			existing.DualControlRelease = input.DualControlRelease
			existing.UpdatedBy = principal.SubjectID
			existing.UpdatedAt = now
			saved = existing
		}
		target := kbID
		if target == "" {
			target = principal.TenantID
		}
		return recordAuditTx(tx, principal, "retention_policy_updated", "retention_policy", target, true,
			fmt.Sprintf("retentionDays=%d;expiryAction=%s;autoExpireDays=%d;dualControl=%t",
				input.RetentionDays, action, input.AutoExpireDays, input.DualControlRelease))
	})
	if err != nil {
		return RetentionPolicyView{}, err
	}
	return s.resolvePolicyForKB(ctx, principal.TenantID, kbID)
}

// ResolveRetention returns the effective retention days and expiry action
// (delete or keep_metadata_only) for a tenant/knowledge base pair.
func (s *Service) ResolveRetention(ctx context.Context, tenantID, knowledgeBaseID string) (int, string, error) {
	policy, err := s.resolvePolicyForKB(ctx, tenantID, knowledgeBaseID)
	if err != nil {
		return s.defaultRetDays, ExpiryActionDelete, err
	}
	return policy.EffectiveRetentionDays, policy.ExpiryAction, nil
}

// ListAutoExpirePolicies returns all persisted policies with auto_expire_days > 0
// across tenants for the worker maintenance sweep. Tenant-level policies carry
// ExcludedKnowledgeBaseIDs for any KB that defines an explicit override policy
// so KB overrides (including auto_expire_days = 0) are never clobbered.
func (s *Service) ListAutoExpirePolicies(ctx context.Context) ([]AutoExpirePolicy, error) {
	if !s.hasTable(s.db, &s.hasRetentionTable, &models.RetentionPolicy{}) {
		return nil, nil
	}
	var rows []models.RetentionPolicy
	if err := tenantdb.Unscoped(s.db.WithContext(ctx), "retention: list auto-expire policies across tenants").
		Order("tenant_id ASC, knowledge_base_id DESC").
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list auto-expire policies: %w", err)
	}
	overriddenKBs := map[string][]string{}
	for _, row := range rows {
		if row.KnowledgeBaseID != "" {
			overriddenKBs[row.TenantID] = append(overriddenKBs[row.TenantID], row.KnowledgeBaseID)
		}
	}
	policies := make([]AutoExpirePolicy, 0, len(rows))
	for _, row := range rows {
		if row.AutoExpireDays <= 0 {
			continue
		}
		action := row.ExpiryAction
		if action == "" {
			action = ExpiryActionDelete
		}
		policy := AutoExpirePolicy{
			TenantID:        row.TenantID,
			KnowledgeBaseID: row.KnowledgeBaseID,
			AutoExpireDays:  row.AutoExpireDays,
			ExpiryAction:    action,
		}
		if row.KnowledgeBaseID == "" && len(overriddenKBs[row.TenantID]) > 0 {
			excluded := append([]string(nil), overriddenKBs[row.TenantID]...)
			sort.Strings(excluded)
			policy.ExcludedKnowledgeBaseIDs = excluded
		}
		policies = append(policies, policy)
	}
	return policies, nil
}

func (s *Service) resolvePolicyForKB(ctx context.Context, tenantID, kbID string) (RetentionPolicyView, error) {
	result := RetentionPolicyView{
		TenantID:               tenantID,
		KnowledgeBaseID:        kbID,
		EffectiveRetentionDays: s.defaultRetDays,
		ExpiryAction:           ExpiryActionDelete,
		Source:                 "default",
	}
	if !s.hasTable(s.db, &s.hasRetentionTable, &models.RetentionPolicy{}) {
		return result, nil
	}
	var rows []models.RetentionPolicy
	query := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID)
	if kbID != "" {
		query = query.Where("knowledge_base_id IN ?", []string{"", kbID})
	} else {
		query = query.Where("knowledge_base_id = ''")
	}
	if err := query.Find(&rows).Error; err != nil {
		return result, fmt.Errorf("resolve retention policy: %w", err)
	}
	var tenantRow, kbRow *models.RetentionPolicy
	for i := range rows {
		if rows[i].KnowledgeBaseID == "" {
			tenantRow = &rows[i]
		} else if rows[i].KnowledgeBaseID == kbID {
			kbRow = &rows[i]
		}
	}
	if tenantRow != nil {
		result.ID = tenantRow.ID
		result.RetentionDays = tenantRow.RetentionDays
		if tenantRow.RetentionDays > 0 {
			result.EffectiveRetentionDays = tenantRow.RetentionDays
		}
		if tenantRow.ExpiryAction != "" {
			result.ExpiryAction = tenantRow.ExpiryAction
		}
		result.AutoExpireDays = tenantRow.AutoExpireDays
		result.DualControlRelease = tenantRow.DualControlRelease
		result.Source = "tenant"
		result.UpdatedBy = tenantRow.UpdatedBy
		result.UpdatedAt = tenantRow.UpdatedAt
	}
	if kbRow != nil {
		result.ID = kbRow.ID
		result.KnowledgeBaseID = kbRow.KnowledgeBaseID
		result.RetentionDays = kbRow.RetentionDays
		if kbRow.RetentionDays > 0 {
			result.EffectiveRetentionDays = kbRow.RetentionDays
		}
		if kbRow.ExpiryAction != "" {
			result.ExpiryAction = kbRow.ExpiryAction
		}
		result.AutoExpireDays = kbRow.AutoExpireDays
		result.DualControlRelease = kbRow.DualControlRelease
		result.Source = "knowledge_base"
		result.UpdatedBy = kbRow.UpdatedBy
		result.UpdatedAt = kbRow.UpdatedAt
	}
	return result, nil
}

// CheckDocumentHold reports whether an active legal hold covers the document or
// any of its versions using a single indexed SQL lookup (LIMIT 1).
func (s *Service) CheckDocumentHold(ctx context.Context, tenantID, knowledgeBaseID, documentID string, versionIDs []string) (*HoldMatch, error) {
	if !s.hasTable(s.db, &s.hasLegalHoldsTable, &models.LegalHold{}) {
		return nil, nil
	}
	now := s.currentTime()
	hasVersionsTable := s.hasTable(s.db, &s.hasDocVersionsTable, &models.DocumentVersion{})
	var holds []models.LegalHold
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		query := activeHoldsOn(tx, tenantID, now)
		switch {
		case len(versionIDs) > 0 && len(versionIDs) <= sqlInBatchSize:
			query = query.Where(
				"(scope_type = ? OR (scope_type = ? AND scope_id = ?) OR (scope_type = ? AND scope_id = ?) OR (scope_type = ? AND scope_id IN ?))",
				ScopeTenant, ScopeKnowledgeBase, knowledgeBaseID, ScopeDocument, documentID, ScopeDocumentVersion, versionIDs,
			)
		case documentID != "" && hasVersionsTable:
			query = query.Where(
				"(scope_type = ? OR (scope_type = ? AND scope_id = ?) OR (scope_type = ? AND scope_id = ?) OR (scope_type = ? AND scope_id IN (SELECT id FROM document_versions WHERE tenant_id = ? AND document_id = ?)))",
				ScopeTenant, ScopeKnowledgeBase, knowledgeBaseID, ScopeDocument, documentID, ScopeDocumentVersion, tenantID, documentID,
			)
		default:
			query = query.Where(
				"(scope_type = ? OR (scope_type = ? AND scope_id = ?) OR (scope_type = ? AND scope_id = ?))",
				ScopeTenant, ScopeKnowledgeBase, knowledgeBaseID, ScopeDocument, documentID,
			)
		}
		if err := query.Limit(1).Find(&holds).Error; err != nil {
			return fmt.Errorf("check document legal hold: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(holds) == 0 {
		return nil, nil
	}
	return matchFromHold(holds[0]), nil
}

// BatchHeldDocumentIDs checks a batch of documents in one O(n) pass and returns
// a map of held documentID -> matching HoldMatch. It short-circuits on tenant
// holds and only queries document_versions for unmatched documents intersected
// with active version-scoped hold IDs.
func (s *Service) BatchHeldDocumentIDs(ctx context.Context, tenantID string, docs []models.Document) (map[string]HoldMatch, error) {
	matched := map[string]HoldMatch{}
	if len(docs) == 0 || !s.hasTable(s.db, &s.hasLegalHoldsTable, &models.LegalHold{}) {
		return matched, nil
	}
	now := s.currentTime()
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		var holds []models.LegalHold
		if err := activeHoldsOn(tx, tenantID, now).Find(&holds).Error; err != nil {
			return fmt.Errorf("batch check legal holds: %w", err)
		}
		if len(holds) == 0 {
			return nil
		}
		var tenantHold *HoldMatch
		kbHolds := map[string]HoldMatch{}
		docHolds := map[string]HoldMatch{}
		versionHolds := map[string]HoldMatch{}
		for _, hold := range holds {
			m := *matchFromHold(hold)
			switch hold.ScopeType {
			case ScopeTenant:
				if tenantHold == nil {
					cp := m
					tenantHold = &cp
				}
			case ScopeKnowledgeBase:
				if _, exists := kbHolds[hold.ScopeID]; !exists {
					kbHolds[hold.ScopeID] = m
				}
			case ScopeDocument:
				if _, exists := docHolds[hold.ScopeID]; !exists {
					docHolds[hold.ScopeID] = m
				}
			case ScopeDocumentVersion:
				if _, exists := versionHolds[hold.ScopeID]; !exists {
					versionHolds[hold.ScopeID] = m
				}
			}
		}
		if tenantHold != nil {
			for _, doc := range docs {
				matched[doc.ID] = *tenantHold
			}
			return nil
		}
		unmatchedDocIDs := make([]string, 0, len(docs))
		for _, doc := range docs {
			if m, ok := kbHolds[doc.KnowledgeBaseID]; ok {
				matched[doc.ID] = m
				continue
			}
			if m, ok := docHolds[doc.ID]; ok {
				matched[doc.ID] = m
				continue
			}
			unmatchedDocIDs = append(unmatchedDocIDs, doc.ID)
		}
		if len(versionHolds) == 0 || len(unmatchedDocIDs) == 0 {
			return nil
		}
		heldVersionIDs := make([]string, 0, len(versionHolds))
		for vid := range versionHolds {
			heldVersionIDs = append(heldVersionIDs, vid)
		}
		return forEachBatch(unmatchedDocIDs, sqlInBatchSize, func(docBatch []string) error {
			return forEachBatch(heldVersionIDs, sqlInBatchSize, func(verBatch []string) error {
				var versions []models.DocumentVersion
				if err := tenantdb.MustScoped(tx, tenantID).
					Select("id, document_id").
					Where("document_id IN ? AND id IN ?", docBatch, verBatch).
					Find(&versions).Error; err != nil {
					return fmt.Errorf("load versions for batch hold check: %w", err)
				}
				for _, ver := range versions {
					if m, ok := versionHolds[ver.ID]; ok {
						if _, already := matched[ver.DocumentID]; !already {
							matched[ver.DocumentID] = m
						}
					}
				}
				return nil
			})
		})
	})
	if err != nil {
		return nil, err
	}
	return matched, nil
}

// CheckKnowledgeBaseHold reports whether an active legal hold covers the
// knowledge base directly or via any document/version inside it.
func (s *Service) CheckKnowledgeBaseHold(ctx context.Context, tenantID, knowledgeBaseID string) (*HoldMatch, error) {
	if !s.hasTable(s.db, &s.hasLegalHoldsTable, &models.LegalHold{}) {
		return nil, nil
	}
	now := s.currentTime()
	var result *HoldMatch
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		var holds []models.LegalHold
		if err := activeHoldsOn(tx, tenantID, now).Find(&holds).Error; err != nil {
			return fmt.Errorf("check knowledge base legal hold: %w", err)
		}
		if len(holds) == 0 {
			return nil
		}
		docScopeHolds := map[string]models.LegalHold{}
		verScopeHolds := map[string]models.LegalHold{}
		for _, hold := range holds {
			switch hold.ScopeType {
			case ScopeTenant:
				result = matchFromHold(hold)
				return nil
			case ScopeKnowledgeBase:
				if hold.ScopeID == knowledgeBaseID {
					result = matchFromHold(hold)
					return nil
				}
			case ScopeDocument:
				docScopeHolds[hold.ScopeID] = hold
			case ScopeDocumentVersion:
				verScopeHolds[hold.ScopeID] = hold
			}
		}
		if len(docScopeHolds) > 0 {
			ids := make([]string, 0, len(docScopeHolds))
			for id := range docScopeHolds {
				ids = append(ids, id)
			}
			if err := forEachBatch(ids, sqlInBatchSize, func(batch []string) error {
				if result != nil {
					return nil
				}
				var matchedDocIDs []string
				if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Document{}).
					Where("knowledge_base_id = ? AND id IN ?", knowledgeBaseID, batch).
					Limit(1).
					Pluck("id", &matchedDocIDs).Error; err != nil {
					return err
				}
				if len(matchedDocIDs) > 0 {
					result = matchFromHold(docScopeHolds[matchedDocIDs[0]])
				}
				return nil
			}); err != nil {
				return err
			}
			if result != nil {
				return nil
			}
		}
		if len(verScopeHolds) > 0 {
			ids := make([]string, 0, len(verScopeHolds))
			for id := range verScopeHolds {
				ids = append(ids, id)
			}
			if err := forEachBatch(ids, sqlInBatchSize, func(batch []string) error {
				if result != nil {
					return nil
				}
				var matchedVerIDs []string
				if err := tenantdb.MustScoped(tx, tenantID).Model(&models.DocumentVersion{}).
					Where("knowledge_base_id = ? AND id IN ?", knowledgeBaseID, batch).
					Limit(1).
					Pluck("id", &matchedVerIDs).Error; err != nil {
					return err
				}
				if len(matchedVerIDs) > 0 {
					result = matchFromHold(verScopeHolds[matchedVerIDs[0]])
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return result, err
}

// RecordBlockedDeletion writes a denied audit_logs record whenever an active
// legal hold stops an API delete, folder delete, KB delete, retention purge, or
// object-store deletion.
func (s *Service) RecordBlockedDeletion(ctx context.Context, tenantID, actorID, action, resourceType, resourceID, requestID, ipAddress, userAgent string, match HoldMatch, source string) {
	s.RecordBlockedDeletions(ctx, tenantID, []BlockedDeletionAudit{{
		ActorID:      actorID,
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		RequestID:    requestID,
		IPAddress:    ipAddress,
		UserAgent:    userAgent,
		Match:        match,
		Source:       source,
	}})
}

// RecordBlockedDeletions records a batch of blocked deletion audit rows for one
// tenant in O(n) batched queries (1 cooldown query + 1 batched insert), avoiding
// per-document audit round trips during retention sweeps.
func (s *Service) RecordBlockedDeletions(ctx context.Context, tenantID string, entries []BlockedDeletionAudit) {
	if s == nil || s.db == nil || strings.TrimSpace(tenantID) == "" || len(entries) == 0 {
		return
	}
	type pendingAudit struct {
		row        models.AuditLog
		dedupeKey  string
		isWorkerOp bool
	}
	prepared := make([]pendingAudit, 0, len(entries))
	workerResourceIDs := make([]string, 0)
	workerIDSeen := map[string]struct{}{}
	for _, entry := range entries {
		actor := strings.TrimSpace(entry.ActorID)
		if actor == "" {
			actor = "system"
		}
		reason := fmt.Sprintf("legal_hold_active:hold=%s;case=%s;scope=%s", entry.Match.HoldID, entry.Match.CaseNumber, entry.Match.ScopeType)
		if entry.Source != "" {
			reason += ";source=" + entry.Source
		}
		isWorker := entry.Source == "retention_worker"
		if isWorker {
			if _, ok := workerIDSeen[entry.ResourceID]; !ok {
				workerIDSeen[entry.ResourceID] = struct{}{}
				workerResourceIDs = append(workerResourceIDs, entry.ResourceID)
			}
		}
		prepared = append(prepared, pendingAudit{
			row: models.AuditLog{
				TenantID:     tenantID,
				ActorID:      actor,
				Action:       entry.Action,
				ResourceType: entry.ResourceType,
				ResourceID:   entry.ResourceID,
				Allowed:      false,
				Reason:       reason,
				RequestID:    entry.RequestID,
				IPAddress:    entry.IPAddress,
				UserAgent:    entry.UserAgent,
			},
			dedupeKey:  entry.Action + "\x00" + entry.ResourceType + "\x00" + entry.ResourceID + "\x00" + reason,
			isWorkerOp: isWorker,
		})
	}
	if len(prepared) == 0 {
		return
	}
	auditCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), tenantID), 5*time.Second)
	defer cancel()
	if err := tenantdb.InTx(auditCtx, s.db, tenantID, func(tx *gorm.DB) error {
		recentKeys := map[string]struct{}{}
		if len(workerResourceIDs) > 0 {
			cutoff := s.currentTime().Add(-10 * time.Minute)
			_ = forEachBatch(workerResourceIDs, sqlInBatchSize, func(batch []string) error {
				var recent []models.AuditLog
				if err := tenantdb.MustScoped(tx, tenantID).
					Select("action, resource_type, resource_id, reason").
					Where("resource_id IN ? AND allowed = ? AND created_at >= ?", batch, false, cutoff).
					Find(&recent).Error; err != nil {
					return err
				}
				for _, r := range recent {
					recentKeys[r.Action+"\x00"+r.ResourceType+"\x00"+r.ResourceID+"\x00"+r.Reason] = struct{}{}
				}
				return nil
			})
		}
		toInsert := make([]models.AuditLog, 0, len(prepared))
		for _, item := range prepared {
			if item.isWorkerOp {
				if _, exists := recentKeys[item.dedupeKey]; exists {
					continue
				}
				recentKeys[item.dedupeKey] = struct{}{}
			}
			toInsert = append(toInsert, item.row)
		}
		if len(toInsert) == 0 {
			return nil
		}
		return tx.CreateInBatches(&toInsert, 200).Error
	}); err != nil {
		slog.Warn("legalhold failed to persist blocked deletion audit",
			"tenant_id", tenantID,
			"count", len(prepared),
			"error", err)
	}
}

func activeHoldsOn(tx *gorm.DB, tenantID string, now time.Time) *gorm.DB {
	return tenantdb.MustScoped(tx, tenantID).
		Where("status IN ? AND starts_at <= ? AND (ends_at IS NULL OR ends_at > ?)",
			[]string{HoldStatusActive, HoldStatusReleasePending}, now, now).
		Order("created_at ASC")
}

func (s *Service) requireOperator(ctx context.Context, principal authz.Principal) error {
	if strings.TrimSpace(principal.TenantID) == "" || strings.TrimSpace(principal.SubjectID) == "" {
		return apperror.ErrUnauthenticated
	}
	if principal.CredentialType == "api_key" {
		return apperror.ErrForbidden
	}
	if s.authz != nil {
		return s.authz.RequireTenantOperator(ctx, principal)
	}
	var membership models.Membership
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("user_id = ?", principal.SubjectID).
		First(&membership).Error; err != nil {
		return apperror.ErrForbidden
	}
	if membership.Role != "owner" && membership.Role != "admin" {
		return apperror.ErrForbidden
	}
	return nil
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
