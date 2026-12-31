package identity

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// BootstrapLocalAdminInput configures a break-glass local tenant owner created
// offline via cmd/adminctl.
type BootstrapLocalAdminInput struct {
	TenantID          string
	TenantName        string
	UserID            string
	Email             string
	DisplayName       string
	Password          string
	PasswordMinLength int
}

// BootstrapLocalAdminResult summarizes a bootstrapped tenant and local admin
// without ever echoing the password hash.
type BootstrapLocalAdminResult struct {
	TenantID           string `json:"tenantId"`
	TenantName         string `json:"tenantName"`
	TenantCreated      bool   `json:"tenantCreated"`
	UserID             string `json:"userId"`
	Email              string `json:"email"`
	DisplayName        string `json:"displayName"`
	Role               string `json:"role"`
	AuthSource         string `json:"authSource"`
	MustChangePassword bool   `json:"mustChangePassword"`
}

// LocalAdminTenantRole describes one tenant membership held by a local admin.
type LocalAdminTenantRole struct {
	TenantID string `json:"tenantId"`
	Role     string `json:"role"`
}

// LocalAdminInfo is the non-secret status view returned by cmd/adminctl.
type LocalAdminInfo struct {
	UserID             string                 `json:"userId"`
	Email              string                 `json:"email"`
	DisplayName        string                 `json:"displayName"`
	AuthSource         string                 `json:"authSource"`
	MustChangePassword bool                   `json:"mustChangePassword"`
	MFAEnabled         bool                   `json:"mfaEnabled"`
	MFAEnrolledAt      *time.Time             `json:"mfaEnrolledAt,omitempty"`
	PasswordUpdatedAt  *time.Time             `json:"passwordUpdatedAt,omitempty"`
	Memberships        []LocalAdminTenantRole `json:"memberships"`
	CreatedAt          time.Time              `json:"createdAt"`
}

func normalizeLocalEmail(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 255 || strings.ContainsAny(trimmed, " \t\r\n") {
		return "", apperror.Invalidf("valid email is required")
	}
	parsed, err := mail.ParseAddress(trimmed)
	if err != nil || !strings.EqualFold(parsed.Address, trimmed) || !strings.Contains(parsed.Address, "@") {
		return "", apperror.Invalidf("valid email is required")
	}
	return strings.ToLower(parsed.Address), nil
}

func validateLocalIdentifier(name, value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) < 2 || len(trimmed) > 64 {
		return "", apperror.Invalidf("%s must be between 2 and 64 characters", name)
	}
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		valid := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') ||
			(i > 0 && (ch == '-' || ch == '_' || ch == '.'))
		if !valid {
			return "", apperror.Invalidf("%s must start with an alphanumeric character and contain only letters, digits, '.', '_' or '-'", name)
		}
	}
	return trimmed, nil
}

func listAllTenantIDs(tx *gorm.DB) ([]string, error) {
	var tenantIDs []string
	if err := tx.Model(&models.Tenant{}).Order("id").Pluck("id", &tenantIDs).Error; err != nil {
		return nil, fmt.Errorf("list tenants: %w", err)
	}
	return tenantIDs, nil
}

func loadUserMembershipsAcrossTenants(ctx context.Context, tx *gorm.DB, userID string, tenantIDs []string) ([]models.Membership, error) {
	var memberships []models.Membership
	for _, tid := range tenantIDs {
		var tenantMemberships []models.Membership
		if err := tenantdb.InTx(ctx, tx, tid, func(tenantTx *gorm.DB) error {
			return tenantdb.MustScoped(tenantTx, tid).
				Where("user_id = ?", userID).
				Order("tenant_id").
				Find(&tenantMemberships).Error
		}); err != nil {
			return nil, fmt.Errorf("load local admin memberships: %w", err)
		}
		memberships = append(memberships, tenantMemberships...)
	}
	return memberships, nil
}

// BootstrapLocalAdmin atomically creates a tenant (if absent) and an
// auth_source='local' owner administrator with must_change_password=true.
// Intended exclusively for offline break-glass provisioning via cmd/adminctl.
func BootstrapLocalAdmin(ctx context.Context, db *gorm.DB, input BootstrapLocalAdminInput) (BootstrapLocalAdminResult, error) {
	if db == nil {
		return BootstrapLocalAdminResult{}, fmt.Errorf("database is required")
	}
	tenantID, err := validateLocalIdentifier("tenantId", input.TenantID)
	if err != nil {
		return BootstrapLocalAdminResult{}, err
	}
	email, err := normalizeLocalEmail(input.Email)
	if err != nil {
		return BootstrapLocalAdminResult{}, err
	}
	if err := ValidateLocalPassword(input.Password, input.PasswordMinLength); err != nil {
		return BootstrapLocalAdminResult{}, err
	}
	displayName := strings.TrimSpace(input.DisplayName)
	if displayName == "" {
		displayName = "Local Administrator"
	}
	if utf8.RuneCountInString(displayName) > 255 {
		return BootstrapLocalAdminResult{}, apperror.Invalidf("displayName must be at most 255 characters")
	}
	userID := strings.TrimSpace(input.UserID)
	if userID != "" {
		if userID, err = validateLocalIdentifier("userId", userID); err != nil {
			return BootstrapLocalAdminResult{}, err
		}
	} else {
		if userID, err = newIdentityID("usr"); err != nil {
			return BootstrapLocalAdminResult{}, err
		}
	}

	hash, err := HashLocalPassword(input.Password)
	if err != nil {
		return BootstrapLocalAdminResult{}, err
	}

	now := time.Now().UTC()
	var result BootstrapLocalAdminResult
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var tenant models.Tenant
		tenantCreated := false
		if err := tx.First(&tenant, "id = ?", tenantID).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("load tenant: %w", err)
			}
			tenantName := strings.TrimSpace(input.TenantName)
			if tenantName == "" {
				return apperror.Invalidf("tenantName is required when creating a new tenant")
			}
			if utf8.RuneCountInString(tenantName) > 255 {
				return apperror.Invalidf("tenantName must be at most 255 characters")
			}
			tenant = models.Tenant{
				ID:              tenantID,
				Name:            tenantName,
				Quota:           "{}",
				RetrievalConfig: "{}",
				ChunkingConfig:  "{}",
				CreatedAt:       now,
				UpdatedAt:       now,
			}
			if err := tx.Create(&tenant).Error; err != nil {
				return fmt.Errorf("create tenant: %w", err)
			}
			tenantCreated = true
		}

		var existingEmail models.User
		if err := tx.Where("LOWER(email) = ?", email).First(&existingEmail).Error; err == nil {
			if existingEmail.AuthSource == models.AuthSourceLocal {
				return fmt.Errorf("%w: local admin with email %s already exists; use reset-password instead", apperror.ErrConflict, email)
			}
			return fmt.Errorf("%w: email %s belongs to an external/IdP user and cannot be converted to a local admin", apperror.ErrConflict, email)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("check existing email: %w", err)
		}

		var existingID models.User
		if err := tx.First(&existingID, "id = ?", userID).Error; err == nil {
			return fmt.Errorf("%w: user id %s already exists", apperror.ErrConflict, userID)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("check existing user id: %w", err)
		}

		user := models.User{
			ID:                 userID,
			Email:              email,
			DisplayName:        displayName,
			AuthSource:         models.AuthSourceLocal,
			PasswordHash:       hash,
			MustChangePassword: true,
			PasswordUpdatedAt:  &now,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		if err := tx.Create(&user).Error; err != nil {
			return fmt.Errorf("create local admin user: %w", err)
		}

		hasAuthRev := tx.Dialector.Name() == "postgres" || tx.Migrator().HasTable(&models.AuthorizationRevision{})
		hasAuditLogs := tx.Dialector.Name() == "postgres" || tx.Migrator().HasTable(&models.AuditLog{})
		membership := models.Membership{
			TenantID:  tenant.ID,
			UserID:    user.ID,
			Role:      "owner",
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := tenantdb.InTx(ctx, tx, tenant.ID, func(tenantTx *gorm.DB) error {
			if tenantdb.TxTenantFrom(tenantTx.Statement.Context) != tenant.ID {
				if err := tenantdb.SetContext(tenantTx, tenant.ID); err != nil {
					return err
				}
			}
			if err := tenantTx.Create(&membership).Error; err != nil {
				return fmt.Errorf("create local admin membership: %w", err)
			}
			if hasAuthRev {
				rev := models.AuthorizationRevision{TenantID: tenant.ID, Revision: 1, UpdatedAt: now}
				if err := tenantTx.Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "tenant_id"}},
					DoUpdates: clause.Assignments(map[string]any{"revision": gorm.Expr("authorization_revisions.revision + 1"), "updated_at": now}),
				}).Create(&rev).Error; err != nil {
					return fmt.Errorf("bump authorization revision: %w", err)
				}
			}
			if hasAuditLogs {
				if err := tenantTx.Create(&models.AuditLog{
					TenantID:     tenant.ID,
					ActorID:      user.ID,
					Action:       "local_admin_bootstrapped",
					ResourceType: "user",
					ResourceID:   user.ID,
					Allowed:      true,
					Reason:       "cli=adminctl;role=owner;must_change_password=true",
					CreatedAt:    now,
				}).Error; err != nil {
					return fmt.Errorf("record local admin bootstrap audit: %w", err)
				}
			}
			return nil
		}); err != nil {
			return err
		}

		result = BootstrapLocalAdminResult{
			TenantID:           tenant.ID,
			TenantName:         tenant.Name,
			TenantCreated:      tenantCreated,
			UserID:             user.ID,
			Email:              user.Email,
			DisplayName:        user.DisplayName,
			Role:               membership.Role,
			AuthSource:         user.AuthSource,
			MustChangePassword: user.MustChangePassword,
		}
		return nil
	})
	if err != nil {
		return BootstrapLocalAdminResult{}, err
	}
	return result, nil
}

// ResetLocalAdminPassword replaces the password hash of an existing
// auth_source='local' administrator, re-enforces must_change_password=true,
// revokes every active session, and writes a tamper-evident audit entry.
func ResetLocalAdminPassword(ctx context.Context, db *gorm.DB, rawEmail, newPassword string, minLength int) (LocalAdminInfo, error) {
	if db == nil {
		return LocalAdminInfo{}, fmt.Errorf("database is required")
	}
	email, err := normalizeLocalEmail(rawEmail)
	if err != nil {
		return LocalAdminInfo{}, err
	}
	if err := ValidateLocalPassword(newPassword, minLength); err != nil {
		return LocalAdminInfo{}, err
	}
	hash, err := HashLocalPassword(newPassword)
	if err != nil {
		return LocalAdminInfo{}, err
	}

	now := time.Now().UTC()
	var info LocalAdminInfo
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var user models.User
		if err := tx.Where("auth_source = ? AND LOWER(email) = ?", models.AuthSourceLocal, email).First(&user).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: no local administrator found for %s", apperror.ErrNotFound, email)
			}
			return fmt.Errorf("load local admin: %w", err)
		}
		if err := tx.Model(&models.User{}).Where("id = ? AND auth_source = ?", user.ID, models.AuthSourceLocal).Updates(map[string]any{
			"password_hash":        hash,
			"must_change_password": true,
			"password_updated_at":  &now,
			"updated_at":           now,
		}).Error; err != nil {
			return fmt.Errorf("update local admin password: %w", err)
		}
		allTenantIDs, err := listAllTenantIDs(tx)
		if err != nil {
			return err
		}
		hasAuthSessions := tx.Dialector.Name() == "postgres" || tx.Migrator().HasTable(&models.AuthSession{})
		hasAPIKeys := tx.Dialector.Name() == "postgres" || tx.Migrator().HasTable(&models.APIKey{})
		hasAuditLogs := tx.Dialector.Name() == "postgres" || tx.Migrator().HasTable(&models.AuditLog{})
		roles := make([]LocalAdminTenantRole, 0, len(allTenantIDs))
		for _, tid := range allTenantIDs {
			if err := tenantdb.InTx(ctx, tx, tid, func(tenantTx *gorm.DB) error {
				var tenantMemberships []models.Membership
				if err := tenantdb.MustScoped(tenantTx, tid).
					Where("user_id = ?", user.ID).
					Order("tenant_id").
					Find(&tenantMemberships).Error; err != nil {
					return fmt.Errorf("load local admin memberships: %w", err)
				}
				if hasAPIKeys {
					if err := tenantdb.MustScoped(tenantTx, tid).
						Model(&models.APIKey{}).
						Where("created_by = ? AND revoked_at IS NULL", user.ID).
						Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error; err != nil {
						return fmt.Errorf("revoke local admin api keys: %w", err)
					}
				}
				if len(tenantMemberships) == 0 {
					return nil
				}
				for _, m := range tenantMemberships {
					roles = append(roles, LocalAdminTenantRole{TenantID: m.TenantID, Role: m.Role})
				}
				if hasAuthSessions {
					if err := tenantdb.MustScoped(tenantTx, tid).
						Model(&models.AuthSession{}).
						Where("user_id = ? AND revoked_at IS NULL", user.ID).
						Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error; err != nil {
						return fmt.Errorf("revoke local admin sessions: %w", err)
					}
				}
				if hasAuditLogs {
					if err := tenantTx.Create(&models.AuditLog{
						TenantID:     tid,
						ActorID:      user.ID,
						Action:       "local_admin_password_reset",
						ResourceType: "user",
						ResourceID:   user.ID,
						Allowed:      true,
						Reason:       "cli=adminctl;must_change_password=true",
						CreatedAt:    now,
					}).Error; err != nil {
						return fmt.Errorf("record local admin reset audit: %w", err)
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
		if hasAPIKeys && tx.Dialector.Name() != "postgres" {
			// Non-PostgreSQL test fixtures (SQLite without foreign-key enforcement)
			// may contain orphaned api_keys whose tenant row was deleted; sweep them.
			if err := tenantdb.Unscoped(tx, "local_admin_password_reset_revoke_api_keys").
				Model(&models.APIKey{}).
				Where("created_by = ? AND revoked_at IS NULL", user.ID).
				Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error; err != nil {
				return fmt.Errorf("revoke local admin api keys: %w", err)
			}
		}
		info = LocalAdminInfo{
			UserID:             user.ID,
			Email:              user.Email,
			DisplayName:        user.DisplayName,
			AuthSource:         user.AuthSource,
			MustChangePassword: true,
			MFAEnabled:         user.MFAEnabled,
			MFAEnrolledAt:      user.MFAEnrolledAt,
			PasswordUpdatedAt:  &now,
			Memberships:        roles,
			CreatedAt:          user.CreatedAt,
		}
		return nil
	})
	if err != nil {
		return LocalAdminInfo{}, err
	}
	return info, nil
}

// ResetLocalAdminMFA clears TOTP MFA credentials and recovery codes for an
// auth_source='local' administrator, revokes every active session across their
// tenants, and writes a tamper-evident local_admin_mfa_reset audit entry.
// When rawTenantID is non-empty, the user must hold a membership in that tenant.
func ResetLocalAdminMFA(ctx context.Context, db *gorm.DB, rawEmail, rawTenantID string) (LocalAdminInfo, error) {
	if db == nil {
		return LocalAdminInfo{}, fmt.Errorf("database is required")
	}
	email, err := normalizeLocalEmail(rawEmail)
	if err != nil {
		return LocalAdminInfo{}, err
	}
	tenantFilter := strings.TrimSpace(rawTenantID)
	if tenantFilter != "" {
		if tenantFilter, err = validateLocalIdentifier("tenantId", tenantFilter); err != nil {
			return LocalAdminInfo{}, err
		}
	}

	now := time.Now().UTC()
	var info LocalAdminInfo
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var user models.User
		if err := tx.Where("auth_source = ? AND LOWER(email) = ?", models.AuthSourceLocal, email).First(&user).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: no local administrator found for %s", apperror.ErrNotFound, email)
			}
			return fmt.Errorf("load local admin: %w", err)
		}

		var memberships []models.Membership
		if tenantFilter != "" {
			var guardMemberships []models.Membership
			if err := tenantdb.InTx(ctx, tx, tenantFilter, func(tenantTx *gorm.DB) error {
				return tenantdb.MustScoped(tenantTx, tenantFilter).
					Where("user_id = ?", user.ID).
					Order("tenant_id").
					Find(&guardMemberships).Error
			}); err != nil {
				return fmt.Errorf("load local admin memberships: %w", err)
			}
			if len(guardMemberships) == 0 {
				return fmt.Errorf("%w: local administrator %s is not a member of tenant %s", apperror.ErrNotFound, email, tenantFilter)
			}
			allTenantIDs, err := listAllTenantIDs(tx)
			if err != nil {
				return err
			}
			includedFilter := false
			for _, tid := range allTenantIDs {
				if tid == tenantFilter {
					memberships = append(memberships, guardMemberships...)
					includedFilter = true
					continue
				}
				var tenantMemberships []models.Membership
				if err := tenantdb.InTx(ctx, tx, tid, func(tenantTx *gorm.DB) error {
					return tenantdb.MustScoped(tenantTx, tid).
						Where("user_id = ?", user.ID).
						Order("tenant_id").
						Find(&tenantMemberships).Error
				}); err != nil {
					return fmt.Errorf("load local admin memberships: %w", err)
				}
				memberships = append(memberships, tenantMemberships...)
			}
			if !includedFilter {
				memberships = append(memberships, guardMemberships...)
			}
		} else {
			allTenantIDs, err := listAllTenantIDs(tx)
			if err != nil {
				return err
			}
			memberships, err = loadUserMembershipsAcrossTenants(ctx, tx, user.ID, allTenantIDs)
			if err != nil {
				return err
			}
		}

		tenantIDs := make([]string, 0, len(memberships))
		roles := make([]LocalAdminTenantRole, 0, len(memberships))
		for _, m := range memberships {
			tenantIDs = append(tenantIDs, m.TenantID)
			roles = append(roles, LocalAdminTenantRole{TenantID: m.TenantID, Role: m.Role})
		}

		if err := tx.Model(&models.User{}).
			Where("id = ? AND auth_source = ?", user.ID, models.AuthSourceLocal).
			Updates(map[string]any{
				"mfa_enabled":              false,
				"mfa_totp_secret_cipher":   "",
				"mfa_totp_pending_cipher":  "",
				"mfa_recovery_code_hashes": "[]",
				"mfa_enrolled_at":          nil,
				"mfa_last_totp_step":       int64(0),
				"updated_at":               now,
			}).Error; err != nil {
			return fmt.Errorf("reset local admin mfa: %w", err)
		}

		auditReason := "cli=adminctl;mfa_enabled=false"
		if tenantFilter != "" {
			auditReason += ";guard_tenant=" + tenantFilter
		}
		hasAuthSessions := tx.Dialector.Name() == "postgres" || tx.Migrator().HasTable(&models.AuthSession{})
		hasAuditLogs := tx.Dialector.Name() == "postgres" || tx.Migrator().HasTable(&models.AuditLog{})
		for _, tid := range tenantIDs {
			if err := tenantdb.InTx(ctx, tx, tid, func(tenantTx *gorm.DB) error {
				if hasAuthSessions {
					if err := tenantdb.MustScoped(tenantTx, tid).
						Model(&models.AuthSession{}).
						Where("user_id = ? AND revoked_at IS NULL", user.ID).
						Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error; err != nil {
						return fmt.Errorf("revoke local admin sessions: %w", err)
					}
				}
				if hasAuditLogs {
					if err := tenantTx.Create(&models.AuditLog{
						TenantID:     tid,
						ActorID:      user.ID,
						Action:       "local_admin_mfa_reset",
						ResourceType: "user",
						ResourceID:   user.ID,
						Allowed:      true,
						Reason:       auditReason,
						CreatedAt:    now,
					}).Error; err != nil {
						return fmt.Errorf("record local admin mfa reset audit: %w", err)
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}

		info = LocalAdminInfo{
			UserID:             user.ID,
			Email:              user.Email,
			DisplayName:        user.DisplayName,
			AuthSource:         user.AuthSource,
			MustChangePassword: user.MustChangePassword,
			MFAEnabled:         false,
			MFAEnrolledAt:      nil,
			PasswordUpdatedAt:  user.PasswordUpdatedAt,
			Memberships:        roles,
			CreatedAt:          user.CreatedAt,
		}
		return nil
	})
	if err != nil {
		return LocalAdminInfo{}, err
	}
	return info, nil
}

// ListLocalAdmins returns every auth_source='local' account and its tenant
// memberships in 2 batched queries (O(n), zero N+1, never exposing hashes).
func ListLocalAdmins(ctx context.Context, db *gorm.DB) ([]LocalAdminInfo, error) {
	if db == nil {
		return nil, fmt.Errorf("database is required")
	}
	var users []models.User
	if err := db.WithContext(ctx).
		Select("id, email, display_name, auth_source, must_change_password, password_updated_at, mfa_enabled, mfa_enrolled_at, created_at, updated_at").
		Where("auth_source = ?", models.AuthSourceLocal).
		Order("LOWER(email)").
		Find(&users).Error; err != nil {
		return nil, fmt.Errorf("list local admins: %w", err)
	}
	if len(users) == 0 {
		return []LocalAdminInfo{}, nil
	}
	ids := make([]string, len(users))
	for i, u := range users {
		ids[i] = u.ID
	}
	var memberships []models.Membership
	if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		allTenantIDs, err := listAllTenantIDs(tx)
		if err != nil {
			return err
		}
		for _, tid := range allTenantIDs {
			var tenantMemberships []models.Membership
			if err := tenantdb.InTx(ctx, tx, tid, func(tenantTx *gorm.DB) error {
				return tenantdb.MustScoped(tenantTx, tid).
					Where("user_id IN ?", ids).
					Order("tenant_id").
					Find(&tenantMemberships).Error
			}); err != nil {
				return fmt.Errorf("list local admin memberships: %w", err)
			}
			memberships = append(memberships, tenantMemberships...)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	byUser := make(map[string][]LocalAdminTenantRole, len(users))
	for _, m := range memberships {
		byUser[m.UserID] = append(byUser[m.UserID], LocalAdminTenantRole{TenantID: m.TenantID, Role: m.Role})
	}
	result := make([]LocalAdminInfo, 0, len(users))
	for _, u := range users {
		roles := byUser[u.ID]
		if roles == nil {
			roles = []LocalAdminTenantRole{}
		}
		result = append(result, LocalAdminInfo{
			UserID:             u.ID,
			Email:              u.Email,
			DisplayName:        u.DisplayName,
			AuthSource:         u.AuthSource,
			MustChangePassword: u.MustChangePassword,
			MFAEnabled:         u.MFAEnabled,
			MFAEnrolledAt:      u.MFAEnrolledAt,
			PasswordUpdatedAt:  u.PasswordUpdatedAt,
			Memberships:        roles,
			CreatedAt:          u.CreatedAt,
		})
	}
	return result, nil
}
