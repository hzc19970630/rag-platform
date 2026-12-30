package accessreview

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

// Service owns B33 access review campaigns, hygiene findings, immediate
// revocations, and tenant-scoped permission exports.
type Service struct {
	db                *gorm.DB
	authz             *authz.Service
	now               func() time.Time
	hasFolderACLTable atomic.Bool
	hasSCIMTokenTable atomic.Bool
	hasSourceACLTable atomic.Bool
	hasSCIMGroupTable atomic.Bool
}

const sqlInBatchSize = 500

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

func summarizeCampaignsTx(tx *gorm.DB, tenantID string, campaignIDs []string) (map[string]CampaignSummary, error) {
	summaries := make(map[string]CampaignSummary, len(campaignIDs))
	if len(campaignIDs) == 0 {
		return summaries, nil
	}
	const riskExpr = "CASE WHEN risk_flags IS NOT NULL AND CAST(risk_flags AS TEXT) NOT IN ('', '[]', 'null') THEN 1 ELSE 0 END"
	err := forEachBatch(campaignIDs, sqlInBatchSize, func(batch []string) error {
		var rows []struct {
			CampaignID string
			Decision   string
			HasRisk    int
			Count      int
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.AccessReviewItem{}).
			Select("campaign_id, decision, "+riskExpr+" AS has_risk, COUNT(*) AS count").
			Where("campaign_id IN ?", batch).
			Group("campaign_id, decision, " + riskExpr).
			Scan(&rows).Error; err != nil {
			return fmt.Errorf("aggregate campaign item summaries: %w", err)
		}
		for _, row := range rows {
			s := summaries[row.CampaignID]
			s.TotalItems += row.Count
			switch row.Decision {
			case DecisionConfirmed:
				s.ConfirmedItems += row.Count
			case DecisionRevoked:
				s.RevokedItems += row.Count
			case DecisionException:
				s.ExceptionItems += row.Count
			default:
				s.PendingItems += row.Count
			}
			if row.HasRisk == 1 {
				s.RiskItems += row.Count
			}
			summaries[row.CampaignID] = s
		}
		return nil
	})
	return summaries, err
}

func NewService(db *gorm.DB, authorization *authz.Service) *Service {
	return &Service{db: db, authz: authorization, now: time.Now}
}

func (s *Service) currentTime() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// Findings returns the tenant's read-only stale/over-privileged hygiene
// checklist without mutating or auto-revoking any grants.
func (s *Service) Findings(ctx context.Context, principal authz.Principal, inactiveDays int) (FindingsReport, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return FindingsReport{}, err
	}
	days := normalizeStaleDays(inactiveDays)
	now := s.currentTime()
	state, err := s.loadTenantAccessState(ctx, principal.TenantID, now.Add(-time.Duration(days)*24*time.Hour))
	if err != nil {
		return FindingsReport{}, err
	}
	findings, _ := computeFindings(principal.TenantID, state, now, days)
	return FindingsReport{
		TenantID:     principal.TenantID,
		GeneratedAt:  now,
		InactiveDays: days,
		Findings:     findings,
	}, nil
}

// CreateCampaign creates a tenant- or knowledge-base-scoped review campaign and
// captures an immutable point-in-time snapshot of every in-scope grant.
func (s *Service) CreateCampaign(ctx context.Context, principal authz.Principal, input CreateCampaignInput) (CampaignView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return CampaignView{}, err
	}
	name := strings.TrimSpace(input.Name)
	if name == "" || len(name) > 255 {
		return CampaignView{}, apperror.Invalidf("name is required and must be at most 255 characters")
	}
	scopeType := strings.ToLower(strings.TrimSpace(input.ScopeType))
	if scopeType == "" {
		scopeType = ScopeTenant
	}
	scopeID := strings.TrimSpace(input.ScopeID)
	switch scopeType {
	case ScopeTenant:
		scopeID = ""
	case ScopeKnowledgeBase:
		if scopeID == "" {
			return CampaignView{}, apperror.Invalidf("scopeId is required when scopeType is knowledge_base")
		}
	default:
		return CampaignView{}, apperror.Invalidf("scopeType must be tenant or knowledge_base")
	}
	cycle := normalizeCycle(input.Cycle)
	if cycle == "" {
		return CampaignView{}, apperror.Invalidf("cycle must be one_time, monthly, quarterly, semiannual or annual")
	}
	now := s.currentTime()
	if input.DueAt.IsZero() || !input.DueAt.After(now) {
		return CampaignView{}, apperror.Invalidf("dueAt must be in the future")
	}
	staleDays := normalizeStaleDays(input.StaleDays)
	reviewerID := strings.TrimSpace(input.ReviewerID)
	if reviewerID == "" {
		reviewerID = principal.SubjectID
	}

	state, err := s.loadTenantAccessState(ctx, principal.TenantID, now.Add(-time.Duration(staleDays)*24*time.Hour))
	if err != nil {
		return CampaignView{}, err
	}
	if _, ok := state.memberByUser[reviewerID]; !ok {
		return CampaignView{}, apperror.Invalidf("reviewerId must be an active member of this tenant")
	}
	if scopeType == ScopeKnowledgeBase {
		if _, ok := state.kbByID[scopeID]; !ok {
			return CampaignView{}, apperror.ErrNotFound
		}
	}
	_, flagsBySubject := computeFindings(principal.TenantID, state, now, staleDays)

	campaignID, err := newReviewID("arc")
	if err != nil {
		return CampaignView{}, err
	}
	campaign := models.AccessReviewCampaign{
		ID:          campaignID,
		TenantID:    principal.TenantID,
		Name:        name,
		Description: strings.TrimSpace(input.Description),
		ScopeType:   scopeType,
		ScopeID:     scopeID,
		Cycle:       cycle,
		ReviewerID:  reviewerID,
		DueAt:       input.DueAt.UTC(),
		StaleDays:   staleDays,
		Status:      CampaignStatusOpen,
		CreatedBy:   principal.SubjectID,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	items, err := buildSnapshotItems(campaign, state, flagsBySubject, now)
	if err != nil {
		return CampaignView{}, err
	}

	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := tx.Create(&campaign).Error; err != nil {
			return fmt.Errorf("create access review campaign: %w", err)
		}
		if len(items) > 0 {
			if err := tx.CreateInBatches(&items, 200).Error; err != nil {
				return fmt.Errorf("create access review items: %w", err)
			}
		}
		return recordAuditTx(tx, principal, "access_review_created", "access_review", campaign.ID, true,
			fmt.Sprintf("scope=%s:%s;cycle=%s;reviewer=%s;items=%d", scopeType, scopeID, cycle, reviewerID, len(items)))
	})
	if err != nil {
		return CampaignView{}, err
	}
	return toCampaignView(campaign, summarizeItems(items)), nil
}

// ListCampaigns returns all campaigns for tenant operators, or only campaigns
// assigned to the caller when the caller is a non-admin assigned reviewer.
func (s *Service) ListCampaigns(ctx context.Context, principal authz.Principal, status string) ([]CampaignView, error) {
	if err := requireSession(principal); err != nil {
		return nil, err
	}
	isOperator, err := s.isTenantOperator(ctx, principal)
	if err != nil {
		return nil, err
	}
	trimmedStatus := strings.ToUpper(strings.TrimSpace(status))
	var campaigns []models.AccessReviewCampaign
	var summaries map[string]CampaignSummary
	hasAnyAssigned := isOperator
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		query := tenantdb.MustScoped(tx, principal.TenantID)
		if !isOperator {
			query = query.Where("reviewer_id = ?", principal.SubjectID)
		}
		if trimmedStatus != "" {
			query = query.Where("status = ?", trimmedStatus)
		}
		if err := query.Order("created_at DESC").Limit(200).Find(&campaigns).Error; err != nil {
			return fmt.Errorf("list access review campaigns: %w", err)
		}
		if len(campaigns) == 0 {
			if !isOperator && trimmedStatus != "" {
				var anyCount int64
				if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.AccessReviewCampaign{}).
					Where("reviewer_id = ?", principal.SubjectID).
					Limit(1).
					Count(&anyCount).Error; err != nil {
					return fmt.Errorf("check reviewer assignments: %w", err)
				}
				hasAnyAssigned = anyCount > 0
			}
			return nil
		}
		hasAnyAssigned = true
		campaignIDs := make([]string, 0, len(campaigns))
		for _, campaign := range campaigns {
			campaignIDs = append(campaignIDs, campaign.ID)
		}
		summaries, err = summarizeCampaignsTx(tx, principal.TenantID, campaignIDs)
		return err
	})
	if err != nil {
		return nil, err
	}
	if !hasAnyAssigned {
		// Non-admins without assigned campaigns cannot probe the tenant surface.
		return nil, apperror.ErrForbidden
	}
	views := make([]CampaignView, 0, len(campaigns))
	for _, campaign := range campaigns {
		views = append(views, toCampaignView(campaign, summaries[campaign.ID]))
	}
	return views, nil
}

// GetCampaign loads one campaign and its items for operators or its assigned reviewer.
func (s *Service) GetCampaign(ctx context.Context, principal authz.Principal, campaignID string) (CampaignView, []ReviewItemView, error) {
	campaign, err := s.loadAuthorizedCampaign(ctx, principal, campaignID, false)
	if err != nil {
		return CampaignView{}, nil, err
	}
	var items []models.AccessReviewItem
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("campaign_id = ?", campaign.ID).
		Order("created_at ASC, id ASC").
		Find(&items).Error; err != nil {
		return CampaignView{}, nil, fmt.Errorf("list access review items: %w", err)
	}
	views := make([]ReviewItemView, 0, len(items))
	for _, item := range items {
		views = append(views, toReviewItemView(item))
	}
	return toCampaignView(campaign, summarizeItems(items)), views, nil
}

// DecideItem records a confirm, revoke or exception decision on one review item.
// Revocations take effect immediately (revision bump + session/key revocation).
func (s *Service) DecideItem(ctx context.Context, principal authz.Principal, campaignID, itemID string, input DecideItemInput) (ReviewItemView, error) {
	campaign, err := s.loadAuthorizedCampaign(ctx, principal, campaignID, false)
	if err != nil {
		return ReviewItemView{}, err
	}
	if campaign.Status != CampaignStatusOpen {
		return ReviewItemView{}, fmt.Errorf("%w: campaign is %s", apperror.ErrConflict, campaign.Status)
	}
	decision, err := normalizeDecision(input.Decision)
	if err != nil {
		return ReviewItemView{}, err
	}
	reason := strings.TrimSpace(input.Reason)
	now := s.currentTime()
	var exceptionExpiry *time.Time
	if decision == DecisionException {
		if reason == "" {
			return ReviewItemView{}, apperror.Invalidf("reason is required when marking an exception")
		}
		if input.ExceptionExpiresAt == nil || !input.ExceptionExpiresAt.After(now) {
			return ReviewItemView{}, apperror.Invalidf("exceptionExpiresAt must be a future timestamp")
		}
		exp := input.ExceptionExpiresAt.UTC()
		exceptionExpiry = &exp
	}

	var updated models.AccessReviewItem
	shouldBumpRevision := false
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		var liveCampaign models.AccessReviewCampaign
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", campaign.ID).First(&liveCampaign).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return fmt.Errorf("reload access review campaign: %w", err)
		}
		if liveCampaign.Status != CampaignStatusOpen {
			return fmt.Errorf("%w: campaign is %s", apperror.ErrConflict, liveCampaign.Status)
		}
		var item models.AccessReviewItem
		if err := tenantdb.MustScoped(tx, principal.TenantID).
			Where("campaign_id = ? AND id = ?", campaign.ID, itemID).
			First(&item).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return fmt.Errorf("load access review item: %w", err)
		}
		if item.Decision == DecisionRevoked && decision != DecisionRevoked {
			return fmt.Errorf("%w: revoked item cannot be reverted", apperror.ErrConflict)
		}
		if decision == DecisionRevoked && item.Decision != DecisionRevoked {
			if err := s.executeRevocationTx(ctx, tx, principal, item, now); err != nil {
				return err
			}
			shouldBumpRevision = true
		}
		decidedBy := principal.SubjectID
		updates := map[string]any{
			"decision":             decision,
			"decision_reason":      reason,
			"exception_expires_at": exceptionExpiry,
			"decided_by":           &decidedBy,
			"decided_at":           &now,
			"updated_at":           now,
		}
		updateQuery := tenantdb.MustScoped(tx, principal.TenantID).
			Model(&models.AccessReviewItem{}).
			Where("campaign_id = ? AND id = ?", campaign.ID, item.ID)
		if decision != DecisionRevoked {
			updateQuery = updateQuery.Where("decision <> ?", DecisionRevoked)
		}
		res := updateQuery.Updates(updates)
		if res.Error != nil {
			return fmt.Errorf("update access review item: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("%w: review item changed concurrently", apperror.ErrConflict)
		}
		item.Decision = decision
		item.DecisionReason = reason
		item.ExceptionExpiresAt = exceptionExpiry
		item.DecidedBy = &decidedBy
		item.DecidedAt = &now
		item.UpdatedAt = now
		updated = item

		auditAction := "access_review_confirmed"
		if decision == DecisionRevoked {
			auditAction = "access_review_revoked"
		} else if decision == DecisionException {
			auditAction = "access_review_exception"
		}
		auditReason := fmt.Sprintf("campaign=%s;subject=%s:%s;decision=%s", campaign.ID, item.SubjectType, item.SubjectID, decision)
		if reason != "" {
			auditReason += ";reason=" + reason
		}
		if exceptionExpiry != nil {
			auditReason += ";expiresAt=" + exceptionExpiry.Format(time.RFC3339)
		}
		return recordAuditTx(tx, principal, auditAction, "access_review_item", item.ID, true, auditReason)
	})
	if err != nil {
		return ReviewItemView{}, err
	}
	if shouldBumpRevision && s.authz != nil {
		if err := s.authz.BumpRevision(ctx, principal.TenantID); err != nil {
			return ReviewItemView{}, fmt.Errorf("bump authorization revision: %w", err)
		}
	}
	return toReviewItemView(updated), nil
}

// CompleteCampaign closes an OPEN campaign once every item has a decision.
func (s *Service) CompleteCampaign(ctx context.Context, principal authz.Principal, campaignID string) (CampaignView, error) {
	campaign, err := s.loadAuthorizedCampaign(ctx, principal, campaignID, false)
	if err != nil {
		return CampaignView{}, err
	}
	if campaign.Status != CampaignStatusOpen {
		return CampaignView{}, fmt.Errorf("%w: campaign is already %s", apperror.ErrConflict, campaign.Status)
	}
	var summary CampaignSummary
	now := s.currentTime()
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		summaries, sumErr := summarizeCampaignsTx(tx, principal.TenantID, []string{campaign.ID})
		if sumErr != nil {
			return sumErr
		}
		summary = summaries[campaign.ID]
		if summary.PendingItems > 0 {
			return fmt.Errorf("%w: %d review item(s) are still pending", apperror.ErrConflict, summary.PendingItems)
		}
		completedBy := principal.SubjectID
		res := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.AccessReviewCampaign{}).
			Where("id = ? AND status = ?", campaign.ID, CampaignStatusOpen).
			Updates(map[string]any{
				"status":       CampaignStatusCompleted,
				"completed_by": &completedBy,
				"completed_at": &now,
				"updated_at":   now,
			})
		if res.Error != nil {
			return fmt.Errorf("complete campaign: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("%w: campaign is no longer open", apperror.ErrConflict)
		}
		campaign.Status = CampaignStatusCompleted
		campaign.CompletedBy = &completedBy
		campaign.CompletedAt = &now
		campaign.UpdatedAt = now
		return recordAuditTx(tx, principal, "access_review_completed", "access_review", campaign.ID, true,
			fmt.Sprintf("confirmed=%d;revoked=%d;exception=%d", summary.ConfirmedItems, summary.RevokedItems, summary.ExceptionItems))
	})
	if err != nil {
		return CampaignView{}, err
	}
	return toCampaignView(campaign, summary), nil
}

// CancelCampaign cancels an OPEN campaign without revoking undecided items.
func (s *Service) CancelCampaign(ctx context.Context, principal authz.Principal, campaignID string) (CampaignView, error) {
	campaign, err := s.loadAuthorizedCampaign(ctx, principal, campaignID, true)
	if err != nil {
		return CampaignView{}, err
	}
	if campaign.Status != CampaignStatusOpen {
		return CampaignView{}, fmt.Errorf("%w: campaign is already %s", apperror.ErrConflict, campaign.Status)
	}
	var summary CampaignSummary
	now := s.currentTime()
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		summaries, sumErr := summarizeCampaignsTx(tx, principal.TenantID, []string{campaign.ID})
		if sumErr != nil {
			return sumErr
		}
		summary = summaries[campaign.ID]
		res := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.AccessReviewCampaign{}).
			Where("id = ? AND status = ?", campaign.ID, CampaignStatusOpen).
			Updates(map[string]any{"status": CampaignStatusCancelled, "updated_at": now})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("%w: campaign is no longer open", apperror.ErrConflict)
		}
		campaign.Status = CampaignStatusCancelled
		campaign.UpdatedAt = now
		return recordAuditTx(tx, principal, "access_review_cancelled", "access_review", campaign.ID, true, "campaign_cancelled")
	})
	if err != nil {
		return CampaignView{}, err
	}
	return toCampaignView(campaign, summary), nil
}

func actorTenantRoleTx(tx *gorm.DB, principal authz.Principal) (string, error) {
	var actor models.Membership
	if err := tenantdb.MustScoped(tx, principal.TenantID).
		Where("user_id = ?", principal.SubjectID).
		First(&actor).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", apperror.ErrForbidden
		}
		return "", fmt.Errorf("load actor membership: %w", err)
	}
	return strings.ToLower(strings.TrimSpace(actor.Role)), nil
}

func (s *Service) executeRevocationTx(ctx context.Context, tx *gorm.DB, principal authz.Principal, item models.AccessReviewItem, now time.Time) error {
	switch item.SubjectType {
	case SubjectTenantMember:
		var target models.Membership
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("user_id = ?", item.SubjectID).First(&target).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return fmt.Errorf("load membership for revocation: %w", err)
		}
		targetRole := strings.ToLower(strings.TrimSpace(target.Role))
		if targetRole == "owner" || targetRole == "admin" {
			actorRole, err := actorTenantRoleTx(tx, principal)
			if err != nil {
				return err
			}
			if targetRole == "owner" {
				if actorRole != "owner" {
					return apperror.ErrForbidden
				}
				if err := persistence.LockResourceXact(tx, "membership:"+principal.TenantID, persistence.DefaultXactLockTimeout); err != nil {
					return fmt.Errorf("lock tenant memberships: %w", err)
				}
				var ownerCount int64
				if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Membership{}).Where("role = ?", "owner").Count(&ownerCount).Error; err != nil {
					return err
				}
				if ownerCount <= 1 {
					return fmt.Errorf("%w: the last tenant owner cannot be revoked", apperror.ErrConflict)
				}
			} else if actorRole != "owner" && actorRole != "admin" {
				return apperror.ErrForbidden
			}
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("user_id = ?", item.SubjectID).Delete(&models.Membership{}).Error; err != nil {
			return fmt.Errorf("revoke tenant membership: %w", err)
		}
		if err := tx.Where("user_id = ? AND knowledge_base_id IN (SELECT id FROM knowledge_bases WHERE tenant_id = ?)", item.SubjectID, principal.TenantID).
			Delete(&models.KnowledgeBaseMember{}).Error; err != nil {
			return fmt.Errorf("revoke kb memberships: %w", err)
		}
		if tx.Migrator().HasTable(&models.DepartmentMember{}) {
			if err := tenantdb.MustScoped(tx, principal.TenantID).Where("user_id = ?", item.SubjectID).Delete(&models.DepartmentMember{}).Error; err != nil {
				return fmt.Errorf("revoke department memberships: %w", err)
			}
		}
		if s.hasTable(tx, &s.hasSCIMGroupTable, &models.SCIMGroupMember{}) {
			if err := tenantdb.MustScoped(tx, principal.TenantID).Where("user_id = ?", item.SubjectID).Delete(&models.SCIMGroupMember{}).Error; err != nil {
				return fmt.Errorf("revoke scim group memberships: %w", err)
			}
		}
		if s.hasTable(tx, &s.hasFolderACLTable, &models.FolderACLEntry{}) {
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Where("(principal_type = ? OR principal_type = '') AND (principal_id = ? OR user_id = ?)", models.FolderACLPrincipalUser, item.SubjectID, item.SubjectID).
				Delete(&models.FolderACLEntry{}).Error; err != nil {
				return fmt.Errorf("revoke folder acls: %w", err)
			}
		}
		if s.hasTable(tx, &s.hasSourceACLTable, &models.DocumentSourceACL{}) {
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Where("principal_type = ? AND principal_id = ?", models.FolderACLPrincipalUser, item.SubjectID).
				Delete(&models.DocumentSourceACL{}).Error; err != nil {
				return fmt.Errorf("revoke document source acls: %w", err)
			}
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.AuthSession{}).
			Where("user_id = ? AND revoked_at IS NULL", item.SubjectID).
			Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error; err != nil {
			return fmt.Errorf("revoke user sessions: %w", err)
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.APIKey{}).
			Where("created_by = ? AND revoked_at IS NULL", item.SubjectID).
			Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error; err != nil {
			return fmt.Errorf("revoke user api keys: %w", err)
		}
		return nil

	case SubjectKBMember:
		var kb models.KnowledgeBase
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", item.KnowledgeBaseID).First(&kb).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if kb.OwnerID == item.SubjectID {
			return fmt.Errorf("%w: knowledge base owner cannot be revoked without transferring ownership", apperror.ErrConflict)
		}
		if err := tx.Where("knowledge_base_id = ? AND user_id = ?", item.KnowledgeBaseID, item.SubjectID).Delete(&models.KnowledgeBaseMember{}).Error; err != nil {
			return fmt.Errorf("revoke kb member: %w", err)
		}
		return tenantdb.MustScoped(tx, principal.TenantID).Model(&models.KnowledgeBase{}).
			Where("id = ?", item.KnowledgeBaseID).
			UpdateColumn("acl_version", gorm.Expr("acl_version + 1")).Error

	case SubjectFolderACL:
		if s.hasTable(tx, &s.hasFolderACLTable, &models.FolderACLEntry{}) {
			pType, pID := parseFolderACLSubject(item.SubjectID)
			q := tenantdb.MustScoped(tx, principal.TenantID).
				Where("knowledge_base_id = ? AND folder_id = ?", item.KnowledgeBaseID, item.FolderID)
			if pType == models.FolderACLPrincipalUser {
				q = q.Where("(principal_type = ? OR principal_type = '') AND (principal_id = ? OR user_id = ?)", pType, pID, pID)
			} else {
				q = q.Where("principal_type = ? AND principal_id = ?", pType, pID)
			}
			if err := q.Delete(&models.FolderACLEntry{}).Error; err != nil {
				return fmt.Errorf("revoke folder acl: %w", err)
			}
		}
		if item.KnowledgeBaseID != "" {
			if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.KnowledgeBase{}).
				Where("id = ?", item.KnowledgeBaseID).
				UpdateColumn("acl_version", gorm.Expr("acl_version + 1")).Error; err != nil {
				return err
			}
		}
		return nil

	case SubjectAPIKey:
		actorRole, err := actorTenantRoleTx(tx, principal)
		if err != nil {
			return err
		}
		if actorRole != "owner" && actorRole != "admin" {
			return apperror.ErrForbidden
		}
		return tenantdb.MustScoped(tx, principal.TenantID).Model(&models.APIKey{}).
			Where("id = ? AND revoked_at IS NULL", item.SubjectID).
			Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error

	case SubjectSCIMToken:
		actorRole, err := actorTenantRoleTx(tx, principal)
		if err != nil {
			return err
		}
		if actorRole != "owner" && actorRole != "admin" {
			return apperror.ErrForbidden
		}
		if !s.hasTable(tx, &s.hasSCIMTokenTable, &models.SCIMToken{}) {
			return nil
		}
		return tenantdb.MustScoped(tx, principal.TenantID).Model(&models.SCIMToken{}).
			Where("id = ? AND revoked_at IS NULL", item.SubjectID).
			Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error
	default:
		return apperror.Invalidf("unsupported review subject type %q", item.SubjectType)
	}
}

func (s *Service) requireOperator(ctx context.Context, principal authz.Principal) error {
	if err := requireSession(principal); err != nil {
		return err
	}
	if s.authz != nil {
		return s.authz.RequireTenantOperator(ctx, principal)
	}
	ok, err := s.isTenantOperator(ctx, principal)
	if err != nil {
		return err
	}
	if !ok {
		return apperror.ErrForbidden
	}
	return nil
}

func (s *Service) isTenantOperator(ctx context.Context, principal authz.Principal) (bool, error) {
	if err := requireSession(principal); err != nil {
		return false, err
	}
	var membership models.Membership
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("user_id = ?", principal.SubjectID).
		First(&membership).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("check tenant role: %w", err)
	}
	return membership.Role == "owner" || membership.Role == "admin", nil
}

func (s *Service) loadAuthorizedCampaign(ctx context.Context, principal authz.Principal, campaignID string, operatorOnly bool) (models.AccessReviewCampaign, error) {
	if err := requireSession(principal); err != nil {
		return models.AccessReviewCampaign{}, err
	}
	isOperator, err := s.isTenantOperator(ctx, principal)
	if err != nil {
		return models.AccessReviewCampaign{}, err
	}
	if operatorOnly && !isOperator {
		return models.AccessReviewCampaign{}, apperror.ErrForbidden
	}
	var campaign models.AccessReviewCampaign
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("id = ?", campaignID).
		First(&campaign).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if !isOperator {
				return models.AccessReviewCampaign{}, apperror.ErrForbidden
			}
			return models.AccessReviewCampaign{}, apperror.ErrNotFound
		}
		return models.AccessReviewCampaign{}, fmt.Errorf("load access review campaign: %w", err)
	}
	if !isOperator && campaign.ReviewerID != principal.SubjectID {
		return models.AccessReviewCampaign{}, apperror.ErrForbidden
	}
	return campaign, nil
}

func buildSnapshotItems(campaign models.AccessReviewCampaign, state *tenantAccessState, flagsBySubject map[string][]string, now time.Time) ([]models.AccessReviewItem, error) {
	items := make([]models.AccessReviewItem, 0, len(state.members)+len(state.kbMembers)+len(state.folderACLs)+len(state.apiKeys)+len(state.scimTokens))
	appendItem := func(subjectType, subjectID, subjectLabel, kbID, folderID, role string, snapshot ItemSnapshot, riskFlags []string) error {
		id, err := newReviewID("ari")
		if err != nil {
			return err
		}
		snapJSON, _ := json.Marshal(snapshot)
		if riskFlags == nil {
			riskFlags = []string{}
		}
		flagsJSON, _ := json.Marshal(riskFlags)
		items = append(items, models.AccessReviewItem{
			ID:              id,
			TenantID:        campaign.TenantID,
			CampaignID:      campaign.ID,
			SubjectType:     subjectType,
			SubjectID:       subjectID,
			SubjectLabel:    subjectLabel,
			KnowledgeBaseID: kbID,
			FolderID:        folderID,
			GrantedRole:     role,
			SnapshotJSON:    string(snapJSON),
			RiskFlags:       string(flagsJSON),
			Decision:        DecisionPending,
			CreatedAt:       now,
			UpdatedAt:       now,
		})
		return nil
	}

	if campaign.ScopeType == ScopeTenant {
		for _, member := range state.members {
			user := state.users[member.UserID]
			var lastSeen *time.Time
			if seen, ok := state.lastSeen[member.UserID]; ok {
				seenCopy := seen
				lastSeen = &seenCopy
			}
			snap := ItemSnapshot{
				Email:       user.Email,
				DisplayName: user.DisplayName,
				LastSeenAt:  lastSeen,
			}
			if err := appendItem(SubjectTenantMember, member.UserID, userLabel(user, member.UserID), "", "", member.Role, snap, flagsBySubject[SubjectTenantMember+":"+member.UserID]); err != nil {
				return nil, err
			}
		}
	}

	for _, member := range state.kbMembers {
		if campaign.ScopeType == ScopeKnowledgeBase && member.KnowledgeBaseID != campaign.ScopeID {
			continue
		}
		kb := state.kbByID[member.KnowledgeBaseID]
		user := state.users[member.UserID]
		snap := ItemSnapshot{
			Email:             user.Email,
			DisplayName:       user.DisplayName,
			KnowledgeBaseName: kb.Name,
			IsOwner:           kb.OwnerID == member.UserID,
		}
		if err := appendItem(SubjectKBMember, member.UserID, userLabel(user, member.UserID), member.KnowledgeBaseID, "", member.Role, snap, nil); err != nil {
			return nil, err
		}
	}

	for _, entry := range state.folderACLs {
		if campaign.ScopeType == ScopeKnowledgeBase && entry.KnowledgeBaseID != campaign.ScopeID {
			continue
		}
		kb := state.kbByID[entry.KnowledgeBaseID]
		folder := state.foldersByID[entry.FolderID]
		pType := entry.EffectivePrincipalType()
		pID := entry.EffectivePrincipalID()
		subjectID := pID
		label := pType + ":" + pID
		email := ""
		displayName := label
		if pType == models.FolderACLPrincipalUser {
			user := state.users[pID]
			label = userLabel(user, pID)
			email = user.Email
			displayName = user.DisplayName
		} else {
			subjectID = pType + ":" + pID
		}
		snap := ItemSnapshot{
			Email:             email,
			DisplayName:       displayName,
			KnowledgeBaseName: kb.Name,
			FolderName:        folder.Name,
			FolderPath:        folder.Path,
		}
		if err := appendItem(SubjectFolderACL, subjectID, label, entry.KnowledgeBaseID, entry.FolderID, entry.Role, snap, nil); err != nil {
			return nil, err
		}
	}

	for _, key := range state.apiKeys {
		if key.RevokedAt != nil {
			continue
		}
		kbIDs := decodeStringSlice(key.KnowledgeBaseIDs)
		if campaign.ScopeType == ScopeKnowledgeBase && len(kbIDs) > 0 && !slices.Contains(kbIDs, campaign.ScopeID) {
			continue
		}
		status := "active"
		if key.ExpiresAt != nil && !key.ExpiresAt.After(now) {
			status = "expired"
		}
		snap := ItemSnapshot{
			KeyPrefix:          key.KeyPrefix,
			CreatedBy:          key.CreatedBy,
			Capabilities:       decodeStringSlice(key.Capabilities),
			KnowledgeBaseIDs:   kbIDs,
			AllowedMCPTools:    decodeStringSlice(key.AllowedMCPTools),
			RateLimitPerMinute: key.RateLimitPerMinute,
			ExpiresAt:          key.ExpiresAt,
			LastUsedAt:         key.LastUsedAt,
			Status:             status,
		}
		if err := appendItem(SubjectAPIKey, key.ID, fmt.Sprintf("%s (%s)", key.Name, key.KeyPrefix), "", "", "api_key", snap, flagsBySubject[SubjectAPIKey+":"+key.ID]); err != nil {
			return nil, err
		}
	}

	if campaign.ScopeType == ScopeTenant {
		for _, token := range state.scimTokens {
			if token.RevokedAt != nil {
				continue
			}
			status := "active"
			if token.ExpiresAt != nil && !token.ExpiresAt.After(now) {
				status = "expired"
			}
			snap := ItemSnapshot{
				KeyPrefix:  token.TokenPrefix,
				CreatedBy:  token.CreatedBy,
				ExpiresAt:  token.ExpiresAt,
				LastUsedAt: token.LastUsedAt,
				Status:     status,
			}
			if err := appendItem(SubjectSCIMToken, token.ID, fmt.Sprintf("%s (%s)", token.Name, token.TokenPrefix), "", "", "scim_token", snap, nil); err != nil {
				return nil, err
			}
		}
	}

	return items, nil
}

func summarizeItems(items []models.AccessReviewItem) CampaignSummary {
	summary := CampaignSummary{TotalItems: len(items)}
	for _, item := range items {
		switch item.Decision {
		case DecisionConfirmed:
			summary.ConfirmedItems++
		case DecisionRevoked:
			summary.RevokedItems++
		case DecisionException:
			summary.ExceptionItems++
		default:
			summary.PendingItems++
		}
		if len(decodeStringSlice(item.RiskFlags)) > 0 {
			summary.RiskItems++
		}
	}
	return summary
}

func toCampaignView(row models.AccessReviewCampaign, summary CampaignSummary) CampaignView {
	completedBy := ""
	if row.CompletedBy != nil {
		completedBy = *row.CompletedBy
	}
	return CampaignView{
		ID:          row.ID,
		TenantID:    row.TenantID,
		Name:        row.Name,
		Description: row.Description,
		ScopeType:   row.ScopeType,
		ScopeID:     row.ScopeID,
		Cycle:       row.Cycle,
		ReviewerID:  row.ReviewerID,
		DueAt:       row.DueAt,
		StaleDays:   row.StaleDays,
		Status:      row.Status,
		CreatedBy:   row.CreatedBy,
		CompletedBy: completedBy,
		CompletedAt: row.CompletedAt,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
		Summary:     summary,
	}
}

func toReviewItemView(row models.AccessReviewItem) ReviewItemView {
	var snap ItemSnapshot
	_ = json.Unmarshal([]byte(row.SnapshotJSON), &snap)
	decidedBy := ""
	if row.DecidedBy != nil {
		decidedBy = *row.DecidedBy
	}
	return ReviewItemView{
		ID:                 row.ID,
		CampaignID:         row.CampaignID,
		SubjectType:        row.SubjectType,
		SubjectID:          row.SubjectID,
		SubjectLabel:       row.SubjectLabel,
		KnowledgeBaseID:    row.KnowledgeBaseID,
		FolderID:           row.FolderID,
		GrantedRole:        row.GrantedRole,
		Snapshot:           snap,
		RiskFlags:          decodeStringSlice(row.RiskFlags),
		Decision:           row.Decision,
		DecisionReason:     row.DecisionReason,
		ExceptionExpiresAt: row.ExceptionExpiresAt,
		DecidedBy:          decidedBy,
		DecidedAt:          row.DecidedAt,
		CreatedAt:          row.CreatedAt,
		UpdatedAt:          row.UpdatedAt,
	}
}

func requireSession(principal authz.Principal) error {
	if strings.TrimSpace(principal.TenantID) == "" || strings.TrimSpace(principal.SubjectID) == "" {
		return apperror.ErrUnauthenticated
	}
	if principal.CredentialType == "api_key" {
		return apperror.ErrForbidden
	}
	return nil
}

func normalizeStaleDays(days int) int {
	if days <= 0 {
		return DefaultStaleDays
	}
	if days > 3650 {
		return 3650
	}
	return days
}

func normalizeCycle(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", CycleQuarterly:
		return CycleQuarterly
	case CycleOneTime:
		return CycleOneTime
	case CycleMonthly:
		return CycleMonthly
	case CycleSemiannual:
		return CycleSemiannual
	case CycleAnnual:
		return CycleAnnual
	default:
		return ""
	}
}

func normalizeDecision(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "confirm", "confirmed", "approve", "approved":
		return DecisionConfirmed, nil
	case "revoke", "revoked":
		return DecisionRevoked, nil
	case "exception":
		return DecisionException, nil
	default:
		return "", apperror.Invalidf("decision must be confirm, revoke or exception")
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

func parseFolderACLSubject(subjectID string) (string, string) {
	if strings.HasPrefix(subjectID, models.FolderACLPrincipalDepartment+":") {
		return models.FolderACLPrincipalDepartment, strings.TrimPrefix(subjectID, models.FolderACLPrincipalDepartment+":")
	}
	if strings.HasPrefix(subjectID, models.FolderACLPrincipalGroup+":") {
		return models.FolderACLPrincipalGroup, strings.TrimPrefix(subjectID, models.FolderACLPrincipalGroup+":")
	}
	return models.FolderACLPrincipalUser, subjectID
}

func newReviewID(prefix string) (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate %s id: %w", prefix, err)
	}
	return prefix + "-" + hex.EncodeToString(buf), nil
}
