package identity

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"net/mail"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"golang.org/x/crypto/argon2"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// OWASP Password Storage Cheat Sheet parameters for Argon2id.
	argon2MemoryKiB uint32 = 64 * 1024
	argon2Time      uint32 = 3
	argon2Threads   uint8  = 4
	argon2SaltLen          = 16
	argon2KeyLen    uint32 = 32

	defaultLocalPasswordMinLength = 12
	maxLocalPasswordBytes         = 128
	defaultGeneratedPasswordLen   = 20

	// Cap simultaneous 64 MiB Argon2id derivations (peak ~256 MiB) to prevent
	// memory-exhaustion OOM DoS under concurrent local-admin login floods.
	maxArgon2Concurrency = 4

	// Pre-encoded valid Argon2id PHC string (m=65536, t=3, p=4, 16-byte salt,
	// 32-byte zero digest) used to equalize response timing on unknown emails
	// without cold-start double-derivation.
	dummyLocalAdminHash = "$argon2id$v=19$m=65536,t=3,p=4$MDEyMzQ1Njc4OWFiY2RlZg$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
)

var argon2Sem = make(chan struct{}, maxArgon2Concurrency)

func acquireArgon2Slot(ctx context.Context) (func(), error) {
	if ctx == nil {
		argon2Sem <- struct{}{}
		return func() { <-argon2Sem }, nil
	}
	select {
	case argon2Sem <- struct{}{}:
		return func() { <-argon2Sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func getDummyLocalAdminHash() string {
	return dummyLocalAdminHash
}

// HashLocalPassword encodes password as a PHC Argon2id string using a fresh
// 16-byte random salt.
func HashLocalPassword(password string) (string, error) {
	return hashLocalPasswordContext(context.Background(), password)
}

func hashLocalPasswordContext(ctx context.Context, password string) (string, error) {
	if len(password) == 0 || len(password) > maxLocalPasswordBytes {
		return "", apperror.Invalidf("password length is out of bounds")
	}
	salt := make([]byte, argon2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	release, err := acquireArgon2Slot(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	key := argon2.IDKey([]byte(password), salt, argon2Time, argon2MemoryKiB, argon2Threads, argon2KeyLen)
	return formatArgon2idPHC(argon2MemoryKiB, argon2Time, argon2Threads, salt, key), nil
}

func formatArgon2idPHC(memoryKiB, timeCost uint32, threads uint8, salt, key []byte) string {
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		memoryKiB,
		timeCost,
		threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	)
}

// VerifyPasswordHash checks password against a PHC Argon2id hash in constant
// time while bounding parsed cost parameters against corrupted inputs.
func VerifyPasswordHash(encoded, password string) bool {
	ok, _ := verifyPasswordHashContext(context.Background(), encoded, password)
	return ok
}

func verifyPasswordHashContext(ctx context.Context, encoded, password string) (bool, error) {
	if encoded == "" || password == "" || len(password) > maxLocalPasswordBytes {
		return false, nil
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false, nil
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false, nil
	}
	var mem, timeCost, threads uint64
	for _, field := range strings.Split(parts[3], ",") {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			return false, nil
		}
		parsed, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return false, nil
		}
		switch k {
		case "m":
			mem = parsed
		case "t":
			timeCost = parsed
		case "p":
			threads = parsed
		default:
			return false, nil
		}
	}
	if mem < 8*1024 || mem > 256*1024 || timeCost < 1 || timeCost > 10 || threads < 1 || threads > 16 {
		return false, nil
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 || len(salt) > 64 {
		return false, nil
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) < 16 || len(expected) > 64 {
		return false, nil
	}
	release, err := acquireArgon2Slot(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	derived := argon2.IDKey([]byte(password), salt, uint32(timeCost), uint32(mem), uint8(threads), uint32(len(expected)))
	return subtle.ConstantTimeCompare(derived, expected) == 1, nil
}

// ValidateLocalPassword enforces B25 password strength rules in a single O(n)
// scan: minimum length (at least 12), maximum 128 bytes, no control chars, and
// at least 3 of 4 character classes (upper, lower, digit, symbol).
func ValidateLocalPassword(password string, minLength int) error {
	if minLength < defaultLocalPasswordMinLength {
		minLength = defaultLocalPasswordMinLength
	}
	if len(password) > maxLocalPasswordBytes {
		return apperror.Invalidf("password must be at most %d bytes", maxLocalPasswordBytes)
	}
	if utf8.RuneCountInString(password) < minLength {
		return apperror.Invalidf("password must be at least %d characters", minLength)
	}
	var hasUpper, hasLower, hasDigit, hasSymbol bool
	for _, r := range password {
		if unicode.IsControl(r) {
			return apperror.Invalidf("password must not contain control characters")
		}
		switch {
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsLower(r):
			hasLower = true
		case unicode.IsDigit(r):
			hasDigit = true
		case unicode.IsPunct(r) || unicode.IsSymbol(r):
			hasSymbol = true
		}
	}
	classes := 0
	for _, ok := range []bool{hasUpper, hasLower, hasDigit, hasSymbol} {
		if ok {
			classes++
		}
	}
	if classes < 3 {
		return apperror.Invalidf("password must include at least three of uppercase, lowercase, digits, and symbols")
	}
	return nil
}

// GenerateLocalPassword produces an unbiased random password guaranteed to
// satisfy all four character classes.
func GenerateLocalPassword(length int) (string, error) {
	if length < defaultGeneratedPasswordLen {
		length = defaultGeneratedPasswordLen
	}
	if length > maxLocalPasswordBytes {
		length = maxLocalPasswordBytes
	}
	const (
		upper  = "ABCDEFGHJKLMNPQRSTUVWXYZ"
		lower  = "abcdefghijkmnopqrstuvwxyz"
		digits = "23456789"
		symbol = "!@#$%^&*-_=+"
	)
	all := upper + lower + digits + symbol
	buf := make([]byte, length)
	required := []string{upper, lower, digits, symbol}
	for i, charset := range required {
		ch, err := randomByteFrom(charset)
		if err != nil {
			return "", err
		}
		buf[i] = ch
	}
	for i := len(required); i < length; i++ {
		ch, err := randomByteFrom(all)
		if err != nil {
			return "", err
		}
		buf[i] = ch
	}
	// Fisher-Yates shuffle using crypto/rand.
	for i := length - 1; i > 0; i-- {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			return "", fmt.Errorf("shuffle generated password: %w", err)
		}
		j := int(n.Int64())
		buf[i], buf[j] = buf[j], buf[i]
	}
	return string(buf), nil
}

func randomByteFrom(charset string) (byte, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(charset))))
	if err != nil {
		return 0, fmt.Errorf("generate random character: %w", err)
	}
	return charset[n.Int64()], nil
}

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

		membership := models.Membership{
			TenantID:  tenant.ID,
			UserID:    user.ID,
			Role:      "owner",
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := tx.Create(&membership).Error; err != nil {
			return fmt.Errorf("create local admin membership: %w", err)
		}

		if tx.Migrator().HasTable(&models.AuthorizationRevision{}) {
			rev := models.AuthorizationRevision{TenantID: tenant.ID, Revision: 1, UpdatedAt: now}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "tenant_id"}},
				DoUpdates: clause.Assignments(map[string]any{"revision": gorm.Expr("authorization_revisions.revision + 1"), "updated_at": now}),
			}).Create(&rev).Error; err != nil {
				return fmt.Errorf("bump authorization revision: %w", err)
			}
		}

		if tx.Migrator().HasTable(&models.AuditLog{}) {
			if err := tx.Create(&models.AuditLog{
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
		var memberships []models.Membership
		if err := tx.Where("user_id = ?", user.ID).Order("tenant_id").Find(&memberships).Error; err != nil {
			return fmt.Errorf("load local admin memberships: %w", err)
		}
		tenantIDs := make([]string, 0, len(memberships))
		roles := make([]LocalAdminTenantRole, 0, len(memberships))
		for _, m := range memberships {
			tenantIDs = append(tenantIDs, m.TenantID)
			roles = append(roles, LocalAdminTenantRole{TenantID: m.TenantID, Role: m.Role})
		}
		if len(tenantIDs) > 0 && tx.Migrator().HasTable(&models.AuthSession{}) {
			if err := tx.Model(&models.AuthSession{}).
				Where("tenant_id IN ? AND user_id = ? AND revoked_at IS NULL", tenantIDs, user.ID).
				Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error; err != nil {
				return fmt.Errorf("revoke local admin sessions: %w", err)
			}
		}
		if tx.Migrator().HasTable(&models.APIKey{}) {
			if err := tenantdb.Unscoped(tx, "local_admin_password_reset_revoke_api_keys").
				Model(&models.APIKey{}).
				Where("created_by = ? AND revoked_at IS NULL", user.ID).
				Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error; err != nil {
				return fmt.Errorf("revoke local admin api keys: %w", err)
			}
		}
		for _, m := range memberships {
			if tx.Migrator().HasTable(&models.AuditLog{}) {
				if err := tx.Create(&models.AuditLog{
					TenantID:     m.TenantID,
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
		}
		info = LocalAdminInfo{
			UserID:             user.ID,
			Email:              user.Email,
			DisplayName:        user.DisplayName,
			AuthSource:         user.AuthSource,
			MustChangePassword: true,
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

// ListLocalAdmins returns every auth_source='local' account and its tenant
// memberships in 2 batched queries (O(n), zero N+1, never exposing hashes).
func ListLocalAdmins(ctx context.Context, db *gorm.DB) ([]LocalAdminInfo, error) {
	if db == nil {
		return nil, fmt.Errorf("database is required")
	}
	var users []models.User
	if err := db.WithContext(ctx).
		Select("id, email, display_name, auth_source, must_change_password, password_updated_at, created_at, updated_at").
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
	if err := db.WithContext(ctx).
		Where("user_id IN ?", ids).
		Order("tenant_id").
		Find(&memberships).Error; err != nil {
		return nil, fmt.Errorf("list local admin memberships: %w", err)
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
			PasswordUpdatedAt:  u.PasswordUpdatedAt,
			Memberships:        roles,
			CreatedAt:          u.CreatedAt,
		})
	}
	return result, nil
}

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
	now := time.Now().UTC()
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
		},
	}, nil
}
