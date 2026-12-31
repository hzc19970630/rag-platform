package accessreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Service owns B33 access review campaigns, hygiene findings, immediate
// revocations, and tenant-scoped permission exports.
type Service struct {
	db                      *gorm.DB
	authz                   *authz.Service
	now                     func() time.Time
	hasFolderACLTable       atomic.Bool
	hasSCIMTokenTable       atomic.Bool
	hasDeptTable            atomic.Bool
	hasDeptMemberTable      atomic.Bool
	hasSCIMGroupMemberTable atomic.Bool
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
		if err := persistence.LockResourceXact(tx, "access_review_campaign:"+principal.TenantID+":"+campaign.ID, persistence.DefaultXactLockTimeout); err != nil {
			return err
		}
		var liveCampaign models.AccessReviewCampaign
		campaignQuery := tenantdb.MustScoped(tx, principal.TenantID)
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			campaignQuery = campaignQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := campaignQuery.Where("id = ?", campaign.ID).First(&liveCampaign).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return fmt.Errorf("reload access review campaign: %w", err)
		}
		if liveCampaign.Status != CampaignStatusOpen {
			return fmt.Errorf("%w: campaign is %s", apperror.ErrConflict, liveCampaign.Status)
		}
		var item models.AccessReviewItem
		itemQuery := tenantdb.MustScoped(tx, principal.TenantID)
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			itemQuery = itemQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := itemQuery.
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
		if decision == DecisionConfirmed || decision == DecisionException {
			selfOwned, selfErr := s.isSelfAccessItemTx(tx, principal.TenantID, item, principal.SubjectID)
			if selfErr != nil {
				return selfErr
			}
			if selfOwned {
				return fmt.Errorf("%w: reviewers cannot self-approve their own access", apperror.ErrForbidden)
			}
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
		if err := persistence.LockResourceXact(tx, "access_review_campaign:"+principal.TenantID+":"+campaign.ID, persistence.DefaultXactLockTimeout); err != nil {
			return err
		}
		var liveCampaign models.AccessReviewCampaign
		campaignQuery := tenantdb.MustScoped(tx, principal.TenantID)
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			campaignQuery = campaignQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := campaignQuery.Where("id = ?", campaign.ID).First(&liveCampaign).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return fmt.Errorf("reload access review campaign: %w", err)
		}
		if liveCampaign.Status != CampaignStatusOpen {
			return fmt.Errorf("%w: campaign is already %s", apperror.ErrConflict, liveCampaign.Status)
		}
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
		campaign = liveCampaign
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
		if err := persistence.LockResourceXact(tx, "access_review_campaign:"+principal.TenantID+":"+campaign.ID, persistence.DefaultXactLockTimeout); err != nil {
			return err
		}
		var liveCampaign models.AccessReviewCampaign
		campaignQuery := tenantdb.MustScoped(tx, principal.TenantID)
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			campaignQuery = campaignQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := campaignQuery.Where("id = ?", campaign.ID).First(&liveCampaign).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return fmt.Errorf("reload access review campaign: %w", err)
		}
		if liveCampaign.Status != CampaignStatusOpen {
			return fmt.Errorf("%w: campaign is already %s", apperror.ErrConflict, liveCampaign.Status)
		}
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
		campaign = liveCampaign
		campaign.Status = CampaignStatusCancelled
		campaign.UpdatedAt = now
		return recordAuditTx(tx, principal, "access_review_cancelled", "access_review", campaign.ID, true, "campaign_cancelled")
	})
	if err != nil {
		return CampaignView{}, err
	}
	return toCampaignView(campaign, summary), nil
}

func isSelfAccessItem(item models.AccessReviewItem, subjectID string) bool {
	subjectID = strings.TrimSpace(subjectID)
	if subjectID == "" {
		return false
	}
	switch item.SubjectType {
	case SubjectTenantMember, SubjectKBMember:
		return item.SubjectID == subjectID
	case SubjectFolderACL:
		pType, pID := parseFolderACLSubject(item.SubjectID)
		return pType == models.FolderACLPrincipalUser && pID == subjectID
	case SubjectAPIKey, SubjectSCIMToken:
		if item.SubjectID == subjectID {
			return true
		}
		if strings.TrimSpace(item.SnapshotJSON) != "" {
			var snap ItemSnapshot
			if err := json.Unmarshal([]byte(item.SnapshotJSON), &snap); err == nil {
				if strings.TrimSpace(snap.CreatedBy) == subjectID {
					return true
				}
			}
		}
		return false
	default:
		return false
	}
}

func (s *Service) isSelfAccessItemTx(tx *gorm.DB, tenantID string, item models.AccessReviewItem, subjectID string) (bool, error) {
	if isSelfAccessItem(item, subjectID) {
		return true, nil
	}
	subjectID = strings.TrimSpace(subjectID)
	if subjectID == "" {
		return false, nil
	}
	switch item.SubjectType {
	case SubjectFolderACL:
		pType, pID := parseFolderACLSubject(item.SubjectID)
		pID = strings.TrimSpace(pID)
		if pID == "" {
			return false, nil
		}
		switch pType {
		case models.FolderACLPrincipalDepartment:
			if !s.hasTable(tx, &s.hasDeptMemberTable, &models.DepartmentMember{}) {
				return false, nil
			}
			var memberships []models.DepartmentMember
			if err := tenantdb.MustScoped(tx, tenantID).
				Select("department_id").
				Where("user_id = ?", subjectID).
				Find(&memberships).Error; err != nil {
				return false, fmt.Errorf("load reviewer department memberships: %w", err)
			}
			if len(memberships) == 0 {
				return false, nil
			}
			directIDs := make([]string, 0, len(memberships))
			for _, m := range memberships {
				if m.DepartmentID == pID {
					return true, nil
				}
				if m.DepartmentID != "" {
					directIDs = append(directIDs, m.DepartmentID)
				}
			}
			if len(directIDs) == 0 || !s.hasTable(tx, &s.hasDeptTable, &models.Department{}) {
				return false, nil
			}
			var depts []models.Department
			if err := tenantdb.MustScoped(tx, tenantID).
				Select("id", "path").
				Where("id IN ?", directIDs).
				Find(&depts).Error; err != nil {
				return false, fmt.Errorf("load reviewer departments: %w", err)
			}
			for _, dept := range depts {
				for _, seg := range strings.Split(dept.Path, "/") {
					if seg == pID {
						return true, nil
					}
				}
			}
			return false, nil
		case models.FolderACLPrincipalGroup:
			if !s.hasTable(tx, &s.hasSCIMGroupMemberTable, &models.SCIMGroupMember{}) {
				return false, nil
			}
			var count int64
			if err := tenantdb.MustScoped(tx, tenantID).Model(&models.SCIMGroupMember{}).
				Where("group_id = ? AND user_id = ?", pID, subjectID).
				Limit(1).
				Count(&count).Error; err != nil {
				return false, fmt.Errorf("check reviewer scim group membership: %w", err)
			}
			return count > 0, nil
		default:
			return false, nil
		}
	case SubjectAPIKey:
		var row models.APIKey
		if err := tenantdb.MustScoped(tx, tenantID).Select("created_by").Where("id = ?", item.SubjectID).First(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return false, nil
			}
			return false, fmt.Errorf("load api key owner: %w", err)
		}
		return strings.TrimSpace(row.CreatedBy) == subjectID, nil
	case SubjectSCIMToken:
		if !s.hasTable(tx, &s.hasSCIMTokenTable, &models.SCIMToken{}) {
			return false, nil
		}
		var row models.SCIMToken
		if err := tenantdb.MustScoped(tx, tenantID).Select("created_by").Where("id = ?", item.SubjectID).First(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return false, nil
			}
			return false, fmt.Errorf("load scim token owner: %w", err)
		}
		return strings.TrimSpace(row.CreatedBy) == subjectID, nil
	default:
		return false, nil
	}
}

func (s *Service) requireOperator(ctx context.Context, principal authz.Principal) error {
	if s.authz != nil {
		return s.authz.RequireTenantOperator(ctx, principal)
	}
	_, err := authz.CheckTenantAdminSession(ctx, s.db, principal, "owner", "admin")
	return err
}

func (s *Service) isTenantOperator(ctx context.Context, principal authz.Principal) (bool, error) {
	if err := requireSession(principal); err != nil {
		return false, err
	}
	_, err := authz.CheckTenantAdminSession(ctx, s.db, principal, "owner", "admin")
	if err == nil {
		return true, nil
	}
	if errors.Is(err, apperror.ErrForbidden) {
		return false, nil
	}
	return false, err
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
