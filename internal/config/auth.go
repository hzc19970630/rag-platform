package config

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// AuthConfig holds authentication policy. Signing keys are a ring so a key can
// be rotated without invalidating every live session: the active key signs new
// tokens, the old keys verify tokens issued before the rotation until they
// expire.
type AuthConfig struct {
	SessionTTLSeconds int
	JWTIssuer         string
	JWTAudience       string
	SigningKeys       []string
	// SigningKeysExplicit records whether JWT_SIGNING_KEYS was provided. The
	// development fallback below is rejected in production, where a single
	// shared default key must never sign sessions.
	SigningKeysExplicit        bool
	ActiveKeyID                string
	CookieName                 string
	CookieSecure               bool
	DevAuthEnabled             bool
	APIKeyPepper               string
	MFARecoveryPepper          string
	MFARecoveryPreviousPeppers []string
	MFA                        MFAConfig
	OIDC                       OIDCConfig
	LDAP                       LDAPConfig
	SCIM                       SCIMConfig
	LocalAdmin                 LocalAdminConfig
}

// MFAConfig controls RFC 6238 TOTP multi-factor authentication parameters.
type MFAConfig struct {
	Issuer              string
	ChallengeTTLSeconds int
}

// LocalAdminConfig controls the B25 break-glass local bootstrap administrator
// login path. It is disabled by default so IdP (OIDC/LDAP) remains the primary
// authentication boundary unless a customer explicitly opts in.
type LocalAdminConfig struct {
	Enabled            bool
	MFARequired        bool
	RateLimitPerMinute int
	PasswordMinLength  int
}

// SCIMConfig enables RFC 7643/7644 SCIM 2.0 user and group provisioning.
// Tenant-scoped bearer tokens are stored hashed in scim_tokens and accepted
// exclusively on /api/v1/scim/v2/*.
type SCIMConfig struct {
	Enabled      bool
	GroupRoleMap string
	DefaultRole  string
}

// LDAPConfig describes one directory-backed identity source. The deployment
// binds with a read-only service account for searches and rebinds as the user
// to verify the password; user passwords are never persisted.
type LDAPConfig struct {
	Enabled             bool
	URL                 string
	StartTLS            bool
	TLSSkipVerify       bool
	AllowInsecure       bool
	BindDN              string
	BindPassword        string
	BaseDN              string
	UserFilter          string
	UserIDAttribute     string
	EmailAttribute      string
	NameAttribute       string
	GroupAttribute      string
	GroupFilter         string
	TenantID            string
	AutoProvision       bool
	DefaultRole         string
	GroupRoleMap        string
	SyncUserFilter      string
	SyncIntervalSeconds int
	TimeoutSeconds      int
}

type OIDCConfig struct {
	Enabled       bool
	Issuer        string
	ClientID      string
	ClientSecret  string
	RedirectURL   string
	Scopes        []string
	TenantClaim   string
	EmailClaim    string
	NameClaim     string
	GroupClaims   []string
	AutoProvision bool
	DefaultTenant string
	DefaultRole   string
	GroupRoleMap  string
}

func (a AuthConfig) Validate(appEnv string) error {
	if err := a.validateSigningKeysForEnv(appEnv); err != nil {
		return err
	}
	if a.SessionTTLSeconds <= 0 {
		return fmt.Errorf("AUTH_SESSION_TTL_SECONDS must be positive")
	}
	if strings.TrimSpace(a.APIKeyPepper) == "" {
		return fmt.Errorf("API_KEY_PEPPER must not be empty")
	}
	if err := a.validateOIDC(); err != nil {
		return err
	}
	if err := a.validateLDAP(appEnv); err != nil {
		return err
	}
	if err := a.validateSCIM(); err != nil {
		return err
	}
	if err := a.validateLocalAdmin(); err != nil {
		return err
	}
	if err := a.validateMFA(); err != nil {
		return err
	}
	if appEnv == "production" {
		return a.validateProduction()
	}
	return nil
}

func (a AuthConfig) validateSigningKeysForEnv(appEnv string) error {
	if err := a.validateSigningKeys(); err != nil {
		return err
	}
	if appEnv != "production" {
		return nil
	}
	if !a.SigningKeysExplicit {
		return fmt.Errorf("JWT_SIGNING_KEYS must be set explicitly in production")
	}
	for _, entry := range a.SigningKeys {
		kid, secret, _ := strings.Cut(entry, ":")
		if isRepositoryDefaultSecret(secret) {
			return fmt.Errorf("JWT_SIGNING_KEYS entry %q uses a repository default secret in production", kid)
		}
		if len(secret) < 32 {
			return fmt.Errorf("JWT signing secrets must be at least 32 characters in production")
		}
	}
	return nil
}

func (a AuthConfig) validateSigningKeys() error {
	if len(a.SigningKeys) == 0 {
		return fmt.Errorf("JWT_SIGNING_KEYS must contain at least one kid:secret entry")
	}
	active := false
	for _, entry := range a.SigningKeys {
		kid, secret, ok := strings.Cut(entry, ":")
		if !ok || strings.TrimSpace(kid) == "" || len(secret) < 16 {
			return fmt.Errorf("each JWT_SIGNING_KEYS entry must be kid:secret with a secret of at least 16 characters")
		}
		if kid == a.ActiveKeyID {
			active = true
		}
	}
	if !active {
		return fmt.Errorf("JWT_ACTIVE_KID must name one of JWT_SIGNING_KEYS")
	}
	return nil
}

func (a AuthConfig) validateOIDC() error {
	if !a.OIDC.Enabled {
		return nil
	}
	if strings.TrimSpace(a.OIDC.Issuer) == "" || strings.TrimSpace(a.OIDC.ClientID) == "" || strings.TrimSpace(a.OIDC.RedirectURL) == "" {
		return fmt.Errorf("OIDC_ISSUER, OIDC_CLIENT_ID and OIDC_REDIRECT_URL are required when OIDC_ENABLED=true")
	}
	parsed, err := url.Parse(a.OIDC.Issuer)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("OIDC_ISSUER must be a valid URL")
	}
	return validateGroupRoleSettings(a.OIDC.GroupRoleMap, a.OIDC.DefaultRole, "OIDC_GROUP_ROLE_MAP", "OIDC_DEFAULT_ROLE")
}

func (a AuthConfig) validateLDAP(appEnv string) error {
	if !a.LDAP.Enabled {
		return nil
	}
	parsed, err := url.Parse(a.LDAP.URL)
	if err != nil || (parsed.Scheme != "ldap" && parsed.Scheme != "ldaps") || parsed.Host == "" {
		return fmt.Errorf("LDAP_URL must be ldap:// or ldaps://host:port")
	}
	if strings.TrimSpace(a.LDAP.BindDN) == "" || strings.TrimSpace(a.LDAP.BindPassword) == "" || strings.TrimSpace(a.LDAP.BaseDN) == "" {
		return fmt.Errorf("LDAP_BIND_DN, LDAP_BIND_PASSWORD and LDAP_BASE_DN are required when LDAP_ENABLED=true")
	}
	if strings.TrimSpace(a.LDAP.TenantID) == "" {
		return fmt.Errorf("LDAP_TENANT_ID is required when LDAP_ENABLED=true")
	}
	if !strings.Contains(a.LDAP.UserFilter, "%s") {
		return fmt.Errorf("LDAP_USER_FILTER must contain %%s for the escaped username")
	}
	if strings.TrimSpace(a.LDAP.GroupFilter) != "" && !strings.Contains(a.LDAP.GroupFilter, "%s") {
		return fmt.Errorf("LDAP_GROUP_FILTER must contain %%s for the escaped user DN")
	}
	if strings.TrimSpace(a.LDAP.SyncUserFilter) == "" {
		return fmt.Errorf("LDAP_SYNC_USER_FILTER is required when LDAP_ENABLED=true")
	}
	if err := validateGroupRoleSettings(a.LDAP.GroupRoleMap, a.LDAP.DefaultRole, "LDAP_GROUP_ROLE_MAP", "LDAP_DEFAULT_ROLE"); err != nil {
		return err
	}
	if appEnv == "production" && parsed.Scheme == "ldap" && !a.LDAP.StartTLS && !a.LDAP.AllowInsecure {
		return fmt.Errorf("production LDAP must use ldaps://, LDAP_START_TLS=true, or an explicit LDAP_ALLOW_INSECURE=true acknowledgement")
	}
	return nil
}

func (a AuthConfig) validateSCIM() error {
	if !a.SCIM.Enabled {
		return nil
	}
	return validateGroupRoleSettings(a.SCIM.GroupRoleMap, a.SCIM.DefaultRole, "SCIM_GROUP_ROLE_MAP", "SCIM_DEFAULT_ROLE")
}

func (a AuthConfig) validateLocalAdmin() error {
	if a.LocalAdmin.RateLimitPerMinute != 0 && (a.LocalAdmin.RateLimitPerMinute < 1 || a.LocalAdmin.RateLimitPerMinute > 60) {
		return fmt.Errorf("LOCAL_ADMIN_LOGIN_RATE_LIMIT_PER_MINUTE must be between 1 and 60")
	}
	if a.LocalAdmin.PasswordMinLength != 0 && (a.LocalAdmin.PasswordMinLength < 12 || a.LocalAdmin.PasswordMinLength > 128) {
		return fmt.Errorf("LOCAL_ADMIN_PASSWORD_MIN_LENGTH must be between 12 and 128")
	}
	return nil
}

func (a AuthConfig) validateMFA() error {
	if a.MFA.ChallengeTTLSeconds != 0 && (a.MFA.ChallengeTTLSeconds < 60 || a.MFA.ChallengeTTLSeconds > 600) {
		return fmt.Errorf("AUTH_MFA_CHALLENGE_TTL_SECONDS must be between 60 and 600")
	}
	return nil
}

func (a AuthConfig) validateProduction() error {
	if isRepositoryDefaultSecret(a.APIKeyPepper) {
		return fmt.Errorf("API_KEY_PEPPER must not use a repository default value in production")
	}
	if strings.TrimSpace(a.MFARecoveryPepper) != "" && isRepositoryDefaultSecret(a.MFARecoveryPepper) {
		return fmt.Errorf("MFA_RECOVERY_PEPPER must not use a repository default value in production")
	}
	for _, prev := range a.MFARecoveryPreviousPeppers {
		if strings.TrimSpace(prev) != "" && isRepositoryDefaultSecret(prev) {
			return fmt.Errorf("MFA_RECOVERY_PREVIOUS_PEPPERS must not use a repository default value in production")
		}
	}
	if !a.OIDC.Enabled && !a.LDAP.Enabled && !a.LocalAdmin.Enabled {
		return fmt.Errorf("OIDC_ENABLED, LDAP_ENABLED or LOCAL_ADMIN_LOGIN_ENABLED must be true in production")
	}
	if a.DevAuthEnabled {
		return fmt.Errorf("DEV_AUTH_ENABLED must be false in production")
	}
	if !a.CookieSecure {
		return fmt.Errorf("AUTH_COOKIE_SECURE must be true in production")
	}
	if a.OIDC.Enabled && a.OIDC.ClientSecret == "" {
		return fmt.Errorf("OIDC_CLIENT_SECRET is required in production")
	}
	return nil
}

// validateTrustedProxies accepts the same forms gin does: a bare IP or a CIDR.
// Invalid entries fail startup rather than silently leaving forwarding headers
// untrusted, which would attribute every request to the proxy.
func validateTrustedProxies(entries []string) error {
	for _, entry := range entries {
		if strings.Contains(entry, "/") {
			_, network, err := net.ParseCIDR(entry)
			if err != nil {
				return fmt.Errorf("HTTP_TRUSTED_PROXIES entry %q is not a valid CIDR", entry)
			}
			if ones, _ := network.Mask.Size(); ones == 0 {
				return fmt.Errorf("HTTP_TRUSTED_PROXIES entry %q trusts every peer; list the proxy network instead", entry)
			}
			continue
		}
		if net.ParseIP(entry) == nil {
			return fmt.Errorf("HTTP_TRUSTED_PROXIES entry %q is not a valid IP address", entry)
		}
	}
	return nil
}

func validateGroupRoleSettings(groupRoleMap, defaultRole, mapKey, defaultKey string) error {
	trimmedDefault := strings.TrimSpace(defaultRole)
	if trimmedDefault != "" && !validTenantRoleName(trimmedDefault) {
		return fmt.Errorf("%s must be one of owner, admin, member, viewer", defaultKey)
	}
	for _, pair := range strings.Split(groupRoleMap, ";") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		separator := strings.LastIndex(pair, "=")
		if separator <= 0 || separator == len(pair)-1 ||
			strings.TrimSpace(pair[:separator]) == "" || !validTenantRoleName(strings.TrimSpace(pair[separator+1:])) {
			return fmt.Errorf("%s entries must be group=role with role in owner/admin/member/viewer", mapKey)
		}
	}
	return nil
}

func validTenantRoleName(role string) bool {
	switch role {
	case "owner", "admin", "member", "viewer":
		return true
	default:
		return false
	}
}
