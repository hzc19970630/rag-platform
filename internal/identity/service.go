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
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

const (
	DefaultDevUserID   = "dev-user"
	DefaultDevTenantID = "dev-tenant"
)

type Service struct {
	db                *gorm.DB
	cfg               AuthOptions
	signer            *tokenSigner
	oidc              *OIDCClient
	ldap              LDAPDirectory
	onAuthzChanged    func(context.Context, string) error
	hasUsersTable     atomic.Bool
	hasSCIMUsersTable atomic.Bool
}

func (s *Service) hasUsers(ctx context.Context) bool {
	if s == nil || s.db == nil {
		return false
	}
	if s.hasUsersTable.Load() {
		return true
	}
	if s.db.WithContext(ctx).Migrator().HasTable(&models.User{}) {
		s.hasUsersTable.Store(true)
		return true
	}
	return false
}

func (s *Service) hasSCIMUsers(ctx context.Context) bool {
	if s == nil || s.db == nil {
		return false
	}
	if s.hasSCIMUsersTable.Load() {
		return true
	}
	if s.db.WithContext(ctx).Migrator().HasTable(&models.SCIMUser{}) {
		s.hasSCIMUsersTable.Store(true)
		return true
	}
	return false
}

type SessionResult struct {
	Token     string          `json:"token"`
	ExpiresAt time.Time       `json:"expiresAt"`
	User      models.User     `json:"user"`
	Principal authz.Principal `json:"principal"`
}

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

func NewService(db *gorm.DB, cfg AuthOptions) (*Service, error) {
	signer, err := newTokenSigner(cfg)
	if err != nil {
		return nil, err
	}
	service := &Service{db: db, cfg: cfg, signer: signer}
	if cfg.OIDC.Enabled {
		service.oidc = NewOIDCClient(cfg.OIDC)
	}
	if cfg.LDAP.Enabled {
		service.ldap = NewLDAPClient(cfg.LDAP)
	}
	return service, nil
}

func (s *Service) OIDCEnabled() bool { return s.oidc != nil && s.oidc.Enabled() }

func (s *Service) LDAPEnabled() bool { return s.ldap != nil && s.cfg.LDAP.Enabled }

func (s *Service) OIDCIssuer() string { return s.cfg.OIDC.Issuer }

// SetAuthorizationChangedHook registers a callback (typically authz.Service.BumpRevision)
// invoked whenever IdP group mapping adds or changes a tenant membership role.
func (s *Service) SetAuthorizationChangedHook(hook func(context.Context, string) error) {
	s.onAuthzChanged = hook
}

func (s *Service) notifyAuthorizationChanged(ctx context.Context, tenantID string) error {
	if s.onAuthzChanged == nil {
		return nil
	}
	return s.onAuthzChanged(ctx, tenantID)
}

// BeginOIDC creates the state, nonce and PKCE verifier for one login attempt.
// The caller stores them in short-lived HttpOnly cookies and verifies that the
// callback state matches before exchanging the code.
func (s *Service) BeginOIDC(ctx context.Context) (authorizationURL, state, nonce, verifier string, err error) {
	if !s.OIDCEnabled() {
		return "", "", "", "", fmt.Errorf("OIDC is not enabled")
	}
	state, err = randomToken(24)
	if err != nil {
		return "", "", "", "", err
	}
	nonce, err = randomToken(24)
	if err != nil {
		return "", "", "", "", err
	}
	verifier, err = randomToken(48)
	if err != nil {
		return "", "", "", "", err
	}
	authorizationURL, err = s.oidc.AuthorizationURL(ctx, state, nonce, verifier)
	if err != nil {
		return "", "", "", "", err
	}
	return authorizationURL, state, nonce, verifier, nil
}

func (s *Service) CompleteOIDC(ctx context.Context, code, verifier, nonce, userAgent, ipAddress string) (SessionResult, error) {
	if !s.OIDCEnabled() {
		return SessionResult{}, fmt.Errorf("OIDC is not enabled")
	}
	identity, err := s.oidc.Exchange(ctx, code, verifier, nonce)
	if err != nil {
		return SessionResult{}, err
	}
	user, membership, err := s.resolveOIDCUserWithMetadata(ctx, identity, userAgent, ipAddress)
	if err != nil {
		return SessionResult{}, err
	}
	return s.createSession(ctx, user, membership, userAgent, ipAddress)
}

// resolveOIDCUser is the tenant mapping and closed-registration policy. A user
// is only linked by email when the provider says the email is verified, and a
// membership is never invented unless OIDC_AUTO_PROVISION is explicitly on.
func (s *Service) resolveOIDCUser(ctx context.Context, identity OIDCIdentity) (models.User, models.Membership, error) {
	return s.resolveOIDCUserWithMetadata(ctx, identity, "", "")
}

func (s *Service) resolveOIDCUserWithMetadata(ctx context.Context, identity OIDCIdentity, userAgent, ipAddress string) (models.User, models.Membership, error) {
	tenantID := strings.TrimSpace(identity.TenantID)
	if tenantID == "" {
		tenantID = strings.TrimSpace(s.cfg.OIDC.DefaultTenant)
	}
	if tenantID == "" {
		return models.User{}, models.Membership{}, fmt.Errorf("OIDC identity did not provide a tenant mapping")
	}
	var tenant models.Tenant
	if err := s.db.WithContext(ctx).First(&tenant, "id = ?", tenantID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.User{}, models.Membership{}, apperror.ErrForbidden
		}
		return models.User{}, models.Membership{}, fmt.Errorf("load oidc tenant: %w", err)
	}

	hasRoleMap := s.oidc != nil && s.oidc.HasGroupRoleMap()
	mappedRole := ""
	roleMatched := true
	if hasRoleMap {
		mappedRole, roleMatched = s.oidc.RoleForGroups(identity.Groups)
	}

	user, byVerifiedEmail, err := s.lookupOIDCUser(ctx, identity)
	if err != nil {
		return models.User{}, models.Membership{}, err
	}

	if user.ID != "" {
		deactivated, err := s.scimUserDeactivated(ctx, tenantID, user.ID)
		if err != nil {
			return models.User{}, models.Membership{}, err
		}
		if deactivated {
			return models.User{}, models.Membership{}, apperror.ErrForbidden
		}
	}

	// Fail closed when OIDC group mapping is enabled and no mapped group or
	// default role matched. If this user already held a membership in this
	// tenant, revoke active sessions before returning forbidden so removed IdP
	// groups cannot linger.
	if hasRoleMap && !roleMatched {
		if user.ID != "" {
			if err := s.denyUnmappedOIDCLogin(ctx, tenantID, user.ID, userAgent, ipAddress); err != nil {
				return models.User{}, models.Membership{}, err
			}
		}
		return models.User{}, models.Membership{}, apperror.ErrForbidden
	}

	if user.ID == "" {
		if !s.cfg.OIDC.AutoProvision {
			return models.User{}, models.Membership{}, apperror.ErrForbidden
		}
		id, idErr := newIdentityID("usr")
		if idErr != nil {
			return models.User{}, models.Membership{}, idErr
		}
		email := identity.Email
		if email == "" {
			email = identity.Subject + "@" + hostOf(identity.Issuer)
		}
		user = models.User{ID: id, Email: email, DisplayName: firstNonEmpty(identity.Name, email), OIDCIssuer: identity.Issuer, OIDCSubject: identity.Subject}
		if createErr := s.db.WithContext(ctx).Create(&user).Error; createErr != nil {
			return models.User{}, models.Membership{}, fmt.Errorf("create oidc user: %w", createErr)
		}
	} else if byVerifiedEmail {
		user.OIDCIssuer = identity.Issuer
		user.OIDCSubject = identity.Subject
		user.DisplayName = firstNonEmpty(identity.Name, user.DisplayName)
		if updateErr := s.db.WithContext(ctx).Save(&user).Error; updateErr != nil {
			return models.User{}, models.Membership{}, fmt.Errorf("link oidc identity: %w", updateErr)
		}
	} else {
		updates := map[string]any{"email": firstNonEmpty(identity.Email, user.Email), "display_name": firstNonEmpty(identity.Name, user.DisplayName)}
		if err := s.db.WithContext(ctx).Model(&user).Updates(updates).Error; err != nil {
			return models.User{}, models.Membership{}, fmt.Errorf("update oidc user: %w", err)
		}
	}

	targetRole := mappedRole
	if !hasRoleMap {
		targetRole = firstNonEmpty(strings.ToLower(strings.TrimSpace(s.cfg.OIDC.DefaultRole)), "member")
	}

	var membership models.Membership
	if err := s.db.WithContext(ctx).First(&membership, "tenant_id = ? AND user_id = ?", tenantID, user.ID).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return models.User{}, models.Membership{}, fmt.Errorf("load oidc membership: %w", err)
		}
		if !s.cfg.OIDC.AutoProvision {
			return models.User{}, models.Membership{}, apperror.ErrForbidden
		}
		membership = models.Membership{TenantID: tenantID, UserID: user.ID, Role: targetRole}
		if err := s.db.WithContext(ctx).Create(&membership).Error; err != nil {
			return models.User{}, models.Membership{}, fmt.Errorf("create oidc membership: %w", err)
		}
		if err := s.syncUserDepartmentsFromGroups(ctx, tenantID, user.ID, identity.Groups, models.DepartmentSourceOIDC); err != nil {
			return models.User{}, models.Membership{}, err
		}
		if err := s.notifyAuthorizationChanged(ctx, tenantID); err != nil {
			return models.User{}, models.Membership{}, err
		}
		return user, membership, nil
	}

	if hasRoleMap && membership.Role != mappedRole {
		if err := s.syncOIDCMembershipRole(ctx, &membership, mappedRole, userAgent, ipAddress); err != nil {
			return models.User{}, models.Membership{}, err
		}
		if err := s.notifyAuthorizationChanged(ctx, tenantID); err != nil {
			return models.User{}, models.Membership{}, err
		}
	}
	if err := s.syncUserDepartmentsFromGroups(ctx, tenantID, user.ID, identity.Groups, models.DepartmentSourceOIDC); err != nil {
		return models.User{}, models.Membership{}, err
	}
	return user, membership, nil
}

func (s *Service) lookupOIDCUser(ctx context.Context, identity OIDCIdentity) (models.User, bool, error) {
	var user models.User
	err := s.db.WithContext(ctx).Where("oidc_issuer = ? AND oidc_subject = ?", identity.Issuer, identity.Subject).First(&user).Error
	if err == nil {
		return user, false, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return models.User{}, false, fmt.Errorf("load oidc user: %w", err)
	}
	if identity.Email == "" {
		return models.User{}, false, nil
	}
	var byEmail models.User
	if lookupErr := s.db.WithContext(ctx).Where("LOWER(email) = ? AND auth_source <> ?", strings.ToLower(identity.Email), models.AuthSourceLocal).First(&byEmail).Error; lookupErr != nil {
		if errors.Is(lookupErr, gorm.ErrRecordNotFound) {
			return models.User{}, false, nil
		}
		return models.User{}, false, fmt.Errorf("lookup user by email: %w", lookupErr)
	}
	if !identity.EmailVerified {
		return models.User{}, false, fmt.Errorf("email is not verified by the OIDC provider")
	}
	return byEmail, true, nil
}

func (s *Service) denyUnmappedOIDCLogin(ctx context.Context, tenantID, userID, userAgent, ipAddress string) error {
	var membership models.Membership
	if err := s.db.WithContext(ctx).First(&membership, "tenant_id = ? AND user_id = ?", tenantID, userID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("check unmapped oidc membership: %w", err)
	}
	now := time.Now()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := revokeUserTenantSessions(tx, tenantID, userID, now); err != nil {
			return fmt.Errorf("revoke unmapped oidc sessions: %w", err)
		}
		if err := tx.Create(&models.AuditLog{
			TenantID: tenantID, ActorID: userID, Action: "login",
			ResourceType: "session", ResourceID: userID, Allowed: false,
			Reason: "oidc_group_role_unmapped", IPAddress: truncate(ipAddress, 128), UserAgent: truncate(userAgent, 512),
		}).Error; err != nil {
			return fmt.Errorf("record denied oidc audit: %w", err)
		}
		return nil
	})
}

func (s *Service) syncOIDCMembershipRole(ctx context.Context, membership *models.Membership, nextRole, userAgent, ipAddress string) error {
	previousRole := membership.Role
	downgraded := roleRank(nextRole) < roleRank(previousRole)
	now := time.Now()
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.Membership{}).
			Where("tenant_id = ? AND user_id = ?", membership.TenantID, membership.UserID).
			Updates(map[string]any{"role": nextRole, "updated_at": now}).Error; err != nil {
			return fmt.Errorf("update oidc membership role: %w", err)
		}
		if downgraded {
			if err := revokeUserTenantSessions(tx, membership.TenantID, membership.UserID, now); err != nil {
				return fmt.Errorf("revoke downgraded oidc sessions: %w", err)
			}
		}
		if err := tx.Create(&models.AuditLog{
			TenantID: membership.TenantID, ActorID: membership.UserID, Action: "update_member",
			ResourceType: "membership", ResourceID: membership.UserID, Allowed: true,
			Reason: fmt.Sprintf("oidc_group_role_sync:%s->%s", previousRole, nextRole), IPAddress: truncate(ipAddress, 128), UserAgent: truncate(userAgent, 512),
		}).Error; err != nil {
			return fmt.Errorf("record oidc role sync audit: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	membership.Role = nextRole
	return nil
}

func revokeUserTenantSessions(tx *gorm.DB, tenantID, userID string, now time.Time) error {
	return tx.Model(&models.AuthSession{}).
		Where("tenant_id = ? AND user_id = ? AND revoked_at IS NULL", tenantID, userID).
		Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error
}

func (s *Service) LoginDevelopment(ctx context.Context, userID, tenantID, userAgent, ipAddress string) (SessionResult, error) {
	if !s.cfg.DevAuthEnabled {
		return SessionResult{}, apperror.ErrUnauthenticated
	}
	var membership models.Membership
	if err := s.db.WithContext(ctx).First(&membership, "tenant_id = ? AND user_id = ?", tenantID, userID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return SessionResult{}, apperror.ErrForbidden
		}
		return SessionResult{}, fmt.Errorf("load development membership: %w", err)
	}
	var user models.User
	if err := s.db.WithContext(ctx).First(&user, "id = ?", userID).Error; err != nil {
		return SessionResult{}, fmt.Errorf("load development user: %w", err)
	}
	return s.createSession(ctx, user, membership, userAgent, ipAddress)
}

func (s *Service) createSession(ctx context.Context, user models.User, membership models.Membership, userAgent, ipAddress string) (SessionResult, error) {
	return s.createSessionWithAudit(ctx, user, membership, userAgent, ipAddress, "login", "credential_type=session")
}

func (s *Service) createSessionWithAudit(ctx context.Context, user models.User, membership models.Membership, userAgent, ipAddress, auditAction, auditReason string) (SessionResult, error) {
	now := time.Now()
	expiresAt := now.Add(s.signer.ttl)
	sessionID, err := newIdentityID("ses")
	if err != nil {
		return SessionResult{}, err
	}
	tokenID, err := newIdentityID("tok")
	if err != nil {
		return SessionResult{}, err
	}
	token, err := s.signer.issue(sessionClaims{Subject: user.ID, TenantID: membership.TenantID, SessionID: sessionID, TokenID: tokenID, ExpiresAt: expiresAt, IssuedAt: now})
	if err != nil {
		return SessionResult{}, err
	}
	session := models.AuthSession{ID: sessionID, UserID: user.ID, TenantID: membership.TenantID, TokenID: tokenID, ExpiresAt: expiresAt, LastSeenAt: now, UserAgent: truncate(userAgent, 512), IPAddress: truncate(ipAddress, 128)}
	if err := s.db.WithContext(ctx).Create(&session).Error; err != nil {
		return SessionResult{}, fmt.Errorf("create auth session: %w", err)
	}
	if err := s.db.WithContext(ctx).Create(&models.AuditLog{TenantID: membership.TenantID, ActorID: user.ID, Action: auditAction, ResourceType: "session", ResourceID: sessionID, Allowed: true, Reason: auditReason, IPAddress: truncate(ipAddress, 128), UserAgent: truncate(userAgent, 512)}).Error; err != nil {
		return SessionResult{}, fmt.Errorf("record login audit: %w", err)
	}
	authSource := user.AuthSource
	if authSource == "" {
		authSource = models.AuthSourceExternal
	}
	return SessionResult{
		Token:     token,
		ExpiresAt: expiresAt,
		User:      user,
		Principal: authz.Principal{
			SubjectID:          user.ID,
			TenantID:           membership.TenantID,
			CredentialType:     "session",
			CredentialID:       sessionID,
			AuthSource:         authSource,
			MustChangePassword: authSource == models.AuthSourceLocal && user.MustChangePassword,
		},
	}, nil
}

type sessionWithUser struct {
	ID                 string
	UserID             string
	TenantID           string
	TokenID            string
	ExpiresAt          time.Time
	AuthSource         string
	MustChangePassword bool
}

func (s *Service) loadActiveSessionWithUser(ctx context.Context, tokenID string) (sessionWithUser, error) {
	if s.db.Dialector.Name() != "postgres" && !s.db.Migrator().HasTable(&models.User{}) {
		var session models.AuthSession
		if err := s.db.WithContext(ctx).Where("token_id = ? AND revoked_at IS NULL", tokenID).First(&session).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return sessionWithUser{}, apperror.ErrUnauthenticated
			}
			return sessionWithUser{}, fmt.Errorf("load auth session: %w", err)
		}
		return sessionWithUser{
			ID: session.ID, UserID: session.UserID, TenantID: session.TenantID,
			TokenID: session.TokenID, ExpiresAt: session.ExpiresAt, AuthSource: models.AuthSourceExternal,
		}, nil
	}
	var row sessionWithUser
	tx := s.db.WithContext(ctx).Table("auth_sessions").
		Select("auth_sessions.id, auth_sessions.user_id, auth_sessions.tenant_id, auth_sessions.token_id, auth_sessions.expires_at, COALESCE(users.auth_source, 'external') AS auth_source, COALESCE(users.must_change_password, FALSE) AS must_change_password").
		Joins("LEFT JOIN users ON users.id = auth_sessions.user_id").
		Where("auth_sessions.token_id = ? AND auth_sessions.revoked_at IS NULL", tokenID).
		Limit(1).
		Find(&row)
	if tx.Error != nil {
		return sessionWithUser{}, fmt.Errorf("load auth session: %w", tx.Error)
	}
	if tx.RowsAffected == 0 || row.ID == "" {
		return sessionWithUser{}, apperror.ErrUnauthenticated
	}
	return row, nil
}

func (s *Service) Authenticate(ctx context.Context, rawToken string) (authz.Principal, error) {
	claims, err := s.signer.verify(rawToken)
	if err != nil {
		return authz.Principal{}, apperror.ErrUnauthenticated
	}
	session, err := s.loadActiveSessionWithUser(ctx, claims.TokenID)
	if err != nil {
		return authz.Principal{}, err
	}
	if !session.ExpiresAt.After(time.Now()) || session.UserID != claims.Subject || session.TenantID != claims.TenantID {
		return authz.Principal{}, apperror.ErrUnauthenticated
	}
	// Turning LOCAL_ADMIN_LOGIN_ENABLED=false immediately invalidates existing
	// local break-glass sessions instead of waiting for JWT expiry.
	if session.AuthSource == models.AuthSourceLocal && !s.LocalAdminEnabled() {
		return authz.Principal{}, apperror.ErrUnauthenticated
	}
	_ = s.db.WithContext(ctx).Model(&models.AuthSession{}).Where("id = ?", session.ID).Updates(map[string]any{"last_seen_at": time.Now(), "updated_at": time.Now()}).Error
	return authz.Principal{
		SubjectID:          session.UserID,
		TenantID:           session.TenantID,
		CredentialType:     "session",
		CredentialID:       session.ID,
		AuthSource:         session.AuthSource,
		MustChangePassword: session.AuthSource == models.AuthSourceLocal && session.MustChangePassword,
	}, nil
}

func (s *Service) Refresh(ctx context.Context, rawToken string) (string, time.Time, error) {
	claims, err := s.signer.verify(rawToken)
	if err != nil {
		return "", time.Time{}, apperror.ErrUnauthenticated
	}
	session, err := s.loadActiveSessionWithUser(ctx, claims.TokenID)
	if err != nil {
		return "", time.Time{}, err
	}
	if !session.ExpiresAt.After(time.Now()) {
		return "", time.Time{}, apperror.ErrUnauthenticated
	}
	if session.AuthSource == models.AuthSourceLocal {
		if !s.LocalAdminEnabled() {
			return "", time.Time{}, apperror.ErrUnauthenticated
		}
		if session.MustChangePassword {
			return "", time.Time{}, apperror.ErrPasswordChangeRequired
		}
	}
	// Re-sign with the currently active key while keeping the same server-side
	// session and expiry. This is what makes key rotation observable.
	token, err := s.signer.issue(sessionClaims{Subject: session.UserID, TenantID: session.TenantID, SessionID: session.ID, TokenID: session.TokenID, ExpiresAt: session.ExpiresAt, IssuedAt: time.Now()})
	if err != nil {
		return "", time.Time{}, err
	}
	if err := s.db.WithContext(ctx).Model(&models.AuthSession{}).Where("id = ?", session.ID).Updates(map[string]any{"last_seen_at": time.Now(), "updated_at": time.Now()}).Error; err != nil {
		return "", time.Time{}, fmt.Errorf("refresh auth session: %w", err)
	}
	return token, session.ExpiresAt, nil
}

func (s *Service) RevokeSession(ctx context.Context, rawToken string) error {
	claims, err := s.signer.verify(rawToken)
	if err != nil {
		return apperror.ErrUnauthenticated
	}
	now := time.Now()
	result := s.db.WithContext(ctx).Model(&models.AuthSession{}).Where("token_id = ? AND revoked_at IS NULL", claims.TokenID).Updates(map[string]any{"revoked_at": &now, "updated_at": now})
	if result.Error != nil {
		return fmt.Errorf("revoke auth session: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return apperror.ErrUnauthenticated
	}
	return nil
}

func (s *Service) CreateAPIKey(ctx context.Context, principal authz.Principal, input CreateAPIKeyInput) (APIKeyView, string, error) {
	if principal.CredentialType == "api_key" {
		return APIKeyView{}, "", apperror.ErrForbidden
	}
	if strings.TrimSpace(input.Name) == "" {
		return APIKeyView{}, "", apperror.Invalidf("name is required")
	}
	var membership models.Membership
	if err := s.db.WithContext(ctx).First(&membership, "tenant_id = ? AND user_id = ?", principal.TenantID, principal.SubjectID).Error; err != nil {
		return APIKeyView{}, "", apperror.ErrForbidden
	}
	if membership.Role != "owner" && membership.Role != "admin" {
		return APIKeyView{}, "", apperror.ErrForbidden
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
	if len(input.KnowledgeBaseIDs) > 0 {
		var count int64
		if err := s.db.WithContext(ctx).Model(&models.KnowledgeBase{}).Where("tenant_id = ? AND id IN ?", principal.TenantID, input.KnowledgeBaseIDs).Count(&count).Error; err != nil {
			return APIKeyView{}, "", fmt.Errorf("validate knowledge base scope: %w", err)
		}
		if int(count) != len(input.KnowledgeBaseIDs) {
			return APIKeyView{}, "", apperror.Invalidf("knowledge base scope contains an unsupported knowledge base")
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
	if err := s.db.WithContext(ctx).Create(&row).Error; err != nil {
		return APIKeyView{}, "", fmt.Errorf("create api key: %w", err)
	}
	auditReason := "capabilities=" + strings.Join(capabilities, ",")
	if len(allowedMCPTools) > 0 {
		auditReason += ";allowedMcpTools=" + strings.Join(allowedMCPTools, ",")
	}
	if rateLimit != nil {
		auditReason += fmt.Sprintf(";rateLimitPerMinute=%d", *rateLimit)
	}
	if err := s.db.WithContext(ctx).Create(&models.AuditLog{TenantID: principal.TenantID, ActorID: principal.SubjectID, Action: "create", ResourceType: "api_key", ResourceID: id, Allowed: true, Reason: auditReason, RequestID: principal.RequestID, IPAddress: principal.IPAddress, UserAgent: principal.UserAgent}).Error; err != nil {
		return APIKeyView{}, "", fmt.Errorf("record api key audit: %w", err)
	}
	return apiKeyView(row), prefix + "_" + secret, nil
}

func (s *Service) ListAPIKeys(ctx context.Context, principal authz.Principal) ([]APIKeyView, error) {
	if principal.CredentialType == "api_key" {
		return nil, apperror.ErrForbidden
	}
	var membership models.Membership
	if err := s.db.WithContext(ctx).First(&membership, "tenant_id = ? AND user_id = ?", principal.TenantID, principal.SubjectID).Error; err != nil {
		return nil, apperror.ErrForbidden
	}
	if membership.Role != "owner" && membership.Role != "admin" {
		return nil, apperror.ErrForbidden
	}
	var rows []models.APIKey
	if err := s.db.WithContext(ctx).Where("tenant_id = ?", principal.TenantID).Order("created_at DESC").Find(&rows).Error; err != nil {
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
	var membership models.Membership
	if err := s.db.WithContext(ctx).First(&membership, "tenant_id = ? AND user_id = ?", principal.TenantID, principal.SubjectID).Error; err != nil {
		return apperror.ErrForbidden
	}
	if membership.Role != "owner" && membership.Role != "admin" {
		return apperror.ErrForbidden
	}
	now := time.Now()
	result := s.db.WithContext(ctx).Model(&models.APIKey{}).Where("tenant_id = ? AND id = ? AND revoked_at IS NULL", principal.TenantID, id).Updates(map[string]any{"revoked_at": &now, "updated_at": now})
	if result.Error != nil {
		return fmt.Errorf("revoke api key: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return apperror.ErrNotFound
	}
	return s.db.WithContext(ctx).Create(&models.AuditLog{TenantID: principal.TenantID, ActorID: principal.SubjectID, Action: "revoke", ResourceType: "api_key", ResourceID: id, Allowed: true, RequestID: principal.RequestID, IPAddress: principal.IPAddress, UserAgent: principal.UserAgent}).Error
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
	if s.hasUsers(ctx) {
		var user models.User
		if err := s.db.WithContext(ctx).Select("id, auth_source, must_change_password").First(&user, "id = ?", row.CreatedBy).Error; err == nil {
			if user.AuthSource != "" {
				authSource = user.AuthSource
			}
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
	now := time.Now()
	_ = s.db.WithContext(ctx).Model(&row).Updates(map[string]any{"last_used_at": &now, "updated_at": now}).Error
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
		APIKeyKnowledgeBaseIDs:   decodeStringArray(row.KnowledgeBaseIDs),
		APIKeyAllowedMCPTools:    decodeStringArray(row.AllowedMCPTools),
		APIKeyRateLimitPerMinute: rateLimit,
	}, nil
}

func (s *Service) ResolveDevelopmentPrincipal(ctx context.Context, userID, tenantID string) (authz.Principal, error) {
	var membership models.Membership
	if err := s.db.WithContext(ctx).First(&membership, "tenant_id = ? AND user_id = ?", tenantID, userID).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return authz.Principal{}, apperror.ErrForbidden
		}
		return authz.Principal{}, fmt.Errorf("resolve development identity: %w", err)
	}
	return authz.Principal{SubjectID: userID, TenantID: tenantID, CredentialType: "dev"}, nil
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

func newIdentityID(prefix string) (string, error) {
	buffer := make([]byte, 12)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("generate %s id: %w", prefix, err)
	}
	return prefix + "-" + hex.EncodeToString(buffer), nil
}

func randomToken(size int) (string, error) {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("generate random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func hostOf(raw string) string {
	value := strings.TrimPrefix(strings.TrimPrefix(raw, "https://"), "http://")
	if index := strings.IndexByte(value, '/'); index >= 0 {
		value = value[:index]
	}
	if value == "" {
		return "oidc.local"
	}
	return value
}
