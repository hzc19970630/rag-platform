package accessreview

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

type tenantAccessState struct {
	members       []models.Membership
	memberByUser  map[string]models.Membership
	users         map[string]models.User
	lastSeen      map[string]time.Time
	activeAdmins  map[string]bool
	kbs           []models.KnowledgeBase
	kbByID        map[string]models.KnowledgeBase
	kbMembers     []models.KnowledgeBaseMember
	foldersByID   map[string]models.Folder
	folderACLs    []models.FolderACLEntry
	apiKeys       []models.APIKey
	scimTokens    []models.SCIMToken
	ownerCount    int
	elevatedCount int
}

// loadTenantAccessState reads the tenant's entire authorization graph in one
// O(n) batched set of queries so snapshots, findings and exports never run N+1.
func (s *Service) loadTenantAccessState(ctx context.Context, tenantID string, cutoff time.Time) (*tenantAccessState, error) {
	state := &tenantAccessState{
		memberByUser: map[string]models.Membership{},
		users:        map[string]models.User{},
		lastSeen:     map[string]time.Time{},
		activeAdmins: map[string]bool{},
		kbByID:       map[string]models.KnowledgeBase{},
		foldersByID:  map[string]models.Folder{},
	}
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, tenantID).Order("created_at ASC, user_id ASC").Find(&state.members).Error; err != nil {
			return fmt.Errorf("load tenant members: %w", err)
		}
		if err := tenantdb.MustScoped(tx, tenantID).Order("created_at ASC, id ASC").Find(&state.kbs).Error; err != nil {
			return fmt.Errorf("load knowledge bases: %w", err)
		}
		kbIDs := make([]string, 0, len(state.kbs))
		for _, kb := range state.kbs {
			state.kbByID[kb.ID] = kb
			kbIDs = append(kbIDs, kb.ID)
		}
		if len(kbIDs) > 0 {
			hasFolderACL := s.hasTable(tx, &s.hasFolderACLTable, &models.FolderACLEntry{})
			if err := forEachBatch(kbIDs, sqlInBatchSize, func(batch []string) error {
				var kbPart []models.KnowledgeBaseMember
				if err := tx.Where("knowledge_base_id IN ?", batch).Order("knowledge_base_id ASC, created_at ASC, user_id ASC").Find(&kbPart).Error; err != nil {
					return fmt.Errorf("load knowledge base members: %w", err)
				}
				state.kbMembers = append(state.kbMembers, kbPart...)

				var folders []models.Folder
				if err := tenantdb.MustScoped(tx, tenantID).Where("knowledge_base_id IN ?", batch).Find(&folders).Error; err != nil {
					return fmt.Errorf("load folders: %w", err)
				}
				for _, folder := range folders {
					state.foldersByID[folder.ID] = folder
				}
				if hasFolderACL {
					var aclPart []models.FolderACLEntry
					if err := tenantdb.MustScoped(tx, tenantID).Where("knowledge_base_id IN ?", batch).Order("knowledge_base_id ASC, folder_id ASC, user_id ASC").Find(&aclPart).Error; err != nil {
						return fmt.Errorf("load folder acl entries: %w", err)
					}
					state.folderACLs = append(state.folderACLs, aclPart...)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		if err := tenantdb.MustScoped(tx, tenantID).Order("created_at DESC, id ASC").Find(&state.apiKeys).Error; err != nil {
			return fmt.Errorf("load api keys: %w", err)
		}
		if s.hasTable(tx, &s.hasSCIMTokenTable, &models.SCIMToken{}) {
			if err := tenantdb.MustScoped(tx, tenantID).Order("created_at DESC, id ASC").Find(&state.scimTokens).Error; err != nil {
				return fmt.Errorf("load scim tokens: %w", err)
			}
		}

		// Latest session activity per user in one grouped query.
		var sessionRows []struct {
			UserID   string
			LastSeen string
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.AuthSession{}).
			Select("user_id, MAX(last_seen_at) AS last_seen").
			Group("user_id").
			Scan(&sessionRows).Error; err != nil {
			return fmt.Errorf("load session activity: %w", err)
		}
		for _, row := range sessionRows {
			if parsed, ok := parseDBTime(row.LastSeen); ok {
				state.lastSeen[row.UserID] = parsed
			}
		}

		userIDSet := map[string]struct{}{}
		elevatedUserIDs := make([]string, 0)
		for _, member := range state.members {
			state.memberByUser[member.UserID] = member
			userIDSet[member.UserID] = struct{}{}
			if member.Role == "owner" {
				state.ownerCount++
			}
			if member.Role == "owner" || member.Role == "admin" {
				state.elevatedCount++
				elevatedUserIDs = append(elevatedUserIDs, member.UserID)
			}
		}

		// Admin/write audit activity since cutoff scoped strictly to elevated
		// users (and skipped when <= 1 elevated user exists) so large audit_logs
		// tables are never scanned for non-admin members.
		if len(elevatedUserIDs) > 1 {
			if err := forEachBatch(elevatedUserIDs, sqlInBatchSize, func(batch []string) error {
				var activeAdminIDs []string
				if err := tenantdb.MustScoped(tx, tenantID).Model(&models.AuditLog{}).
					Distinct("actor_id").
					Where("actor_id IN ? AND allowed = ? AND created_at >= ? AND action NOT IN ?", batch, true, cutoff, []string{"read", "login"}).
					Pluck("actor_id", &activeAdminIDs).Error; err != nil {
					return fmt.Errorf("load admin activity: %w", err)
				}
				for _, actorID := range activeAdminIDs {
					state.activeAdmins[actorID] = true
				}
				return nil
			}); err != nil {
				return err
			}
		}
		for _, kbMember := range state.kbMembers {
			userIDSet[kbMember.UserID] = struct{}{}
		}
		for _, entry := range state.folderACLs {
			if entry.EffectivePrincipalType() == models.FolderACLPrincipalUser && entry.EffectivePrincipalID() != "" {
				userIDSet[entry.EffectivePrincipalID()] = struct{}{}
			}
		}
		for _, kb := range state.kbs {
			if strings.TrimSpace(kb.OwnerID) != "" {
				userIDSet[kb.OwnerID] = struct{}{}
			}
		}
		if len(userIDSet) > 0 {
			userIDs := make([]string, 0, len(userIDSet))
			for uid := range userIDSet {
				userIDs = append(userIDs, uid)
			}
			if err := forEachBatch(userIDs, sqlInBatchSize, func(batch []string) error {
				var users []models.User
				if err := tx.Select("id, email, display_name").Where("id IN ?", batch).Find(&users).Error; err != nil {
					return fmt.Errorf("load users: %w", err)
				}
				for _, user := range users {
					state.users[user.ID] = user
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return state, nil
}

func computeFindings(tenantID string, state *tenantAccessState, now time.Time, inactiveDays int) ([]FindingView, map[string][]string) {
	cutoff := now.Add(-time.Duration(inactiveDays) * 24 * time.Hour)
	findings := make([]FindingView, 0)
	flagsBySubject := map[string][]string{}
	addFlag := func(key, flag string) {
		for _, existing := range flagsBySubject[key] {
			if existing == flag {
				return
			}
		}
		flagsBySubject[key] = append(flagsBySubject[key], flag)
	}

	// 1. Single-owner tenant check.
	if state.ownerCount <= 1 {
		findings = append(findings, FindingView{
			ID:                "single_owner:" + tenantID,
			Category:          FindingSingleOwnerTenant,
			Severity:          "high",
			SubjectType:       "tenant",
			SubjectID:         tenantID,
			SubjectLabel:      tenantID,
			Detail:            fmt.Sprintf("tenant has %d owner(s); add a backup owner to avoid lockout", state.ownerCount),
			RecommendedAction: "assign_backup_owner",
		})
	}

	// 2. Ownerless knowledge bases.
	for _, kb := range state.kbs {
		ownerID := strings.TrimSpace(kb.OwnerID)
		_, ownerActive := state.memberByUser[ownerID]
		if ownerID == "" || !ownerActive {
			findings = append(findings, FindingView{
				ID:                "ownerless_kb:" + kb.ID,
				Category:          FindingOwnerlessKB,
				Severity:          "high",
				SubjectType:       "knowledge_base",
				SubjectID:         kb.ID,
				SubjectLabel:      firstNonEmpty(kb.Name, kb.ID),
				KnowledgeBaseID:   kb.ID,
				Detail:            fmt.Sprintf("knowledge base owner %q is missing from active tenant memberships", ownerID),
				RecommendedAction: "reassign_kb_owner",
			})
		}
	}

	// 3. Inactive users & over-privileged admin/owner roles.
	totalMembers := len(state.members)
	highAdminRatio := totalMembers >= 3 && state.elevatedCount > 1 && state.elevatedCount*100 > totalMembers*30
	for _, member := range state.members {
		label := userLabel(state.users[member.UserID], member.UserID)
		lastSeen, hasSeen := state.lastSeen[member.UserID]
		var lastActivity *time.Time
		effectiveActivity := member.CreatedAt
		if hasSeen {
			seenCopy := lastSeen
			lastActivity = &seenCopy
			effectiveActivity = lastSeen
		}
		isInactive := effectiveActivity.Before(cutoff)
		if isInactive {
			detail := fmt.Sprintf("no login session seen in the last %d days", inactiveDays)
			if !hasSeen {
				detail = fmt.Sprintf("member has never signed in and was added over %d days ago", inactiveDays)
			}
			findings = append(findings, FindingView{
				ID:                "inactive_user:" + member.UserID,
				Category:          FindingInactiveUser,
				Severity:          "medium",
				SubjectType:       SubjectTenantMember,
				SubjectID:         member.UserID,
				SubjectLabel:      label,
				Detail:            detail,
				LastActivityAt:    lastActivity,
				RecommendedAction: "review_or_revoke_member",
			})
			addFlag(SubjectTenantMember+":"+member.UserID, FindingInactiveUser)
		}

		if (member.Role == "owner" || member.Role == "admin") && state.elevatedCount > 1 {
			noAdminActivity := member.CreatedAt.Before(cutoff) && !state.activeAdmins[member.UserID]
			if highAdminRatio || noAdminActivity {
				reason := fmt.Sprintf("elevated tenant role (%s) exceeds least-privilege ratio (%d/%d elevated)", member.Role, state.elevatedCount, totalMembers)
				if noAdminActivity {
					reason = fmt.Sprintf("elevated tenant role (%s) has no recorded administrative write activity in the last %d days", member.Role, inactiveDays)
				}
				findings = append(findings, FindingView{
					ID:                "overprivileged_role:" + member.UserID,
					Category:          FindingOverprivilegedRole,
					Severity:          "medium",
					SubjectType:       SubjectTenantMember,
					SubjectID:         member.UserID,
					SubjectLabel:      label,
					Detail:            reason,
					LastActivityAt:    lastActivity,
					RecommendedAction: "review_or_downgrade_role",
				})
				addFlag(SubjectTenantMember+":"+member.UserID, FindingOverprivilegedRole)
			}
		}
		if member.Role == "owner" && state.ownerCount <= 1 {
			addFlag(SubjectTenantMember+":"+member.UserID, FindingSingleOwnerTenant)
		}
	}

	// 4. Unused & over-privileged active API keys.
	for _, key := range state.apiKeys {
		if key.RevokedAt != nil || (key.ExpiresAt != nil && !key.ExpiresAt.After(now)) {
			continue
		}
		effectiveUsed := key.CreatedAt
		var lastUsed *time.Time
		if key.LastUsedAt != nil {
			usedCopy := *key.LastUsedAt
			lastUsed = &usedCopy
			effectiveUsed = *key.LastUsedAt
		}
		label := fmt.Sprintf("%s (%s)", key.Name, key.KeyPrefix)
		if effectiveUsed.Before(cutoff) {
			detail := fmt.Sprintf("API key has not been used in the last %d days", inactiveDays)
			if key.LastUsedAt == nil {
				detail = fmt.Sprintf("API key has never been used since creation over %d days ago", inactiveDays)
			}
			findings = append(findings, FindingView{
				ID:                "unused_api_key:" + key.ID,
				Category:          FindingUnusedAPIKey,
				Severity:          "medium",
				SubjectType:       SubjectAPIKey,
				SubjectID:         key.ID,
				SubjectLabel:      label,
				Detail:            detail,
				LastActivityAt:    lastUsed,
				RecommendedAction: "review_or_revoke_api_key",
			})
			addFlag(SubjectAPIKey+":"+key.ID, FindingUnusedAPIKey)
		}

		caps := decodeStringSlice(key.Capabilities)
		kbIDs := decodeStringSlice(key.KnowledgeBaseIDs)
		privileged := hasAnyCapability(caps, "knowledge_base:delete", "knowledge_base:manage_members")
		if privileged && (len(kbIDs) == 0 || key.ExpiresAt == nil) {
			reasons := make([]string, 0, 2)
			if len(kbIDs) == 0 {
				reasons = append(reasons, "unrestricted knowledge base scope")
			}
			if key.ExpiresAt == nil {
				reasons = append(reasons, "no expiration date")
			}
			findings = append(findings, FindingView{
				ID:                "overprivileged_api_key:" + key.ID,
				Category:          FindingOverprivilegedKey,
				Severity:          "high",
				SubjectType:       SubjectAPIKey,
				SubjectID:         key.ID,
				SubjectLabel:      label,
				Detail:            "privileged API key has " + strings.Join(reasons, " and "),
				LastActivityAt:    lastUsed,
				RecommendedAction: "narrow_scope_or_rotate_key",
			})
			addFlag(SubjectAPIKey+":"+key.ID, FindingOverprivilegedKey)
		}
	}

	sort.Slice(findings, func(i, j int) bool {
		if severityRank(findings[i].Severity) != severityRank(findings[j].Severity) {
			return severityRank(findings[i].Severity) < severityRank(findings[j].Severity)
		}
		return findings[i].ID < findings[j].ID
	})
	return findings, flagsBySubject
}

func severityRank(severity string) int {
	switch severity {
	case "high":
		return 0
	case "medium":
		return 1
	default:
		return 2
	}
}

func hasAnyCapability(caps []string, targets ...string) bool {
	for _, capName := range caps {
		for _, target := range targets {
			if capName == target {
				return true
			}
		}
	}
	return false
}

func decodeStringSlice(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

func userLabel(user models.User, fallback string) string {
	if strings.TrimSpace(user.DisplayName) != "" && strings.TrimSpace(user.Email) != "" {
		return fmt.Sprintf("%s (%s)", user.DisplayName, user.Email)
	}
	return firstNonEmpty(user.DisplayName, user.Email, fallback)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func parseDBTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999-07:00",
		"2006-01-02 15:04:05.999999999+00:00",
		"2006-01-02 15:04:05+00:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC(), true
		}
	}
	return time.Time{}, false
}
