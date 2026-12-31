// Package views maps persistence rows and domain projections onto the HTTP
// wire contracts. Transport handlers depend on this package, never on GORM
// rows, so a column rename cannot silently change the API.
package views

import (
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantquota"
	"github.com/hzc19970630/rag-platform/internal/tenant"
)

func Me(principal authz.Principal, scope authz.AuthorizationScope, developmentIdentity bool) httpapi.MeResponse {
	return httpapi.MeResponse{
		Principal:           Principal(principal),
		Scope:               Scope(scope),
		DevelopmentIdentity: developmentIdentity,
	}
}

func MeWithMCP(principal authz.Principal, scope authz.AuthorizationScope, developmentIdentity bool, mcpFeatures httpapi.MCPFeatures) httpapi.MeResponse {
	resp := Me(principal, scope, developmentIdentity)
	resp.MCP = &mcpFeatures
	return resp
}

func Principal(principal authz.Principal) httpapi.PrincipalView {
	return httpapi.PrincipalView{
		SubjectID:          principal.SubjectID,
		TenantID:           principal.TenantID,
		Capabilities:       cloneStrings(principal.Capabilities),
		CredentialType:     principal.CredentialType,
		CredentialID:       principal.CredentialID,
		AllowedMCPTools:    cloneStrings(principal.APIKeyAllowedMCPTools),
		AuthSource:         principal.AuthSource,
		MustChangePassword: principal.MustChangePassword,
		MFAEnabled:         principal.MFAEnabled,
		MFASetupRequired:   principal.MFASetupRequired,
	}
}

func Scope(scope authz.AuthorizationScope) httpapi.ScopeView {
	var folderScopes map[string]httpapi.FolderAccessView
	if len(scope.FolderScopes) > 0 {
		folderScopes = make(map[string]httpapi.FolderAccessView, len(scope.FolderScopes))
		for kbID, access := range scope.FolderScopes {
			folderScopes[kbID] = httpapi.FolderAccessView{
				FolderIDs:   cloneStrings(access.FolderIDs),
				FolderPaths: cloneStrings(access.FolderPaths),
			}
		}
	}
	var writableFolders map[string][]string
	if len(scope.WritableFolderIDs) > 0 {
		writableFolders = make(map[string][]string, len(scope.WritableFolderIDs))
		for kbID, ids := range scope.WritableFolderIDs {
			writableFolders[kbID] = cloneStrings(ids)
		}
	}
	return httpapi.ScopeView{
		SubjectID:         scope.SubjectID,
		TenantID:          scope.TenantID,
		KnowledgeBaseIDs:  cloneStrings(scope.KnowledgeBaseIDs),
		ResourceIDs:       cloneStrings(scope.ResourceIDs),
		Capabilities:      cloneStrings(scope.Capabilities),
		ACLVersion:        scope.ACLVersion,
		FolderScopes:      folderScopes,
		WritableFolderIDs: writableFolders,
	}
}

func AuthConfig(oidcEnabled bool, oidcIssuer string, ldapEnabled bool, scimEnabled bool, localAdminEnabled bool, devAuthEnabled bool, cookieName string, sessionTTLSeconds int) httpapi.AuthConfig {
	return httpapi.AuthConfig{
		OIDCEnabled:       oidcEnabled,
		OIDCIssuer:        oidcIssuer,
		LDAPEnabled:       ldapEnabled,
		SCIMEnabled:       scimEnabled,
		LocalAdminEnabled: localAdminEnabled,
		DevAuthEnabled:    devAuthEnabled,
		SessionCookie:     cookieName,
		SessionTTLHours:   sessionTTLSeconds / 3600,
	}
}

func DevLogin(result identity.SessionResult) httpapi.DevLoginResponse {
	return httpapi.DevLoginResponse{
		Token:                 result.Token,
		ExpiresAt:             result.ExpiresAt,
		User:                  User(result.User),
		Principal:             Principal(result.Principal),
		MFARequired:           result.MFARequired,
		MFAChallengeToken:     result.MFAChallengeToken,
		MFAChallengeExpiresAt: result.MFAChallengeExpiresAt,
	}
}

func MFAStatus(view identity.MFAStatusView) httpapi.MFAStatusResponse {
	return httpapi.MFAStatusResponse{
		Enabled:                view.Enabled,
		EnrolledAt:             view.EnrolledAt,
		RecoveryCodesRemaining: view.RecoveryCodesRemaining,
		Required:               view.Required,
	}
}

func MFASetup(view identity.MFASetupView) httpapi.MFASetupResponse {
	return httpapi.MFASetupResponse{
		Secret:      view.Secret,
		OtpauthURI:  view.OtpauthURI,
		Issuer:      view.Issuer,
		AccountName: view.AccountName,
	}
}

func MFAConfirm(view identity.MFAConfirmView) httpapi.MFAConfirmResponse {
	codes := cloneStrings(view.RecoveryCodes)
	if codes == nil {
		codes = []string{}
	}
	return httpapi.MFAConfirmResponse{
		Enabled:                view.Enabled,
		EnrolledAt:             view.EnrolledAt,
		RecoveryCodes:          codes,
		RecoveryCodesRemaining: view.RecoveryCodesRemaining,
	}
}

func MFARecoveryCodes(view identity.MFARecoveryCodesView) httpapi.MFARecoveryCodesResponse {
	codes := cloneStrings(view.RecoveryCodes)
	if codes == nil {
		codes = []string{}
	}
	return httpapi.MFARecoveryCodesResponse{
		RecoveryCodes:          codes,
		RecoveryCodesRemaining: view.RecoveryCodesRemaining,
	}
}

func User(row models.User) httpapi.User {
	return httpapi.User{
		ID:          row.ID,
		Email:       row.Email,
		DisplayName: row.DisplayName,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}
}

func CreateAPIKeyInput(input httpapi.APIKeyCreateRequest) identity.CreateAPIKeyInput {
	return identity.CreateAPIKeyInput{
		Name:               input.Name,
		Capabilities:       cloneStrings(input.Capabilities),
		KnowledgeBaseIDs:   cloneStrings(input.KnowledgeBaseIDs),
		AllowedMCPTools:    cloneStrings(input.AllowedMCPTools),
		RateLimitPerMinute: input.RateLimitPerMinute,
		ExpiresAt:          input.ExpiresAt,
	}
}

func APIKey(view identity.APIKeyView) httpapi.APIKey {
	return httpapi.APIKey{
		ID:                 view.ID,
		Name:               view.Name,
		KeyPrefix:          view.KeyPrefix,
		Capabilities:       cloneStrings(view.Capabilities),
		KnowledgeBaseIDs:   cloneStrings(view.KnowledgeBaseIDs),
		AllowedMCPTools:    cloneStrings(view.AllowedMCPTools),
		RateLimitPerMinute: view.RateLimitPerMinute,
		ExpiresAt:          view.ExpiresAt,
		RevokedAt:          view.RevokedAt,
		LastUsedAt:         view.LastUsedAt,
		CreatedAt:          view.CreatedAt,
	}
}

func APIKeys(rows []identity.APIKeyView) []httpapi.APIKey {
	items := make([]httpapi.APIKey, 0, len(rows))
	for _, row := range rows {
		items = append(items, APIKey(row))
	}
	return items
}

func TenantMember(view authz.TenantMemberView) httpapi.TenantMember {
	return httpapi.TenantMember{
		UserID:      view.UserID,
		Email:       view.Email,
		DisplayName: view.DisplayName,
		Role:        view.Role,
	}
}

func TenantMembers(rows []authz.TenantMemberView) []httpapi.TenantMember {
	items := make([]httpapi.TenantMember, 0, len(rows))
	for _, row := range rows {
		items = append(items, TenantMember(row))
	}
	return items
}

func TenantOverview(overview tenant.Overview) httpapi.TenantOverview {
	return httpapi.TenantOverview{
		ID:        overview.ID,
		Name:      overview.Name,
		CreatedAt: overview.CreatedAt,
		Members: httpapi.TenantMemberCounts{
			Total:   overview.Members.Total,
			Owners:  overview.Members.Owners,
			Admins:  overview.Members.Admins,
			Members: overview.Members.Members,
			Viewers: overview.Members.Viewers,
		},
		KnowledgeBases:     overview.KnowledgeBases,
		Documents:          overview.Documents,
		StorageBytes:       overview.StorageBytes,
		ChatQuestionsToday: overview.ChatQuestionsToday,
	}
}

func TenantQuota(effective tenantquota.Effective) httpapi.TenantQuota {
	return httpapi.TenantQuota{
		MaxDocuments:       tenantQuotaField(effective.MaxDocuments),
		MaxStorageBytes:    tenantQuotaField(effective.MaxStorageBytes),
		ChatRequestsPerDay: tenantQuotaField(effective.ChatRequestsPerDay),
	}
}

func tenantQuotaField(field tenantquota.Field) httpapi.TenantQuotaField {
	source := "deployment"
	if field.Overridden {
		source = "tenant"
	}
	return httpapi.TenantQuotaField{
		Value:     field.Value,
		Default:   field.Default,
		Source:    source,
		Unlimited: field.Value <= 0,
	}
}

func AuditEvent(row models.AuditLog) httpapi.AuditEvent {
	return httpapi.AuditEvent{
		ID:           row.ID,
		TenantID:     row.TenantID,
		ActorID:      row.ActorID,
		Action:       row.Action,
		ResourceType: row.ResourceType,
		ResourceID:   row.ResourceID,
		Allowed:      row.Allowed,
		Reason:       row.Reason,
		RequestID:    row.RequestID,
		IPAddress:    row.IPAddress,
		UserAgent:    row.UserAgent,
		ChainSeq:     row.ChainSeq,
		PrevHash:     row.PrevHash,
		EntryHash:    row.EntryHash,
		HashAlg:      row.HashAlg,
		HashKID:      row.HashKID,
		CreatedAt:    row.CreatedAt,
	}
}

func AuditEvents(rows []models.AuditLog) []httpapi.AuditEvent {
	items := make([]httpapi.AuditEvent, 0, len(rows))
	for _, row := range rows {
		items = append(items, AuditEvent(row))
	}
	return items
}

func cloneStrings(values []string) []string {
	if values == nil {
		return nil
	}
	return append([]string(nil), values...)
}
