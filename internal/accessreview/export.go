package accessreview

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

// Export builds a tenant-scoped permission snapshot or campaign review report
// in JSON or CSV format without any plaintext credentials or key hashes.
func (s *Service) Export(ctx context.Context, principal authz.Principal, format, campaignID string, inactiveDays int) (ExportResult, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return ExportResult{}, err
	}
	format = strings.ToLower(strings.TrimSpace(format))
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "csv" {
		return ExportResult{}, apperror.Invalidf("format must be json or csv")
	}
	days := normalizeStaleDays(inactiveDays)
	now := s.currentTime()
	campaignID = strings.TrimSpace(campaignID)

	snapshot := PermissionSnapshot{
		TenantID:     principal.TenantID,
		GeneratedAt:  now,
		InactiveDays: days,
	}

	if campaignID != "" {
		campaign, items, err := s.GetCampaign(ctx, principal, campaignID)
		if err != nil {
			return ExportResult{}, err
		}
		snapshot.Campaign = &campaign
		snapshot.Items = items
		snapshot.Findings = []FindingView{}
	} else {
		state, err := s.loadTenantAccessState(ctx, principal.TenantID, now.Add(-time.Duration(days)*24*time.Hour))
		if err != nil {
			return ExportResult{}, err
		}
		findings, _ := computeFindings(principal.TenantID, state, now, days)
		snapshot.Findings = findings
		snapshot.TenantMembers = make([]SnapshotMember, 0, len(state.members))
		for _, member := range state.members {
			user := state.users[member.UserID]
			var lastSeen *time.Time
			if seen, ok := state.lastSeen[member.UserID]; ok {
				seenCopy := seen
				lastSeen = &seenCopy
			}
			snapshot.TenantMembers = append(snapshot.TenantMembers, SnapshotMember{
				UserID:      member.UserID,
				Email:       user.Email,
				DisplayName: user.DisplayName,
				Role:        member.Role,
				LastSeenAt:  lastSeen,
				CreatedAt:   member.CreatedAt,
			})
		}
		snapshot.KnowledgeBases = make([]SnapshotKBGrant, 0, len(state.kbMembers))
		for _, member := range state.kbMembers {
			kb := state.kbByID[member.KnowledgeBaseID]
			user := state.users[member.UserID]
			snapshot.KnowledgeBases = append(snapshot.KnowledgeBases, SnapshotKBGrant{
				KnowledgeBaseID:   member.KnowledgeBaseID,
				KnowledgeBaseName: kb.Name,
				UserID:            member.UserID,
				Email:             user.Email,
				DisplayName:       user.DisplayName,
				Role:              member.Role,
				IsOwner:           kb.OwnerID == member.UserID,
				CreatedAt:         member.CreatedAt,
			})
		}
		snapshot.FolderACLs = make([]SnapshotFolder, 0, len(state.folderACLs))
		for _, entry := range state.folderACLs {
			kb := state.kbByID[entry.KnowledgeBaseID]
			folder := state.foldersByID[entry.FolderID]
			pType := entry.EffectivePrincipalType()
			pID := entry.EffectivePrincipalID()
			uid := pID
			displayName := pType + ":" + pID
			email := ""
			if pType == models.FolderACLPrincipalUser {
				user := state.users[pID]
				displayName = user.DisplayName
				email = user.Email
			} else {
				uid = pType + ":" + pID
			}
			snapshot.FolderACLs = append(snapshot.FolderACLs, SnapshotFolder{
				KnowledgeBaseID:   entry.KnowledgeBaseID,
				KnowledgeBaseName: kb.Name,
				FolderID:          entry.FolderID,
				FolderName:        folder.Name,
				FolderPath:        folder.Path,
				UserID:            uid,
				Email:             email,
				DisplayName:       displayName,
				Role:              entry.Role,
				CreatedAt:         entry.CreatedAt,
			})
		}
		snapshot.APIKeys = make([]SnapshotAPIKey, 0, len(state.apiKeys))
		for _, key := range state.apiKeys {
			status := "active"
			if key.RevokedAt != nil {
				status = "revoked"
			} else if key.ExpiresAt != nil && !key.ExpiresAt.After(now) {
				status = "expired"
			}
			snapshot.APIKeys = append(snapshot.APIKeys, SnapshotAPIKey{
				ID:                 key.ID,
				Name:               key.Name,
				KeyPrefix:          key.KeyPrefix,
				CreatedBy:          key.CreatedBy,
				Capabilities:       decodeStringSlice(key.Capabilities),
				KnowledgeBaseIDs:   decodeStringSlice(key.KnowledgeBaseIDs),
				AllowedMCPTools:    decodeStringSlice(key.AllowedMCPTools),
				RateLimitPerMinute: key.RateLimitPerMinute,
				Status:             status,
				ExpiresAt:          key.ExpiresAt,
				RevokedAt:          key.RevokedAt,
				LastUsedAt:         key.LastUsedAt,
				CreatedAt:          key.CreatedAt,
			})
		}
		snapshot.SCIMTokens = make([]SnapshotToken, 0, len(state.scimTokens))
		for _, token := range state.scimTokens {
			status := "active"
			if token.RevokedAt != nil {
				status = "revoked"
			} else if token.ExpiresAt != nil && !token.ExpiresAt.After(now) {
				status = "expired"
			}
			snapshot.SCIMTokens = append(snapshot.SCIMTokens, SnapshotToken{
				ID:          token.ID,
				Name:        token.Name,
				TokenPrefix: token.TokenPrefix,
				CreatedBy:   token.CreatedBy,
				Status:      status,
				ExpiresAt:   token.ExpiresAt,
				RevokedAt:   token.RevokedAt,
				LastUsedAt:  token.LastUsedAt,
				CreatedAt:   token.CreatedAt,
			})
		}
	}

	var body []byte
	var contentType string
	var filename string
	stamp := now.Format("20060102-150405")
	if format == "json" {
		encoded, err := json.MarshalIndent(snapshot, "", "  ")
		if err != nil {
			return ExportResult{}, fmt.Errorf("encode permission export json: %w", err)
		}
		body = encoded
		contentType = "application/json; charset=utf-8"
		if campaignID != "" {
			filename = fmt.Sprintf("access-review-%s-%s.json", campaignID, stamp)
		} else {
			filename = fmt.Sprintf("permissions-%s-%s.json", principal.TenantID, stamp)
		}
	} else {
		encoded, err := encodeSnapshotCSV(snapshot)
		if err != nil {
			return ExportResult{}, fmt.Errorf("encode permission export csv: %w", err)
		}
		body = encoded
		contentType = "text/csv; charset=utf-8"
		if campaignID != "" {
			filename = fmt.Sprintf("access-review-%s-%s.csv", campaignID, stamp)
		} else {
			filename = fmt.Sprintf("permissions-%s-%s.csv", principal.TenantID, stamp)
		}
	}

	resourceID := campaignID
	if resourceID == "" {
		resourceID = principal.TenantID
	}
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		return recordAuditTx(tx, principal, "access_review_exported", "access_review", resourceID, true,
			fmt.Sprintf("format=%s;campaignId=%s", format, campaignID))
	}); err != nil {
		return ExportResult{}, err
	}

	return ExportResult{ContentType: contentType, Filename: filename, Body: body}, nil
}

func encodeSnapshotCSV(snapshot PermissionSnapshot) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("\xEF\xBB\xBF")
	writer := csv.NewWriter(&buf)
	if snapshot.Campaign != nil {
		header := []string{
			"tenantId", "campaignId", "campaignName", "itemId", "subjectType", "subjectId", "subjectLabel",
			"knowledgeBaseId", "folderId", "grantedRole", "keyPrefix", "capabilities", "knowledgeBaseIds",
			"expiresAt", "lastActivityAt", "riskFlags", "decision", "decisionReason", "exceptionExpiresAt", "decidedBy", "decidedAt",
		}
		if err := writer.Write(header); err != nil {
			return nil, err
		}
		for _, item := range snapshot.Items {
			lastActivity := formatOptTime(item.Snapshot.LastUsedAt)
			if lastActivity == "" {
				lastActivity = formatOptTime(item.Snapshot.LastSeenAt)
			}
			row := []string{
				snapshot.TenantID,
				snapshot.Campaign.ID,
				snapshot.Campaign.Name,
				item.ID,
				item.SubjectType,
				item.SubjectID,
				item.SubjectLabel,
				item.KnowledgeBaseID,
				item.FolderID,
				item.GrantedRole,
				item.Snapshot.KeyPrefix,
				strings.Join(item.Snapshot.Capabilities, "|"),
				strings.Join(item.Snapshot.KnowledgeBaseIDs, "|"),
				formatOptTime(item.Snapshot.ExpiresAt),
				lastActivity,
				strings.Join(item.RiskFlags, "|"),
				item.Decision,
				item.DecisionReason,
				formatOptTime(item.ExceptionExpiresAt),
				item.DecidedBy,
				formatOptTime(item.DecidedAt),
			}
			if err := writer.Write(sanitizeCSVRow(row)); err != nil {
				return nil, err
			}
		}
	} else {
		header := []string{
			"tenantId", "grantType", "subjectId", "subjectLabel", "email", "knowledgeBaseId", "folderId",
			"roleOrStatus", "keyPrefix", "capabilities", "knowledgeBaseIds", "allowedMcpTools", "expiresAt", "lastActivityAt", "createdAt",
		}
		if err := writer.Write(header); err != nil {
			return nil, err
		}
		for _, member := range snapshot.TenantMembers {
			if err := writer.Write(sanitizeCSVRow([]string{
				snapshot.TenantID, SubjectTenantMember, member.UserID, member.DisplayName, member.Email,
				"", "", member.Role, "", "", "", "", "", formatOptTime(member.LastSeenAt), member.CreatedAt.UTC().Format(time.RFC3339),
			})); err != nil {
				return nil, err
			}
		}
		for _, kb := range snapshot.KnowledgeBases {
			if err := writer.Write(sanitizeCSVRow([]string{
				snapshot.TenantID, SubjectKBMember, kb.UserID, kb.DisplayName, kb.Email,
				kb.KnowledgeBaseID, "", kb.Role, "", "", "", "", "", "", kb.CreatedAt.UTC().Format(time.RFC3339),
			})); err != nil {
				return nil, err
			}
		}
		for _, acl := range snapshot.FolderACLs {
			if err := writer.Write(sanitizeCSVRow([]string{
				snapshot.TenantID, SubjectFolderACL, acl.UserID, acl.DisplayName, acl.Email,
				acl.KnowledgeBaseID, acl.FolderID, acl.Role, "", "", "", "", "", "", acl.CreatedAt.UTC().Format(time.RFC3339),
			})); err != nil {
				return nil, err
			}
		}
		for _, key := range snapshot.APIKeys {
			if err := writer.Write(sanitizeCSVRow([]string{
				snapshot.TenantID, SubjectAPIKey, key.ID, key.Name, "",
				"", "", key.Status, key.KeyPrefix, strings.Join(key.Capabilities, "|"),
				strings.Join(key.KnowledgeBaseIDs, "|"), strings.Join(key.AllowedMCPTools, "|"),
				formatOptTime(key.ExpiresAt), formatOptTime(key.LastUsedAt), key.CreatedAt.UTC().Format(time.RFC3339),
			})); err != nil {
				return nil, err
			}
		}
		for _, token := range snapshot.SCIMTokens {
			if err := writer.Write(sanitizeCSVRow([]string{
				snapshot.TenantID, SubjectSCIMToken, token.ID, token.Name, "",
				"", "", token.Status, token.TokenPrefix, "", "", "",
				formatOptTime(token.ExpiresAt), formatOptTime(token.LastUsedAt), token.CreatedAt.UTC().Format(time.RFC3339),
			})); err != nil {
				return nil, err
			}
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// sanitizeCSVRow neutralizes spreadsheet formula injection (CWE-1236) on cells
// that start (even after leading whitespace/newlines) with =, +, -, @, or
// control whitespace characters (\t, \r, \n).
func sanitizeCSVRow(row []string) []string {
	cleaned := make([]string, len(row))
	for i, cell := range row {
		if cell != "" {
			switch cell[0] {
			case '=', '+', '-', '@', '\t', '\r', '\n':
				cleaned[i] = "'" + cell
				continue
			}
			if trimmed := strings.TrimLeft(cell, " \t\r\n"); trimmed != "" {
				switch trimmed[0] {
				case '=', '+', '-', '@':
					cleaned[i] = "'" + cell
					continue
				}
			}
		}
		cleaned[i] = cell
	}
	return cleaned
}

func formatOptTime(ts *time.Time) string {
	if ts == nil || ts.IsZero() {
		return ""
	}
	return ts.UTC().Format(time.RFC3339)
}
