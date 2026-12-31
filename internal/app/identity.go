package app

import (
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/identity"
)

// identityOptions maps deployment configuration onto the identity package's own
// options type, keeping the domain free of the global config struct.
func identityOptions(cfg config.AuthConfig) identity.AuthOptions {
	return identity.AuthOptions{
		SessionTTLSeconds: cfg.SessionTTLSeconds,
		JWTIssuer:         cfg.JWTIssuer,
		JWTAudience:       cfg.JWTAudience,
		SigningKeys:       cfg.SigningKeys,
		ActiveKeyID:       cfg.ActiveKeyID,
		DevAuthEnabled:    cfg.DevAuthEnabled,
		APIKeyPepper:      cfg.APIKeyPepper,
		MFA: identity.MFAOptions{
			Issuer:              cfg.MFA.Issuer,
			ChallengeTTLSeconds: cfg.MFA.ChallengeTTLSeconds,
		},
		OIDC: identity.OIDCOptions{
			Enabled:       cfg.OIDC.Enabled,
			Issuer:        cfg.OIDC.Issuer,
			ClientID:      cfg.OIDC.ClientID,
			ClientSecret:  cfg.OIDC.ClientSecret,
			RedirectURL:   cfg.OIDC.RedirectURL,
			Scopes:        cfg.OIDC.Scopes,
			TenantClaim:   cfg.OIDC.TenantClaim,
			EmailClaim:    cfg.OIDC.EmailClaim,
			NameClaim:     cfg.OIDC.NameClaim,
			GroupClaims:   cfg.OIDC.GroupClaims,
			AutoProvision: cfg.OIDC.AutoProvision,
			DefaultTenant: cfg.OIDC.DefaultTenant,
			DefaultRole:   cfg.OIDC.DefaultRole,
			GroupRoleMap:  cfg.OIDC.GroupRoleMap,
		},
		LDAP: identity.LDAPOptions{
			Enabled:             cfg.LDAP.Enabled,
			URL:                 cfg.LDAP.URL,
			StartTLS:            cfg.LDAP.StartTLS,
			TLSSkipVerify:       cfg.LDAP.TLSSkipVerify,
			AllowInsecure:       cfg.LDAP.AllowInsecure,
			BindDN:              cfg.LDAP.BindDN,
			BindPassword:        cfg.LDAP.BindPassword,
			BaseDN:              cfg.LDAP.BaseDN,
			UserFilter:          cfg.LDAP.UserFilter,
			UserIDAttribute:     cfg.LDAP.UserIDAttribute,
			EmailAttribute:      cfg.LDAP.EmailAttribute,
			NameAttribute:       cfg.LDAP.NameAttribute,
			GroupAttribute:      cfg.LDAP.GroupAttribute,
			GroupFilter:         cfg.LDAP.GroupFilter,
			TenantID:            cfg.LDAP.TenantID,
			AutoProvision:       cfg.LDAP.AutoProvision,
			DefaultRole:         cfg.LDAP.DefaultRole,
			GroupRoleMap:        cfg.LDAP.GroupRoleMap,
			SyncUserFilter:      cfg.LDAP.SyncUserFilter,
			SyncIntervalSeconds: cfg.LDAP.SyncIntervalSeconds,
			TimeoutSeconds:      cfg.LDAP.TimeoutSeconds,
		},
		SCIM: identity.SCIMOptions{
			Enabled:      cfg.SCIM.Enabled,
			GroupRoleMap: cfg.SCIM.GroupRoleMap,
			DefaultRole:  cfg.SCIM.DefaultRole,
		},
		LocalAdmin: identity.LocalAdminOptions{
			Enabled:            cfg.LocalAdmin.Enabled,
			MFARequired:        cfg.LocalAdmin.MFARequired,
			RateLimitPerMinute: cfg.LocalAdmin.RateLimitPerMinute,
			PasswordMinLength:  cfg.LocalAdmin.PasswordMinLength,
		},
	}
}
