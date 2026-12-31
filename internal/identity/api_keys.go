package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

type CreateAPIKeyInput struct {
	Name               string     `json:"name"`
	Capabilities       []string   `json:"capabilities"`
	KnowledgeBaseIDs   []string   `json:"knowledgeBaseIds"`
	AllowedMCPTools    []string   `json:"allowedMcpTools,omitempty"`
	RateLimitPerMinute *int       `json:"rateLimitPerMinute,omitempty"`
	ExpiresAt          *time.Time `json:"expiresAt"`
}

type APIKeyView struct {
	ID                 string     `json:"id"`
	Name               string     `json:"name"`
	KeyPrefix          string     `json:"keyPrefix"`
	Capabilities       []string   `json:"capabilities"`
	KnowledgeBaseIDs   []string   `json:"knowledgeBaseIds"`
	AllowedMCPTools    []string   `json:"allowedMcpTools,omitempty"`
	RateLimitPerMinute *int       `json:"rateLimitPerMinute,omitempty"`
	ExpiresAt          *time.Time `json:"expiresAt,omitempty"`
	RevokedAt          *time.Time `json:"revokedAt,omitempty"`
	LastUsedAt         *time.Time `json:"lastUsedAt,omitempty"`
	CreatedAt          time.Time  `json:"createdAt"`
}

func (s *Service) CreateAPIKey(ctx context.Context, principal authz.Principal, input CreateAPIKeyInput) (APIKeyView, string, error) {
	if principal.CredentialType == "api_key" {
		return APIKeyView{}, "", apperror.ErrForbidden
	}
	if strings.TrimSpace(input.Name) == "" {
		return APIKeyView{}, "", apperror.Invalidf("name is required")
	}
	if err := s.requireTenantAdminMembership(ctx, principal.TenantID, principal.SubjectID); err != nil {
		return APIKeyView{}, "", err
	}
	capabilities := input.Capabilities
	if len(capabilities) == 0 {
		capabilities = []string{"knowledge_base:read", "knowledge_base:write", "knowledge_base:delete", "knowledge_base:manage_members", "chat"}
	}
	for _, capability := range capabilities {
		if !authz.KnownCapability(capability) {
			return APIKeyView{}, "", apperror.Invalidf("unsupported capability %q", capability)
		}
	}
	allowedMCPTools, err := mcptools.NormalizeAllowlist(input.AllowedMCPTools)
	if err != nil {
		return APIKeyView{}, "", apperror.Invalidf("%s", err.Error())
	}
	capSet := make(map[string]bool, len(capabilities))
	for _, capability := range capabilities {
		capSet[capability] = true
	}
	for _, tool := range allowedMCPTools {
		if !mcptools.IsWriteTool(tool) {
			continue
		}
		if !capSet[mcptools.CapabilityWrite] {
			return APIKeyView{}, "", apperror.Invalidf("mcp write tool %q requires capability %q", tool, mcptools.CapabilityWrite)
		}
		requiredBiz := mcptools.RequiredCapability(tool)
		if !capSet[requiredBiz] {
			return APIKeyView{}, "", apperror.Invalidf("mcp write tool %q requires capability %q", tool, requiredBiz)
		}
	}
	if input.ExpiresAt != nil && !input.ExpiresAt.After(time.Now()) {
		return APIKeyView{}, "", apperror.Invalidf("expiresAt must be in the future")
	}
	var rateLimit *int
	if input.RateLimitPerMinute != nil {
		if *input.RateLimitPerMinute < 0 || *input.RateLimitPerMinute > 10000 {
			return APIKeyView{}, "", apperror.Invalidf("rateLimitPerMinute must be between 0 and 10000")
		}
		if *input.RateLimitPerMinute > 0 {
			value := *input.RateLimitPerMinute
			rateLimit = &value
		}
	}
	prefix, secret, err := generateAPIKey()
	if err != nil {
		return APIKeyView{}, "", err
	}
	id, err := newIdentityID("key")
	if err != nil {
		return APIKeyView{}, "", err
	}
	capabilitiesJSON, _ := json.Marshal(capabilities)
	knowledgeBasesJSON, _ := json.Marshal(input.KnowledgeBaseIDs)
	allowedMCPToolsJSON, _ := json.Marshal(allowedMCPTools)
	row := models.APIKey{ID: id, TenantID: principal.TenantID, CreatedBy: principal.SubjectID, Name: input.Name, KeyPrefix: prefix, KeyHash: s.hashAPIKey(prefix + "_" + secret), Capabilities: string(capabilitiesJSON), KnowledgeBaseIDs: string(knowledgeBasesJSON), AllowedMCPTools: string(allowedMCPToolsJSON), RateLimitPerMinute: rateLimit, ExpiresAt: input.ExpiresAt}
	auditReason := "capabilities=" + strings.Join(capabilities, ",")
	if len(allowedMCPTools) > 0 {
		auditReason += ";allowedMcpTools=" + strings.Join(allowedMCPTools, ",")
	}
	if rateLimit != nil {
		auditReason += fmt.Sprintf(";rateLimitPerMinute=%d", *rateLimit)
	}
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		if len(input.KnowledgeBaseIDs) > 0 {
			var count int64
			if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.KnowledgeBase{}).Where("id IN ?", input.KnowledgeBaseIDs).Count(&count).Error; err != nil {
				return fmt.Errorf("validate knowledge base scope: %w", err)
			}
			if int(count) != len(input.KnowledgeBaseIDs) {
				return apperror.Invalidf("knowledge base scope contains an unsupported knowledge base")
			}
		}
		if err := tx.Create(&row).Error; err != nil {
			return fmt.Errorf("create api key: %w", err)
		}
		if err := tx.Create(&models.AuditLog{TenantID: principal.TenantID, ActorID: principal.SubjectID, Action: "create", ResourceType: "api_key", ResourceID: id, Allowed: true, Reason: auditReason, RequestID: principal.RequestID, IPAddress: principal.IPAddress, UserAgent: principal.UserAgent}).Error; err != nil {
			return fmt.Errorf("record api key audit: %w", err)
		}
		return nil
	}); err != nil {
		return APIKeyView{}, "", err
	}
	return apiKeyView(row), prefix + "_" + secret, nil
}

func (s *Service) ListAPIKeys(ctx context.Context, principal authz.Principal) ([]APIKeyView, error) {
	if principal.CredentialType == "api_key" {
		return nil, apperror.ErrForbidden
	}
	if err := s.requireTenantAdminMembership(ctx, principal.TenantID, principal.SubjectID); err != nil {
		return nil, err
	}
	var rows []models.APIKey
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, principal.TenantID).Order("created_at DESC").Find(&rows).Error
	}); err != nil {
		return nil, fmt.Errorf("list api keys: %w", err)
	}
	views := make([]APIKeyView, 0, len(rows))
	for _, row := range rows {
		views = append(views, apiKeyView(row))
	}
	return views, nil
}

func (s *Service) RevokeAPIKey(ctx context.Context, principal authz.Principal, id string) error {
	if principal.CredentialType == "api_key" {
		return apperror.ErrForbidden
	}
	if err := s.requireTenantAdminMembership(ctx, principal.TenantID, principal.SubjectID); err != nil {
		return err
	}
	now := time.Now()
	return tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		result := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.APIKey{}).Where("id = ? AND revoked_at IS NULL", id).Updates(map[string]any{"revoked_at": &now, "updated_at": now})
		if result.Error != nil {
			return fmt.Errorf("revoke api key: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return apperror.ErrNotFound
		}
		return tx.Create(&models.AuditLog{TenantID: principal.TenantID, ActorID: principal.SubjectID, Action: "revoke", ResourceType: "api_key", ResourceID: id, Allowed: true, RequestID: principal.RequestID, IPAddress: principal.IPAddress, UserAgent: principal.UserAgent}).Error
	})
}

func (s *Service) AuthenticateAPIKey(ctx context.Context, rawKey string) (authz.Principal, error) {
	prefix, ok := apiKeyPrefix(rawKey)
	if !ok {
		return authz.Principal{}, apperror.ErrUnauthenticated
	}
	var row models.APIKey
	if err := s.db.WithContext(ctx).Where("key_prefix = ?", prefix).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return authz.Principal{}, apperror.ErrUnauthenticated
		}
		return authz.Principal{}, fmt.Errorf("load api key: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(row.KeyHash), []byte(s.hashAPIKey(rawKey))) != 1 {
		return authz.Principal{}, apperror.ErrUnauthenticated
	}
	if row.RevokedAt != nil || (row.ExpiresAt != nil && !row.ExpiresAt.After(time.Now())) {
		return authz.Principal{}, apperror.ErrUnauthenticated
	}
	var membership models.Membership
	if err := s.db.WithContext(ctx).First(&membership, "tenant_id = ? AND user_id = ?", row.TenantID, row.CreatedBy).Error; err != nil {
		return authz.Principal{}, apperror.ErrUnauthenticated
	}
	deactivated, err := s.scimUserDeactivated(ctx, row.TenantID, row.CreatedBy)
	if err != nil {
		return authz.Principal{}, err
	}
	if deactivated {
		return authz.Principal{}, apperror.ErrUnauthenticated
	}
	authSource := models.AuthSourceExternal
	mustChangePassword := false
	mfaEnabled := false
	if s.hasUsers(ctx) {
		var user models.User
		if err := s.db.WithContext(ctx).Select("id, auth_source, must_change_password, mfa_enabled").First(&user, "id = ?", row.CreatedBy).Error; err == nil {
			if user.AuthSource != "" {
				authSource = user.AuthSource
			}
			mfaEnabled = user.MFAEnabled
			if authSource == models.AuthSourceLocal {
				if !s.LocalAdminEnabled() {
					return authz.Principal{}, apperror.ErrUnauthenticated
				}
				mustChangePassword = user.MustChangePassword
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return authz.Principal{}, fmt.Errorf("load api key owner: %w", err)
		}
	}
	now := s.currentTime()
	if row.LastUsedAt == nil || now.Sub(*row.LastUsedAt) >= lastActivityWriteInterval {
		_ = s.db.WithContext(ctx).Model(&row).Updates(map[string]any{"last_used_at": &now, "updated_at": now}).Error
	}
	rateLimit := 0
	if row.RateLimitPerMinute != nil && *row.RateLimitPerMinute > 0 {
		rateLimit = *row.RateLimitPerMinute
	}
	return authz.Principal{
		SubjectID: row.CreatedBy, TenantID: row.TenantID,
		Capabilities:             decodeStringArray(row.Capabilities),
		CredentialType:           "api_key",
		CredentialID:             row.ID,
		AuthSource:               authSource,
		MustChangePassword:       mustChangePassword,
		MFAEnabled:               mfaEnabled,
		MFASetupRequired:         s.mfaSetupRequired(authSource, mfaEnabled),
		APIKeyKnowledgeBaseIDs:   decodeStringArray(row.KnowledgeBaseIDs),
		APIKeyAllowedMCPTools:    decodeStringArray(row.AllowedMCPTools),
		APIKeyRateLimitPerMinute: rateLimit,
	}, nil
}

func (s *Service) hashAPIKey(raw string) string {
	digest := sha256.Sum256([]byte(s.cfg.APIKeyPepper + raw))
	return hex.EncodeToString(digest[:])
}

func apiKeyView(row models.APIKey) APIKeyView {
	var rateLimit *int
	if row.RateLimitPerMinute != nil && *row.RateLimitPerMinute > 0 {
		value := *row.RateLimitPerMinute
		rateLimit = &value
	}
	var allowedMCPTools []string
	if decoded := decodeStringArray(row.AllowedMCPTools); len(decoded) > 0 {
		allowedMCPTools = decoded
	}
	return APIKeyView{
		ID: row.ID, Name: row.Name, KeyPrefix: row.KeyPrefix,
		Capabilities: decodeStringArray(row.Capabilities), KnowledgeBaseIDs: decodeStringArray(row.KnowledgeBaseIDs),
		AllowedMCPTools:    allowedMCPTools,
		RateLimitPerMinute: rateLimit,
		ExpiresAt:          row.ExpiresAt, RevokedAt: row.RevokedAt, LastUsedAt: row.LastUsedAt, CreatedAt: row.CreatedAt,
	}
}

func generateAPIKey() (prefix, secret string, err error) {
	prefixBytes := make([]byte, 8)
	if _, err := rand.Read(prefixBytes); err != nil {
		return "", "", fmt.Errorf("generate api key prefix: %w", err)
	}
	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return "", "", fmt.Errorf("generate api key secret: %w", err)
	}
	return "rk_" + hex.EncodeToString(prefixBytes), base64.RawURLEncoding.EncodeToString(secretBytes), nil
}

func apiKeyPrefix(raw string) (string, bool) {
	parts := strings.SplitN(raw, "_", 3)
	if len(parts) != 3 || parts[0] != "rk" || parts[1] == "" || parts[2] == "" {
		return "", false
	}
	return "rk_" + parts[1], true
}

func decodeStringArray(raw string) []string {
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return []string{}
	}
	if values == nil {
		return []string{}
	}
	return values
}
