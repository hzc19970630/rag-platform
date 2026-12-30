package identity

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

// CreateSCIMTokenInput carries tenant admin inputs when minting a SCIM bearer token.
type CreateSCIMTokenInput struct {
	Name      string     `json:"name"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

// SCIMTokenView exposes safe SCIM token metadata (never the raw secret).
type SCIMTokenView struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	TokenPrefix string     `json:"tokenPrefix"`
	CreatedBy   string     `json:"createdBy"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	RevokedAt   *time.Time `json:"revokedAt,omitempty"`
	LastUsedAt  *time.Time `json:"lastUsedAt,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
}

// SCIMPrincipal represents an authenticated tenant-scoped SCIM provisioning client.
type SCIMPrincipal struct {
	TokenID   string
	TenantID  string
	TokenName string
	ActorID   string
	RequestID string
	IPAddress string
	UserAgent string
}

func (s *Service) SCIMEnabled() bool {
	return s != nil && s.cfg.SCIM.Enabled
}

func (s *Service) CreateSCIMToken(ctx context.Context, principal authz.Principal, input CreateSCIMTokenInput) (SCIMTokenView, string, error) {
	if principal.CredentialType == "api_key" {
		return SCIMTokenView{}, "", apperror.ErrForbidden
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return SCIMTokenView{}, "", apperror.Invalidf("name is required")
	}
	if len(name) > 255 {
		return SCIMTokenView{}, "", apperror.Invalidf("name must be 255 characters or fewer")
	}
	if err := s.requireTenantAdminMembership(ctx, principal.TenantID, principal.SubjectID); err != nil {
		return SCIMTokenView{}, "", err
	}
	if input.ExpiresAt != nil && !input.ExpiresAt.After(time.Now()) {
		return SCIMTokenView{}, "", apperror.Invalidf("expiresAt must be in the future")
	}
	prefix, secret, err := generateSCIMToken()
	if err != nil {
		return SCIMTokenView{}, "", err
	}
	id, err := newIdentityID("sct")
	if err != nil {
		return SCIMTokenView{}, "", err
	}
	raw := prefix + "_" + secret
	now := time.Now().UTC()
	row := models.SCIMToken{
		ID:          id,
		TenantID:    principal.TenantID,
		CreatedBy:   principal.SubjectID,
		Name:        name,
		TokenPrefix: prefix,
		TokenHash:   s.hashAPIKey(raw),
		ExpiresAt:   input.ExpiresAt,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		if err := tx.Create(&row).Error; err != nil {
			return fmt.Errorf("create scim token: %w", err)
		}
		return tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.SubjectID,
			Action:       "create",
			ResourceType: "scim_token",
			ResourceID:   id,
			Allowed:      true,
			Reason:       "name=" + truncate(name, 128),
			RequestID:    truncate(principal.RequestID, 128),
			IPAddress:    truncate(principal.IPAddress, 128),
			UserAgent:    truncate(principal.UserAgent, 512),
		}).Error
	}); err != nil {
		return SCIMTokenView{}, "", err
	}
	return scimTokenView(row), raw, nil
}

func (s *Service) ListSCIMTokens(ctx context.Context, principal authz.Principal) ([]SCIMTokenView, error) {
	if principal.CredentialType == "api_key" {
		return nil, apperror.ErrForbidden
	}
	if err := s.requireTenantAdminMembership(ctx, principal.TenantID, principal.SubjectID); err != nil {
		return nil, err
	}
	var rows []models.SCIMToken
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, principal.TenantID).Order("created_at DESC").Find(&rows).Error
	}); err != nil {
		return nil, fmt.Errorf("list scim tokens: %w", err)
	}
	views := make([]SCIMTokenView, 0, len(rows))
	for _, row := range rows {
		views = append(views, scimTokenView(row))
	}
	return views, nil
}

func (s *Service) RevokeSCIMToken(ctx context.Context, principal authz.Principal, id string) error {
	if principal.CredentialType == "api_key" {
		return apperror.ErrForbidden
	}
	if err := s.requireTenantAdminMembership(ctx, principal.TenantID, principal.SubjectID); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return apperror.ErrNotFound
	}
	now := time.Now().UTC()
	return tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		result := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.SCIMToken{}).
			Where("id = ? AND revoked_at IS NULL", id).
			Updates(map[string]any{"revoked_at": &now, "updated_at": now})
		if result.Error != nil {
			return fmt.Errorf("revoke scim token: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return apperror.ErrNotFound
		}
		return tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.SubjectID,
			Action:       "revoke",
			ResourceType: "scim_token",
			ResourceID:   id,
			Allowed:      true,
			RequestID:    truncate(principal.RequestID, 128),
			IPAddress:    truncate(principal.IPAddress, 128),
			UserAgent:    truncate(principal.UserAgent, 512),
		}).Error
	})
}

// AuthenticateSCIMToken verifies a dedicated SCIM bearer token (scim_<prefix>_<secret>).
// Regular session tokens and rk_ API keys never match this prefix and are rejected.
func (s *Service) AuthenticateSCIMToken(ctx context.Context, rawToken string) (SCIMPrincipal, error) {
	if !s.SCIMEnabled() {
		return SCIMPrincipal{}, apperror.ErrNotFound
	}
	prefix, ok := scimTokenPrefix(rawToken)
	if !ok {
		return SCIMPrincipal{}, apperror.ErrUnauthenticated
	}
	var row models.SCIMToken
	if err := s.db.WithContext(ctx).Where("token_prefix = ?", prefix).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return SCIMPrincipal{}, apperror.ErrUnauthenticated
		}
		return SCIMPrincipal{}, fmt.Errorf("load scim token: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(row.TokenHash), []byte(s.hashAPIKey(rawToken))) != 1 {
		return SCIMPrincipal{}, apperror.ErrUnauthenticated
	}
	now := time.Now().UTC()
	if row.RevokedAt != nil || (row.ExpiresAt != nil && !row.ExpiresAt.After(now)) {
		return SCIMPrincipal{}, apperror.ErrUnauthenticated
	}
	var tenant models.Tenant
	if err := s.db.WithContext(ctx).First(&tenant, "id = ?", row.TenantID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return SCIMPrincipal{}, apperror.ErrUnauthenticated
		}
		return SCIMPrincipal{}, fmt.Errorf("load scim tenant: %w", err)
	}
	if row.LastUsedAt == nil || now.Sub(*row.LastUsedAt) >= lastActivityWriteInterval {
		_ = tenantdb.InTx(ctx, s.db, row.TenantID, func(tx *gorm.DB) error {
			return tx.Model(&models.SCIMToken{}).
				Where("tenant_id = ? AND id = ?", row.TenantID, row.ID).
				Updates(map[string]any{"last_used_at": &now, "updated_at": now}).Error
		})
	}
	return SCIMPrincipal{
		TokenID:   row.ID,
		TenantID:  row.TenantID,
		TokenName: row.Name,
		ActorID:   row.CreatedBy,
	}, nil
}

func (s *Service) requireTenantAdminMembership(ctx context.Context, tenantID, userID string) error {
	var membership models.Membership
	if err := tenantdb.InTx(ctx, s.tenantDB(), tenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, tenantID).First(&membership, "user_id = ?", userID).Error
	}); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperror.ErrForbidden
		}
		return fmt.Errorf("load tenant membership: %w", err)
	}
	if membership.Role != "owner" && membership.Role != "admin" {
		return apperror.ErrForbidden
	}
	return nil
}

func scimTokenView(row models.SCIMToken) SCIMTokenView {
	return SCIMTokenView{
		ID:          row.ID,
		Name:        row.Name,
		TokenPrefix: row.TokenPrefix,
		CreatedBy:   row.CreatedBy,
		ExpiresAt:   row.ExpiresAt,
		RevokedAt:   row.RevokedAt,
		LastUsedAt:  row.LastUsedAt,
		CreatedAt:   row.CreatedAt,
	}
}

func generateSCIMToken() (prefix, secret string, err error) {
	prefixBytes := make([]byte, 8)
	if _, err := rand.Read(prefixBytes); err != nil {
		return "", "", fmt.Errorf("generate scim token prefix: %w", err)
	}
	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return "", "", fmt.Errorf("generate scim token secret: %w", err)
	}
	return "scim_" + hex.EncodeToString(prefixBytes), base64.RawURLEncoding.EncodeToString(secretBytes), nil
}

func scimTokenPrefix(raw string) (string, bool) {
	parts := strings.SplitN(strings.TrimSpace(raw), "_", 3)
	if len(parts) != 3 || parts[0] != "scim" || parts[1] == "" || parts[2] == "" {
		return "", false
	}
	return "scim_" + parts[1], true
}
