package identity

// AuthOptions is the authentication tier owned by this package. The composition
// root maps deployment configuration onto it, so identity never reads the
// global config object.
type AuthOptions struct {
	SessionTTLSeconds int
	JWTIssuer         string
	JWTAudience       string
	SigningKeys       []string
	ActiveKeyID       string
	DevAuthEnabled    bool
	APIKeyPepper      string
	MFA               MFAOptions
	OIDC              OIDCOptions
	LDAP              LDAPOptions
	SCIM              SCIMOptions
	LocalAdmin        LocalAdminOptions
}

type MFAOptions struct {
	Issuer              string
	ChallengeTTLSeconds int
}

type LocalAdminOptions struct {
	Enabled            bool
	MFARequired        bool
	RateLimitPerMinute int
	PasswordMinLength  int
}

type SCIMOptions struct {
	Enabled      bool
	GroupRoleMap string
	DefaultRole  string
}

type LDAPOptions struct {
	Enabled                   bool
	URL                       string
	StartTLS                  bool
	TLSSkipVerify             bool
	AllowInsecure             bool
	AllowEmptySyncDeprovision bool
	BindDN                    string
	BindPassword              string
	BaseDN                    string
	UserFilter                string
	UserIDAttribute           string
	EmailAttribute            string
	NameAttribute             string
	GroupAttribute            string
	GroupFilter               string
	TenantID                  string
	AutoProvision             bool
	DefaultRole               string
	GroupRoleMap              string
	SyncUserFilter            string
	SyncIntervalSeconds       int
	TimeoutSeconds            int
}

type OIDCOptions struct {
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
