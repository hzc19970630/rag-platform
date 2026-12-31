package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

func (s *Service) LocalAdminEnabled() bool { return s.cfg.LocalAdmin.Enabled }

func (s *Service) localPasswordMinLength() int {
	if s.cfg.LocalAdmin.PasswordMinLength >= defaultLocalPasswordMinLength {
		return s.cfg.LocalAdmin.PasswordMinLength
	}
	return defaultLocalPasswordMinLength
}

// LoginLocal authenticates an auth_source='local' break-glass administrator.
// Non-local (IdP/external) accounts are rejected identically to unknown emails
// after a constant-time dummy Argon2id check.
func (s *Service) LoginLocal(ctx context.Context, rawEmail, password, rawTenantID, userAgent, ipAddress string) (SessionResult, error) {
	if !s.LocalAdminEnabled() {
		return SessionResult{}, apperror.ErrNotFound
	}
	email := strings.ToLower(strings.TrimSpace(rawEmail))
	tenantID := strings.TrimSpace(rawTenantID)
	if email == "" || len(email) > 255 || password == "" {
		return SessionResult{}, apperror.ErrUnauthenticated
	}

	var user models.User
	err := s.db.WithContext(ctx).
		Where("auth_source = ? AND LOWER(email) = ?", models.AuthSourceLocal, email).
		First(&user).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if _, verifyErr := verifyPasswordHashContext(ctx, getDummyLocalAdminHash(), password); verifyErr != nil {
				return SessionResult{}, verifyErr
			}
			return SessionResult{}, apperror.ErrUnauthenticated
		}
		return SessionResult{}, fmt.Errorf("load local admin user: %w", err)
	}
	if user.PasswordHash == "" {
		if _, verifyErr := verifyPasswordHashContext(ctx, getDummyLocalAdminHash(), password); verifyErr != nil {
			return SessionResult{}, verifyErr
		}
		return SessionResult{}, apperror.ErrUnauthenticated
	}
	verified, verifyErr := verifyPasswordHashContext(ctx, user.PasswordHash, password)
	if verifyErr != nil {
		return SessionResult{}, verifyErr
	}
	if !verified {
		s.recordDeniedLocalLoginAudit(ctx, user.ID, tenantID, "invalid_password", userAgent, ipAddress)
		return SessionResult{}, apperror.ErrUnauthenticated
	}

	membership, err := s.resolveLocalAdminMembership(ctx, user.ID, tenantID)
	if err != nil {
		if errors.Is(err, apperror.ErrForbidden) {
			s.recordDeniedLocalLoginAudit(ctx, user.ID, tenantID, "missing_admin_membership", userAgent, ipAddress)
		}
		return SessionResult{}, err
	}
	deactivated, err := s.scimUserDeactivated(ctx, membership.TenantID, user.ID)
	if err != nil {
		return SessionResult{}, err
	}
	if deactivated {
		s.recordDeniedLocalLoginAudit(ctx, user.ID, membership.TenantID, "user_deactivated", userAgent, ipAddress)
		return SessionResult{}, apperror.ErrForbidden
	}
	reason := fmt.Sprintf("auth_source=local;must_change_password=%t", user.MustChangePassword)
	if user.MFAEnabled {
		return s.beginMFAChallenge(ctx, user, membership, userAgent, ipAddress, "local_admin_login", reason)
	}
	return s.createSessionWithAudit(ctx, user, membership, userAgent, ipAddress, "local_admin_login", reason)
}

func (s *Service) resolveLocalAdminMembership(ctx context.Context, userID, tenantID string) (models.Membership, error) {
	if tenantID != "" {
		var membership models.Membership
		if err := s.db.WithContext(ctx).First(&membership, "tenant_id = ? AND user_id = ?", tenantID, userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return models.Membership{}, apperror.ErrForbidden
			}
			return models.Membership{}, fmt.Errorf("load local admin membership: %w", err)
		}
		if membership.Role != "owner" && membership.Role != "admin" {
			return models.Membership{}, apperror.ErrForbidden
		}
		return membership, nil
	}
	var memberships []models.Membership
	if err := s.db.WithContext(ctx).
		Where("user_id = ? AND role IN ?", userID, []string{"owner", "admin"}).
		Order("tenant_id").
		Find(&memberships).Error; err != nil {
		return models.Membership{}, fmt.Errorf("list local admin memberships: %w", err)
	}
	if len(memberships) == 0 {
		return models.Membership{}, apperror.ErrForbidden
	}
	if len(memberships) > 1 {
		return models.Membership{}, apperror.Invalidf("tenantId is required when administrator belongs to multiple organizations")
	}
	return memberships[0], nil
}

func (s *Service) recordDeniedLocalLoginAudit(ctx context.Context, userID, tenantID, reason, userAgent, ipAddress string) {
	if tenantID == "" {
		var membership models.Membership
		if err := s.db.WithContext(ctx).Where("user_id = ?", userID).Order("tenant_id").First(&membership).Error; err == nil {
			tenantID = membership.TenantID
		}
	}
	if tenantID == "" {
		return
	}
	_ = s.db.WithContext(ctx).Create(&models.AuditLog{
		TenantID:     tenantID,
		ActorID:      userID,
		Action:       "local_admin_login",
		ResourceType: "session",
		ResourceID:   userID,
		Allowed:      false,
		Reason:       reason,
		IPAddress:    truncate(ipAddress, 128),
		UserAgent:    truncate(userAgent, 512),
	}).Error
}

// ChangeLocalPassword rotates the password of an authenticated auth_source='local'
// administrator, clears must_change_password, revokes all prior sessions for that
// tenant, and returns a fresh rotated session.
func (s *Service) ChangeLocalPassword(ctx context.Context, principal authz.Principal, currentPassword, newPassword, userAgent, ipAddress string) (SessionResult, error) {
	if !s.LocalAdminEnabled() {
		return SessionResult{}, apperror.ErrNotFound
	}
	if principal.CredentialType != "session" {
		return SessionResult{}, apperror.ErrForbidden
	}
	if strings.TrimSpace(currentPassword) == "" {
		return SessionResult{}, apperror.Invalidf("currentPassword is required")
	}
	if err := ValidateLocalPassword(newPassword, s.localPasswordMinLength()); err != nil {
		return SessionResult{}, err
	}
	if currentPassword == newPassword {
		return SessionResult{}, apperror.Invalidf("new password must differ from current password")
	}

	var user models.User
	if err := s.db.WithContext(ctx).First(&user, "id = ?", principal.SubjectID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return SessionResult{}, apperror.ErrUnauthenticated
		}
		return SessionResult{}, fmt.Errorf("load user for password change: %w", err)
	}
	if user.AuthSource != models.AuthSourceLocal || user.PasswordHash == "" {
		return SessionResult{}, apperror.ErrForbidden
	}
	verified, verifyErr := verifyPasswordHashContext(ctx, user.PasswordHash, currentPassword)
	if verifyErr != nil {
		return SessionResult{}, verifyErr
	}
	if !verified {
		_ = s.db.WithContext(ctx).Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      user.ID,
			Action:       "local_admin_password_changed",
			ResourceType: "user",
			ResourceID:   user.ID,
			Allowed:      false,
			Reason:       "invalid_current_password",
			RequestID:    principal.RequestID,
			IPAddress:    truncate(ipAddress, 128),
			UserAgent:    truncate(userAgent, 512),
		}).Error
		return SessionResult{}, apperror.ErrUnauthenticated
	}

	var membership models.Membership
	if err := s.db.WithContext(ctx).First(&membership, "tenant_id = ? AND user_id = ?", principal.TenantID, user.ID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return SessionResult{}, apperror.ErrForbidden
		}
		return SessionResult{}, fmt.Errorf("load membership for password change: %w", err)
	}
	if membership.Role != "owner" && membership.Role != "admin" {
		return SessionResult{}, apperror.ErrForbidden
	}

	// Compute Argon2id hash outside the DB transaction so connections are never
	// held across CPU/memory-hard key derivation.
	newHash, err := hashLocalPasswordContext(ctx, newPassword)
	if err != nil {
		return SessionResult{}, err
	}

	wasForced := user.MustChangePassword
	now := s.currentTime().UTC()
	expiresAt := now.Add(s.signer.ttl)
	sessionID, err := newIdentityID("ses")
	if err != nil {
		return SessionResult{}, err
	}
	tokenID, err := newIdentityID("tok")
	if err != nil {
		return SessionResult{}, err
	}
	token, err := s.signer.issue(sessionClaims{
		Subject:   user.ID,
		TenantID:  membership.TenantID,
		SessionID: sessionID,
		TokenID:   tokenID,
		ExpiresAt: expiresAt,
		IssuedAt:  now,
	})
	if err != nil {
		return SessionResult{}, err
	}

	reason := "voluntary_change"
	if wasForced {
		reason = "first_login_change"
	}
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.User{}).Where("id = ? AND auth_source = ?", user.ID, models.AuthSourceLocal).Updates(map[string]any{
			"password_hash":        newHash,
			"must_change_password": false,
			"password_updated_at":  &now,
			"updated_at":           now,
		}).Error; err != nil {
			return fmt.Errorf("update local password: %w", err)
		}
		var memberships []models.Membership
		if err := tenantdb.Unscoped(tx, "local_admin_password_change_revoke_all_tenants").
			Where("user_id = ?", user.ID).Order("tenant_id").Find(&memberships).Error; err != nil {
			return fmt.Errorf("load user memberships for session revocation: %w", err)
		}
		memberTenantIDs := make([]string, 0, len(memberships)+1)
		seenTenant := false
		for _, m := range memberships {
			memberTenantIDs = append(memberTenantIDs, m.TenantID)
			if m.TenantID == membership.TenantID {
				seenTenant = true
			}
		}
		if !seenTenant {
			memberTenantIDs = append(memberTenantIDs, membership.TenantID)
		}
		if err := tenantdb.Unscoped(tx, "local_admin_password_change_revoke_all_tenants").
			Model(&models.AuthSession{}).
			Where("tenant_id IN ? AND user_id = ? AND revoked_at IS NULL", memberTenantIDs, user.ID).
			Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error; err != nil {
			return fmt.Errorf("revoke prior sessions: %w", err)
		}
		if tx.Migrator().HasTable(&models.APIKey{}) {
			if err := tenantdb.Unscoped(tx, "local_admin_password_change_revoke_all_tenants").
				Model(&models.APIKey{}).
				Where("created_by = ? AND revoked_at IS NULL", user.ID).
				Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error; err != nil {
				return fmt.Errorf("revoke prior api keys: %w", err)
			}
		}
		newSession := models.AuthSession{
			ID:         sessionID,
			UserID:     user.ID,
			TenantID:   membership.TenantID,
			TokenID:    tokenID,
			ExpiresAt:  expiresAt,
			LastSeenAt: now,
			UserAgent:  truncate(userAgent, 512),
			IPAddress:  truncate(ipAddress, 128),
		}
		if err := tx.Create(&newSession).Error; err != nil {
			return fmt.Errorf("create rotated auth session: %w", err)
		}
		if err := tx.Create(&models.AuditLog{
			TenantID:     membership.TenantID,
			ActorID:      user.ID,
			Action:       "local_admin_password_changed",
			ResourceType: "user",
			ResourceID:   user.ID,
			Allowed:      true,
			Reason:       reason,
			RequestID:    principal.RequestID,
			IPAddress:    truncate(ipAddress, 128),
			UserAgent:    truncate(userAgent, 512),
		}).Error; err != nil {
			return fmt.Errorf("record password change audit: %w", err)
		}
		return nil
	}); err != nil {
		return SessionResult{}, err
	}

	user.MustChangePassword = false
	user.PasswordUpdatedAt = &now
	return SessionResult{
		Token:     token,
		ExpiresAt: expiresAt,
		User:      user,
		Principal: authz.Principal{
			SubjectID:          user.ID,
			TenantID:           membership.TenantID,
			CredentialType:     "session",
			CredentialID:       sessionID,
			AuthSource:         models.AuthSourceLocal,
			MustChangePassword: false,
			MFAEnabled:         user.MFAEnabled,
			MFASetupRequired:   s.mfaSetupRequired(models.AuthSourceLocal, user.MFAEnabled),
		},
	}, nil
}
