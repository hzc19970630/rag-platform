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
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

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

func canManageKBRevocationTx(tx *gorm.DB, principal authz.Principal, kbID string) (models.KnowledgeBase, bool, error) {
	actorRole, err := actorTenantRoleTx(tx, principal)
	if err != nil {
		return models.KnowledgeBase{}, false, err
	}
	isTenantAdmin := actorRole == "owner" || actorRole == "admin"
	kbID = strings.TrimSpace(kbID)
	if kbID == "" {
		if !isTenantAdmin {
			return models.KnowledgeBase{}, false, apperror.ErrForbidden
		}
		return models.KnowledgeBase{}, false, nil
	}
	var kb models.KnowledgeBase
	if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", kbID).First(&kb).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if !isTenantAdmin {
				return models.KnowledgeBase{}, false, apperror.ErrForbidden
			}
			return models.KnowledgeBase{}, false, nil
		}
		return models.KnowledgeBase{}, false, err
	}
	if isTenantAdmin || (kb.OwnerID != "" && kb.OwnerID == principal.SubjectID) {
		return kb, true, nil
	}
	var kbMember models.KnowledgeBaseMember
	if err := tx.Where("knowledge_base_id = ? AND user_id = ?", kb.ID, principal.SubjectID).First(&kbMember).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.KnowledgeBase{}, false, apperror.ErrForbidden
		}
		return models.KnowledgeBase{}, false, fmt.Errorf("load actor kb membership: %w", err)
	}
	kbRole := strings.ToLower(strings.TrimSpace(kbMember.Role))
	if kbRole != "owner" && kbRole != "admin" {
		return models.KnowledgeBase{}, false, apperror.ErrForbidden
	}
	return kb, true, nil
}

func (s *Service) executeRevocationTx(ctx context.Context, tx *gorm.DB, principal authz.Principal, item models.AccessReviewItem, now time.Time) error {
	switch item.SubjectType {
	case SubjectTenantMember:
		if err := persistence.LockResourceXact(tx, "membership:"+principal.TenantID, persistence.DefaultXactLockTimeout); err != nil {
			return fmt.Errorf("lock tenant memberships: %w", err)
		}
		actorRole, err := actorTenantRoleTx(tx, principal)
		if err != nil {
			return err
		}
		if actorRole != "owner" && actorRole != "admin" {
			return apperror.ErrForbidden
		}
		var target models.Membership
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("user_id = ?", item.SubjectID).First(&target).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return fmt.Errorf("load membership for revocation: %w", err)
		}
		targetRole := strings.ToLower(strings.TrimSpace(target.Role))
		if targetRole == "owner" {
			if actorRole != "owner" {
				return apperror.ErrForbidden
			}
			var ownerCount int64
			if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Membership{}).Where("role = ?", "owner").Count(&ownerCount).Error; err != nil {
				return err
			}
			if ownerCount <= 1 {
				return fmt.Errorf("%w: the last tenant owner cannot be revoked", apperror.ErrConflict)
			}
		}
		_, err = authz.DeprovisionTenantMemberTx(tx, principal.TenantID, item.SubjectID, authz.DefaultDeprovisionOptions(now))
		return err

	case SubjectKBMember:
		kb, found, err := canManageKBRevocationTx(tx, principal, item.KnowledgeBaseID)
		if err != nil {
			return err
		}
		if !found {
			return nil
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
		if _, _, err := canManageKBRevocationTx(tx, principal, item.KnowledgeBaseID); err != nil {
			return err
		}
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
		if err := persistence.LockResourceXact(tx, "membership:"+principal.TenantID, persistence.DefaultXactLockTimeout); err != nil {
			return fmt.Errorf("lock tenant memberships: %w", err)
		}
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
		if err := persistence.LockResourceXact(tx, "membership:"+principal.TenantID, persistence.DefaultXactLockTimeout); err != nil {
			return fmt.Errorf("lock tenant memberships: %w", err)
		}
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
