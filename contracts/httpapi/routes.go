package httpapi

import "net/http"

// Param describes a query or header parameter reflected into OpenAPI.
type Param struct {
	Name        string
	Description string
	Type        string
	Required    bool
}

// Route is one HTTP operation this deployment serves. cmd/openapi reflects over
// the schema types to generate api/openapi/openapi.yaml, and the router
// contract test compares the manifest with the Gin route table, so a route
// cannot exist in only one of the two places.
type Route struct {
	Method      string
	Path        string
	OperationID string
	Tag         string
	Public      bool
	Query       []Param
	Headers     []Param
	Request     *RequestBody
	Success     Response
	Errors      []int
}

// RequestBody names the wire DTO a handler binds. Schema is a typed zero value
// (for example (*APIKeyCreateRequest)(nil)) so reflection can recover the type
// without constructing a value.
type RequestBody struct {
	ContentType string
	Schema      any
	Required    bool
}

// Response describes the success body. Schema is nil when the status carries no
// body, and Binary marks a raw octet stream whose schema is not a DTO.
type Response struct {
	Status      int
	ContentType string
	Schema      any
	Binary      bool
	Description string
}

var (
	// Read and write failures share the standard envelope. Deletes that the
	// authorization layer rejects before parsing anything only document 401/403.
	commonErrors = []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError}
	deleteErrors = []int{http.StatusUnauthorized, http.StatusForbidden}
)

func jsonBody(schema any) *RequestBody {
	return &RequestBody{ContentType: "application/json", Schema: schema, Required: true}
}

func scimBody(schema any) *RequestBody {
	return &RequestBody{ContentType: "application/scim+json", Schema: schema, Required: true}
}

func ok(schema any) Response {
	return Response{Status: http.StatusOK, ContentType: "application/json", Schema: schema}
}

func scimOK(schema any) Response {
	return Response{Status: http.StatusOK, ContentType: "application/scim+json", Schema: schema}
}

func created(schema any) Response {
	return Response{Status: http.StatusCreated, ContentType: "application/json", Schema: schema}
}

func scimCreated(schema any) Response {
	return Response{Status: http.StatusCreated, ContentType: "application/scim+json", Schema: schema}
}

func accepted(schema any) Response {
	return Response{Status: http.StatusAccepted, ContentType: "application/json", Schema: schema}
}

func noContent() Response {
	return Response{Status: http.StatusNoContent}
}

func redirect() Response {
	return Response{Status: http.StatusFound, Description: "Redirect to the web application"}
}

func eventStream(schema any) Response {
	return Response{Status: http.StatusOK, ContentType: "text/event-stream", Schema: schema}
}

func plainText(schema any) Response {
	return Response{Status: http.StatusOK, ContentType: "text/plain", Schema: schema}
}

func binaryBody() Response {
	return Response{
		Status:      http.StatusOK,
		ContentType: "application/octet-stream",
		Binary:      true,
		Description: "Original file bytes with the stored MIME type",
	}
}

// Routes is the complete business surface under /api/v1. The health endpoints
// stay outside the contract: they are deployment probes, not API resources.
var Routes = []Route{
	// auth
	{Method: http.MethodGet, Path: "/api/v1/auth/config", OperationID: "get_auth_config", Tag: "auth", Public: true,
		Success: ok((*AuthConfig)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/auth/oidc/login", OperationID: "get_auth_oidc_login", Tag: "auth", Public: true,
		Success: redirect(), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/auth/callback", OperationID: "get_auth_callback", Tag: "auth", Public: true,
		Success: redirect(), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/auth/ldap/login", OperationID: "post_auth_ldap_login", Tag: "auth", Public: true,
		Request: jsonBody((*LDAPLoginRequest)(nil)), Success: ok((*DevLoginResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/auth/local/login", OperationID: "post_auth_local_login", Tag: "auth", Public: true,
		Request: jsonBody((*LocalLoginRequest)(nil)), Success: ok((*DevLoginResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/auth/local/change-password", OperationID: "post_auth_local_change_password", Tag: "auth",
		Request: jsonBody((*LocalPasswordChangeRequest)(nil)), Success: ok((*DevLoginResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/auth/dev-login", OperationID: "post_auth_dev_login", Tag: "auth", Public: true,
		Request: jsonBody((*DevLoginRequest)(nil)), Success: ok((*DevLoginResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/auth/refresh", OperationID: "post_auth_refresh", Tag: "auth", Public: true,
		Success: ok((*RefreshResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/auth/logout", OperationID: "post_auth_logout", Tag: "auth", Public: true,
		Success: noContent(), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/auth/mfa/status", OperationID: "get_auth_mfa_status", Tag: "auth",
		Success: ok((*MFAStatusResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/auth/mfa/setup", OperationID: "post_auth_mfa_setup", Tag: "auth",
		Success: ok((*MFASetupResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/auth/mfa/confirm", OperationID: "post_auth_mfa_confirm", Tag: "auth",
		Request: jsonBody((*MFAConfirmRequest)(nil)), Success: ok((*MFAConfirmResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/auth/mfa/disable", OperationID: "post_auth_mfa_disable", Tag: "auth",
		Request: jsonBody((*MFADisableRequest)(nil)), Success: ok((*MFAStatusResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/auth/mfa/recovery-codes/regenerate", OperationID: "post_auth_mfa_recovery_codes_regenerate", Tag: "auth",
		Request: jsonBody((*MFARecoveryCodesRegenerateRequest)(nil)), Success: ok((*MFARecoveryCodesResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/auth/mfa/verify", OperationID: "post_auth_mfa_verify", Tag: "auth", Public: true,
		Request: jsonBody((*MFAVerifyRequest)(nil)), Success: ok((*DevLoginResponse)(nil)), Errors: commonErrors},

	// identity
	{Method: http.MethodGet, Path: "/api/v1/me", OperationID: "get_me", Tag: "identity",
		Success: ok((*MeResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/audit", OperationID: "get_audit", Tag: "identity",
		Query: []Param{
			{Name: "actorId", Type: "string", Description: "Filter audit events by actor ID"},
			{Name: "action", Type: "string", Description: "Filter audit events by action name"},
			{Name: "resourceType", Type: "string", Description: "Filter audit events by resource type"},
			{Name: "resourceId", Type: "string", Description: "Filter audit events by resource ID"},
			{Name: "allowed", Type: "boolean", Description: "Filter by authorization allow/deny outcome"},
			{Name: "limit", Type: "integer", Description: "Maximum number of events to return"},
			{Name: "offset", Type: "integer", Description: "Number of events to skip"},
		},
		Success: ok((*AuditEventList)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/audit/authorization", OperationID: "get_audit_authorization", Tag: "identity",
		Query: []Param{
			{Name: "actorId", Type: "string", Description: "Filter authorization audit events by actor ID"},
			{Name: "action", Type: "string", Description: "Filter authorization audit events by action name"},
			{Name: "resourceType", Type: "string", Description: "Filter authorization audit events by resource type"},
			{Name: "resourceId", Type: "string", Description: "Filter authorization audit events by resource ID"},
			{Name: "allowed", Type: "boolean", Description: "Filter by allow/deny decision"},
			{Name: "limit", Type: "integer", Description: "Maximum number of events to return"},
			{Name: "offset", Type: "integer", Description: "Number of events to skip"},
		},
		Success: ok((*AuditEventList)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/api-keys", OperationID: "get_api_keys", Tag: "identity",
		Success: ok((*APIKeyList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/api-keys", OperationID: "post_api_keys", Tag: "identity",
		Request: jsonBody((*APIKeyCreateRequest)(nil)), Success: created((*APIKeyCreateResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/api-keys/{id}", OperationID: "delete_api_keys_id", Tag: "identity",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodGet, Path: "/api/v1/scim/tokens", OperationID: "get_scim_tokens", Tag: "scim",
		Success: ok((*SCIMTokenList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/scim/tokens", OperationID: "post_scim_tokens", Tag: "scim",
		Request: jsonBody((*SCIMTokenCreateRequest)(nil)), Success: created((*SCIMTokenCreateResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/scim/tokens/{id}", OperationID: "delete_scim_tokens_id", Tag: "scim",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodGet, Path: "/api/v1/scim/v2/ServiceProviderConfig", OperationID: "get_scim_v2_service_provider_config", Tag: "scim",
		Success: scimOK((*SCIMServiceProviderConfig)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/scim/v2/ResourceTypes", OperationID: "get_scim_v2_resource_types", Tag: "scim",
		Success: scimOK((*SCIMResourceTypeListResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/scim/v2/Schemas", OperationID: "get_scim_v2_schemas", Tag: "scim",
		Success: scimOK((*SCIMSchemaListResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/scim/v2/Users", OperationID: "get_scim_v2_users", Tag: "scim",
		Success: scimOK((*SCIMUserListResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/scim/v2/Users", OperationID: "post_scim_v2_users", Tag: "scim",
		Request: scimBody((*SCIMUserWriteRequest)(nil)), Success: scimCreated((*SCIMUser)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/scim/v2/Users/{id}", OperationID: "get_scim_v2_users_id", Tag: "scim",
		Success: scimOK((*SCIMUser)(nil)), Errors: commonErrors},
	{Method: http.MethodPut, Path: "/api/v1/scim/v2/Users/{id}", OperationID: "put_scim_v2_users_id", Tag: "scim",
		Request: scimBody((*SCIMUserWriteRequest)(nil)), Success: scimOK((*SCIMUser)(nil)), Errors: commonErrors},
	{Method: http.MethodPatch, Path: "/api/v1/scim/v2/Users/{id}", OperationID: "patch_scim_v2_users_id", Tag: "scim",
		Request: scimBody((*SCIMPatchRequest)(nil)), Success: scimOK((*SCIMUser)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/scim/v2/Users/{id}", OperationID: "delete_scim_v2_users_id", Tag: "scim",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodGet, Path: "/api/v1/scim/v2/Groups", OperationID: "get_scim_v2_groups", Tag: "scim",
		Success: scimOK((*SCIMGroupListResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/scim/v2/Groups", OperationID: "post_scim_v2_groups", Tag: "scim",
		Request: scimBody((*SCIMGroupWriteRequest)(nil)), Success: scimCreated((*SCIMGroup)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/scim/v2/Groups/{id}", OperationID: "get_scim_v2_groups_id", Tag: "scim",
		Success: scimOK((*SCIMGroup)(nil)), Errors: commonErrors},
	{Method: http.MethodPut, Path: "/api/v1/scim/v2/Groups/{id}", OperationID: "put_scim_v2_groups_id", Tag: "scim",
		Request: scimBody((*SCIMGroupWriteRequest)(nil)), Success: scimOK((*SCIMGroup)(nil)), Errors: commonErrors},
	{Method: http.MethodPatch, Path: "/api/v1/scim/v2/Groups/{id}", OperationID: "patch_scim_v2_groups_id", Tag: "scim",
		Request: scimBody((*SCIMPatchRequest)(nil)), Success: scimOK((*SCIMGroup)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/scim/v2/Groups/{id}", OperationID: "delete_scim_v2_groups_id", Tag: "scim",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodGet, Path: "/api/v1/tenant/members", OperationID: "get_tenant_members", Tag: "identity",
		Success: ok((*TenantMemberList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/tenant/members", OperationID: "post_tenant_members", Tag: "identity",
		Request: jsonBody((*TenantMemberCreateRequest)(nil)), Success: created((*TenantMember)(nil)), Errors: commonErrors},
	{Method: http.MethodPatch, Path: "/api/v1/tenant/members/{userID}", OperationID: "patch_tenant_members_userID", Tag: "identity",
		Request: jsonBody((*TenantMemberUpdateRequest)(nil)), Success: noContent(), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/tenant/members/{userID}", OperationID: "delete_tenant_members_userID", Tag: "identity",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodGet, Path: "/api/v1/tenant", OperationID: "get_tenant", Tag: "tenant",
		Success: ok((*TenantOverview)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/tenant/quota", OperationID: "get_tenant_quota", Tag: "tenant",
		Success: ok((*TenantQuota)(nil)), Errors: commonErrors},
	{Method: http.MethodPatch, Path: "/api/v1/tenant/quota", OperationID: "patch_tenant_quota", Tag: "tenant",
		Request: jsonBody((*TenantQuotaUpdateRequest)(nil)), Success: ok((*TenantQuota)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/tenant/config", OperationID: "get_tenant_config", Tag: "configuration",
		Success: ok((*TenantConfiguration)(nil)), Errors: commonErrors},
	{Method: http.MethodPut, Path: "/api/v1/tenant/config", OperationID: "put_tenant_config", Tag: "configuration",
		Request: jsonBody((*TenantConfigurationUpdateRequest)(nil)), Success: ok((*TenantConfiguration)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/tenant/config/health", OperationID: "get_tenant_config_health", Tag: "configuration",
		Success: ok((*ConfigHealth)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/tenant/config/test-connection", OperationID: "post_tenant_config_test_connection", Tag: "configuration",
		Request: jsonBody((*ConfigConnectionTestRequest)(nil)), Success: ok((*ConfigConnectionTestResult)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/config/preview", OperationID: "post_config_preview", Tag: "configuration",
		Request: jsonBody((*ConfigChangePreviewRequest)(nil)), Success: ok((*ConfigChangePreview)(nil)), Errors: commonErrors},

	// knowledge bases
	{Method: http.MethodGet, Path: "/api/v1/presets", OperationID: "get_presets", Tag: "presets",
		Success: ok((*PresetList)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/presets/{name}/{version}", OperationID: "get_presets_name_version", Tag: "presets",
		Success: ok((*PresetDetail)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/presets", OperationID: "post_presets", Tag: "presets",
		Request: jsonBody((*PresetWriteRequest)(nil)), Success: created((*PresetDetail)(nil)), Errors: commonErrors},
	{Method: http.MethodPut, Path: "/api/v1/presets/{name}/{version}", OperationID: "put_presets_name_version", Tag: "presets",
		Request: jsonBody((*PresetWriteRequest)(nil)), Success: ok((*PresetDetail)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/presets/{name}/{version}", OperationID: "delete_presets_name_version", Tag: "presets",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodPost, Path: "/api/v1/presets/{name}/{version}/clone", OperationID: "post_presets_name_version_clone", Tag: "presets",
		Request: jsonBody((*PresetCloneRequest)(nil)), Success: created((*PresetDetail)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases", OperationID: "get_knowledge_bases", Tag: "knowledge-bases",
		Success: ok((*KnowledgeBaseList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases", OperationID: "post_knowledge_bases", Tag: "knowledge-bases",
		Request: jsonBody((*KnowledgeBaseCreateRequest)(nil)), Success: created((*KnowledgeBase)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}", OperationID: "get_knowledge_bases_id", Tag: "knowledge-bases",
		Success: ok((*KnowledgeBase)(nil)), Errors: commonErrors},
	{Method: http.MethodPatch, Path: "/api/v1/knowledge-bases/{id}", OperationID: "patch_knowledge_bases_id", Tag: "knowledge-bases",
		Request: jsonBody((*KnowledgeBaseUpdateRequest)(nil)), Success: ok((*KnowledgeBase)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/knowledge-bases/{id}", OperationID: "delete_knowledge_bases_id", Tag: "knowledge-bases",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/configuration", OperationID: "get_knowledge_bases_id_configuration", Tag: "knowledge-bases",
		Success: ok((*KnowledgeBaseConfiguration)(nil)), Errors: commonErrors},
	{Method: http.MethodPut, Path: "/api/v1/knowledge-bases/{id}/retrieval-config", OperationID: "put_knowledge_bases_id_retrieval_config", Tag: "knowledge-bases",
		Request: jsonBody((*RetrievalConfigUpdateRequest)(nil)), Success: ok((*KnowledgeBaseConfiguration)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/members", OperationID: "get_knowledge_bases_id_members", Tag: "knowledge-bases",
		Success: ok((*KnowledgeBaseMemberList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/members", OperationID: "post_knowledge_bases_id_members", Tag: "knowledge-bases",
		Request: jsonBody((*KnowledgeBaseMemberCreateRequest)(nil)), Success: created((*KnowledgeBaseMember)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/knowledge-bases/{id}/members/{userID}", OperationID: "delete_knowledge_bases_id_members_userID", Tag: "knowledge-bases",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/folder-acls", OperationID: "get_knowledge_bases_id_folder_acls", Tag: "knowledge-bases",
		Success: ok((*KnowledgeBaseFolderACLList)(nil)), Errors: commonErrors},

	// documents
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/documents", OperationID: "get_knowledge_bases_id_documents", Tag: "documents",
		Query: []Param{
			{Name: "limit", Type: "integer", Description: "Maximum number of documents per page"},
			{Name: "cursor", Type: "string", Description: "Opaque pagination cursor from the previous page"},
			{Name: "folder_id", Type: "string", Description: "Filter documents within a folder"},
			{Name: "tag_ids", Type: "string", Description: "Comma-separated tag IDs (AND filter)"},
		},
		Success: ok((*DocumentPage)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/documents", OperationID: "post_knowledge_bases_id_documents", Tag: "documents",
		Headers: []Param{
			{Name: "Idempotency-Key", Type: "string", Description: "Optional idempotency token for deduplicating upload retries"},
		},
		Request: &RequestBody{ContentType: "multipart/form-data", Schema: (*DocumentUploadRequest)(nil), Required: true},
		Success: accepted((*DocumentView)(nil)), Errors: []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestEntityTooLarge, http.StatusTooManyRequests, http.StatusInternalServerError}},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/uploads", OperationID: "post_knowledge_bases_id_uploads", Tag: "documents",
		Request: jsonBody((*UploadSessionCreateRequest)(nil)), Success: created((*UploadSessionView)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/uploads/{id}", OperationID: "get_uploads_id", Tag: "documents",
		Success: ok((*UploadSessionView)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/uploads/{id}/urls", OperationID: "post_uploads_id_urls", Tag: "documents",
		Success: ok((*UploadSessionView)(nil)), Errors: commonErrors},
	{Method: http.MethodPut, Path: "/api/v1/uploads/{id}/parts/{part}", OperationID: "put_uploads_id_parts_part", Tag: "documents",
		Request: &RequestBody{ContentType: "application/octet-stream", Required: true},
		Success: ok((*UploadSessionView)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/uploads/{id}/complete", OperationID: "post_uploads_id_complete", Tag: "documents",
		Success: accepted((*DocumentView)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/uploads/{id}", OperationID: "delete_uploads_id", Tag: "documents",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodGet, Path: "/api/v1/documents/{id}", OperationID: "get_documents_id", Tag: "documents",
		Success: ok((*DocumentView)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/documents/{id}", OperationID: "delete_documents_id", Tag: "documents",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodGet, Path: "/api/v1/documents/{id}/preview", OperationID: "get_documents_id_preview", Tag: "documents",
		Success: binaryBody(), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/documents/{id}/content", OperationID: "get_documents_id_content", Tag: "documents",
		Success: ok((*DocumentPreview)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/documents/{id}/chunks", OperationID: "get_documents_id_chunks", Tag: "documents",
		Query: []Param{
			{Name: "limit", Type: "integer", Description: "Maximum number of chunks per page"},
			{Name: "cursor", Type: "integer", Description: "Chunk ordinal cursor for pagination"},
		},
		Success: ok((*ChunkPage)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/documents/{id}/status", OperationID: "get_documents_id_status", Tag: "documents",
		Success: ok((*DocumentStatus)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/documents/{id}/index-estimate", OperationID: "get_documents_id_index_estimate", Tag: "documents",
		Success: ok((*DocumentIndexEstimate)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/documents/{id}/ocr-review", OperationID: "get_documents_id_ocr_review", Tag: "documents",
		Success: ok((*DocumentOCRReview)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/documents/{id}/pages/{page}/image", OperationID: "get_documents_id_pages_page_image", Tag: "documents",
		Success: binaryBody(), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/documents/{id}/pages/{page}/ocr-retry", OperationID: "post_documents_id_pages_page_ocr_retry", Tag: "documents",
		Success: accepted((*OCRPageRetryResult)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/documents/{id}/index-mode", OperationID: "post_documents_id_index_mode", Tag: "documents",
		Request: jsonBody((*DocumentIndexModeRequest)(nil)), Success: accepted((*StartResult)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/documents/{id}/versions", OperationID: "get_documents_id_versions", Tag: "documents",
		Success: ok((*DocumentVersionPage)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/chunks/{chunkID}", OperationID: "get_chunks_chunkID", Tag: "documents",
		Success: ok((*Chunk)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/chunks/{chunkID}/revisions", OperationID: "get_chunks_chunkID_revisions", Tag: "documents",
		Success: ok((*ChunkRevisionPage)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/chunks/{chunkID}/revisions", OperationID: "post_chunks_chunkID_revisions", Tag: "documents",
		Request: jsonBody((*ChunkEditRequest)(nil)), Success: ok((*Chunk)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/chunks/{chunkID}/revisions/{revision}/activate", OperationID: "post_chunks_chunkID_revisions_revision_activate", Tag: "documents",
		Success: ok((*Chunk)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/documents/{id}/reparse", OperationID: "post_documents_id_reparse", Tag: "documents",
		Success: accepted((*DocumentView)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/documents/{id}/tables/rebuild", OperationID: "post_documents_id_tables_rebuild", Tag: "documents",
		Success: accepted((*DocumentView)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/documents/{id}/versions/{versionID}/activate", OperationID: "post_documents_id_versions_versionID_activate", Tag: "documents",
		Success: ok((*DocumentView)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/documents/{id}/restore", OperationID: "post_documents_id_restore", Tag: "documents",
		Success: ok((*DocumentEnvelope)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/documents/{id}/purge", OperationID: "post_documents_id_purge", Tag: "documents",
		Success: noContent(), Errors: commonErrors},

	// knowledge space: folders, tags and batch document actions
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/folders", OperationID: "get_knowledge_bases_id_folders", Tag: "documents",
		Success: ok((*FolderList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/folders", OperationID: "post_knowledge_bases_id_folders", Tag: "documents",
		Request: jsonBody((*FolderCreateRequest)(nil)), Success: created((*Folder)(nil)), Errors: commonErrors},
	{Method: http.MethodPatch, Path: "/api/v1/folders/{folderID}", OperationID: "patch_folders_folderID", Tag: "documents",
		Request: jsonBody((*FolderUpdateRequest)(nil)), Success: ok((*Folder)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/folders/{folderID}", OperationID: "delete_folders_folderID", Tag: "documents",
		Success: noContent(), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/folders/{folderID}/acl", OperationID: "get_folders_folderID_acl", Tag: "documents",
		Success: ok((*FolderACLEntryList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/folders/{folderID}/acl", OperationID: "post_folders_folderID_acl", Tag: "documents",
		Request: jsonBody((*FolderACLUpsertRequest)(nil)), Success: ok((*FolderACLEntry)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/folders/{folderID}/acl/{userID}", OperationID: "delete_folders_folderID_acl_userID", Tag: "documents",
		Success: noContent(), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/tags", OperationID: "get_knowledge_bases_id_tags", Tag: "documents",
		Success: ok((*TagList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/tags", OperationID: "post_knowledge_bases_id_tags", Tag: "documents",
		Request: jsonBody((*TagCreateRequest)(nil)), Success: created((*Tag)(nil)), Errors: commonErrors},
	{Method: http.MethodPatch, Path: "/api/v1/tags/{tagID}", OperationID: "patch_tags_tagID", Tag: "documents",
		Request: jsonBody((*TagUpdateRequest)(nil)), Success: ok((*Tag)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/tags/{tagID}", OperationID: "delete_tags_tagID", Tag: "documents",
		Success: noContent(), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/documents/batch", OperationID: "post_knowledge_bases_id_documents_batch", Tag: "documents",
		Request: jsonBody((*BatchDocumentsRequest)(nil)), Success: ok((*BatchDocumentsResult)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/tables", OperationID: "get_knowledge_bases_id_tables", Tag: "documents",
		Success: ok((*TableAssetList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/tables/query", OperationID: "post_knowledge_bases_id_tables_query", Tag: "documents",
		Request: jsonBody((*TableQueryRequest)(nil)), Success: ok((*TableQueryResult)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/tables/ask", OperationID: "post_knowledge_bases_id_tables_ask", Tag: "documents",
		Request: jsonBody((*TableAskRequest)(nil)), Success: ok((*TableAskResult)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/tables/ask/sql", OperationID: "post_knowledge_bases_id_tables_ask_sql", Tag: "documents",
		Request: jsonBody((*TableAskSQLRequest)(nil)), Success: ok((*TableAskSQLResult)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/tables/sql", OperationID: "post_knowledge_bases_id_tables_sql", Tag: "documents",
		Request: jsonBody((*TableSQLRequest)(nil)), Success: ok((*TableSQLResult)(nil)), Errors: commonErrors},

	// conversations
	{Method: http.MethodPost, Path: "/api/v1/search", OperationID: "post_search", Tag: "conversations",
		Request: jsonBody((*SearchRequest)(nil)), Success: ok((*EvidenceSet)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/sessions", OperationID: "get_sessions", Tag: "conversations",
		Success: ok((*ConversationList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/sessions", OperationID: "post_sessions", Tag: "conversations",
		Request: jsonBody((*ConversationCreateRequest)(nil)), Success: created((*Conversation)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/sessions/{id}/messages", OperationID: "get_sessions_id_messages", Tag: "conversations",
		Success: ok((*MessageList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/sessions/{id}/messages/{messageId}/feedback", OperationID: "post_sessions_id_messages_messageId_feedback", Tag: "conversations",
		Request: jsonBody((*RetrievalFeedbackRequest)(nil)), Success: noContent(), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/sessions/{id}/messages", OperationID: "post_sessions_id_messages", Tag: "conversations",
		Request: jsonBody((*MessageCreateRequest)(nil)), Success: eventStream((*StreamEvent)(nil)),
		Errors: []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusUnprocessableEntity, http.StatusTooManyRequests, http.StatusInternalServerError}},
	{Method: http.MethodGet, Path: "/api/v1/requests/{requestID}/events", OperationID: "get_requests_requestID_events", Tag: "conversations",
		Query: []Param{
			{Name: "stream", Type: "string", Description: "Set to 1 to keep tailing until a terminal event arrives"},
			{Name: "after", Type: "integer", Description: "Resume after this stream sequence number"},
		},
		Headers: []Param{
			{Name: "Last-Event-ID", Type: "string", Description: "SSE Last-Event-ID header (<requestId>:<sequence>) for reconnect resume"},
		},
		Success: eventStream((*StreamEvent)(nil)), Errors: []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError}},
	{Method: http.MethodPost, Path: "/api/v1/requests/{requestId}/cancel", OperationID: "post_requests_requestId_cancel", Tag: "conversations",
		Success: ok((*CancelAnswerResponse)(nil)), Errors: []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError}},

	// connectors
	{Method: http.MethodGet, Path: "/api/v1/connector-types", OperationID: "get_connector_types", Tag: "connectors",
		Success: ok((*ConnectorTypeList)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/connectors", OperationID: "get_knowledge_bases_id_connectors", Tag: "connectors",
		Success: ok((*ConnectorList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/connectors", OperationID: "post_knowledge_bases_id_connectors", Tag: "connectors",
		Request: jsonBody((*ConnectorCreateRequest)(nil)), Success: created((*Connector)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/sync/cancel", OperationID: "post_knowledge_bases_id_sync_cancel", Tag: "connectors",
		Success: accepted((*CancelResult)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/connectors/{id}", OperationID: "get_connectors_id", Tag: "connectors",
		Success: ok((*Connector)(nil)), Errors: commonErrors},
	{Method: http.MethodPatch, Path: "/api/v1/connectors/{id}", OperationID: "patch_connectors_id", Tag: "connectors",
		Request: jsonBody((*ConnectorUpdateRequest)(nil)), Success: ok((*Connector)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/connectors/{id}", OperationID: "delete_connectors_id", Tag: "connectors",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodPost, Path: "/api/v1/connectors/{id}/sync", OperationID: "post_connectors_id_sync", Tag: "connectors",
		Success: accepted((*ConnectorRun)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/connectors/{id}/test", OperationID: "post_connectors_id_test", Tag: "connectors",
		Success: ok((*ConnectorTestResult)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/connectors/{id}/cancel", OperationID: "post_connectors_id_cancel", Tag: "connectors",
		Success: accepted((*CancelResult)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/connectors/{id}/permissions", OperationID: "get_connectors_id_permissions", Tag: "connectors",
		Success: ok((*ConnectorPermissions)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/connectors/{id}/runs", OperationID: "get_connectors_id_runs", Tag: "connectors",
		Success: ok((*ConnectorRunList)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/connectors/{id}/runs/{runId}", OperationID: "get_connectors_id_runs_runId", Tag: "connectors",
		Success: ok((*ConnectorRun)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/connectors/{id}/runs/{runId}/retry", OperationID: "post_connectors_id_runs_runId_retry", Tag: "connectors",
		Success: accepted((*ConnectorRun)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/connectors/{id}/runs/{runId}/cancel", OperationID: "post_connectors_id_runs_runId_cancel", Tag: "connectors",
		Success: accepted((*ConnectorRun)(nil)), Errors: commonErrors},

	// projections
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/projection", OperationID: "get_knowledge_bases_id_projection", Tag: "projections",
		Success: ok((*ProjectionState)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/wiki/pages", OperationID: "get_knowledge_bases_id_wiki_pages", Tag: "projections",
		Success: ok((*WikiPageList)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/wiki/runs", OperationID: "get_knowledge_bases_id_wiki_runs", Tag: "projections",
		Success: ok((*WikiRunList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/wiki/rebuild", OperationID: "post_knowledge_bases_id_wiki_rebuild", Tag: "projections",
		Success: accepted((*StartResult)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/wiki/generations/{generationId}/rollback", OperationID: "post_knowledge_bases_id_wiki_generations_generationId_rollback", Tag: "projections",
		Success: ok((*WikiGenerationRollbackResult)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/knowledge/search", OperationID: "get_knowledge_bases_id_knowledge_search", Tag: "projections",
		Success: ok((*KnowledgeSearchResult)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/wiki/runs/{runId}", OperationID: "get_wiki_runs_runId", Tag: "projections",
		Success: ok((*WikiRunDetail)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/wiki/runs/{runId}/retry", OperationID: "post_wiki_runs_runId_retry", Tag: "projections",
		Success: accepted((*ProjectionRun)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/wiki/runs/{runId}/cancel", OperationID: "post_wiki_runs_runId_cancel", Tag: "projections",
		Success: accepted((*ProjectionRun)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/wiki/pages/{pageId}", OperationID: "get_wiki_pages_pageId", Tag: "projections",
		Success: ok((*WikiPageDetail)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/wiki/pages/{pageId}/versions", OperationID: "get_wiki_pages_pageId_versions", Tag: "projections",
		Success: ok((*WikiVersionList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/wiki/pages/{pageId}/versions/{versionId}/review", OperationID: "post_wiki_pages_pageId_versions_versionId_review", Tag: "projections",
		Request: jsonBody((*WikiReviewRequest)(nil)), Success: ok((*WikiPageVersion)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/wiki/pages/{pageId}/versions/{versionId}/publish", OperationID: "post_wiki_pages_pageId_versions_versionId_publish", Tag: "projections",
		Success: ok((*WikiPage)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/wiki/pages/{pageId}/rollback", OperationID: "post_wiki_pages_pageId_rollback", Tag: "projections",
		Request: jsonBody((*WikiRollbackRequest)(nil)), Success: ok((*WikiPage)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/graph/query", OperationID: "get_knowledge_bases_id_graph_query", Tag: "projections",
		Success: ok((*GraphQueryResult)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/graph/snapshots", OperationID: "get_knowledge_bases_id_graph_snapshots", Tag: "projections",
		Success: ok((*GraphSnapshotList)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/graph/runs", OperationID: "get_knowledge_bases_id_graph_runs", Tag: "projections",
		Success: ok((*GraphRunList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/graph/rebuild", OperationID: "post_knowledge_bases_id_graph_rebuild", Tag: "projections",
		Success: accepted((*StartResult)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/graph/snapshots/{snapshotId}", OperationID: "get_graph_snapshots_snapshotId", Tag: "projections",
		Success: ok((*GraphSnapshotDetail)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/graph/snapshots/{snapshotId}/review", OperationID: "post_graph_snapshots_snapshotId_review", Tag: "projections",
		Request: jsonBody((*GraphReviewRequest)(nil)), Success: ok((*GraphSnapshot)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/graph/runs/{runId}", OperationID: "get_graph_runs_runId", Tag: "projections",
		Success: ok((*GraphRunDetail)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/graph/runs/{runId}/retry", OperationID: "post_graph_runs_runId_retry", Tag: "projections",
		Success: accepted((*ProjectionRun)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/graph/runs/{runId}/cancel", OperationID: "post_graph_runs_runId_cancel", Tag: "projections",
		Success: accepted((*ProjectionRun)(nil)), Errors: commonErrors},

	// operations
	{Method: http.MethodGet, Path: "/api/v1/ops/tasks/{key}", OperationID: "get_ops_tasks_key", Tag: "operations",
		Success: ok((*TaskInspection)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/ops/dead-letters", OperationID: "get_ops_dead_letters", Tag: "operations",
		Success: ok((*DeadLetterList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/ops/dead-letters/{id}/retry", OperationID: "post_ops_dead_letters_id_retry", Tag: "operations",
		Success: noContent(), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/ops/dead-letters/{id}/discard", OperationID: "post_ops_dead_letters_id_discard", Tag: "operations",
		Success: noContent(), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/ops/pipelines/{id}/cancel", OperationID: "post_ops_pipelines_id_cancel", Tag: "operations",
		Success: noContent(), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/ops/reconcile", OperationID: "post_ops_reconcile", Tag: "operations",
		Success: ok((*ReconcileReport)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/ops/metrics", OperationID: "get_ops_metrics", Tag: "operations",
		Success: ok(OpsMetrics{}), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/ops/metrics/prometheus", OperationID: "get_ops_metrics_prometheus", Tag: "operations",
		Success: plainText(""), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/ops/quality", OperationID: "get_ops_quality", Tag: "operations",
		Success: ok((*RetrievalQualitySummary)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/ops/quality/eval-runs", OperationID: "post_ops_quality_eval_runs", Tag: "operations",
		Request: jsonBody((*RetrievalEvalRunRequest)(nil)), Success: created((*RetrievalEvalRun)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/ops/mcp/connections", OperationID: "get_ops_mcp_connections", Tag: "operations",
		Success: ok((*MCPConnectionsResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/ops/mcp/invocations", OperationID: "get_ops_mcp_invocations", Tag: "operations",
		Success: ok((*MCPInvocationPage)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/ops/model-usage", OperationID: "get_ops_model_usage", Tag: "operations",
		Success: ok((*ModelUsageSummaryResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/ops/model-budgets", OperationID: "get_ops_model_budgets", Tag: "operations",
		Success: ok((*ModelBudgetPolicyList)(nil)), Errors: commonErrors},
	{Method: http.MethodPut, Path: "/api/v1/ops/model-budgets", OperationID: "put_ops_model_budgets", Tag: "operations",
		Request: jsonBody((*ModelBudgetPolicyUpsertRequest)(nil)), Success: ok((*ModelBudgetPolicy)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/ops/model-budgets", OperationID: "delete_ops_model_budgets", Tag: "operations",
		Success: noContent(), Errors: deleteErrors},

	// model providers
	{Method: http.MethodGet, Path: "/api/v1/models/catalog", OperationID: "get_models_catalog", Tag: "models",
		Success: ok((*ModelCatalog)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/models/providers", OperationID: "get_models_providers", Tag: "models",
		Success: ok((*ModelProviderList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/models/providers", OperationID: "post_models_providers", Tag: "models",
		Request: jsonBody((*ModelProviderUpsertRequest)(nil)), Success: created((*ModelProvider)(nil)), Errors: commonErrors},
	{Method: http.MethodPatch, Path: "/api/v1/models/providers/{id}", OperationID: "patch_models_providers_id", Tag: "models",
		Request: jsonBody((*ModelProviderUpsertRequest)(nil)), Success: ok((*ModelProvider)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/models/providers/{id}", OperationID: "delete_models_providers_id", Tag: "models",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodPost, Path: "/api/v1/models/providers/{id}/test", OperationID: "post_models_providers_id_test", Tag: "models",
		Success: ok((*ModelProviderTestResult)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/models/vision", OperationID: "get_models_vision", Tag: "models",
		Success: ok((*VisionModelSetting)(nil)), Errors: commonErrors},
	{Method: http.MethodPut, Path: "/api/v1/models/vision", OperationID: "put_models_vision", Tag: "models",
		Request: jsonBody((*VisionModelSettingUpdateRequest)(nil)), Success: ok((*VisionModelSetting)(nil)), Errors: commonErrors},

	// embedding migration
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/embedding-migration", OperationID: "post_knowledge_bases_id_embedding_migration", Tag: "embedding-migration",
		Request: jsonBody((*EmbeddingMigrationStartRequest)(nil)), Success: accepted((*EmbeddingMigrationV1)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/knowledge-bases/{id}/embedding-migration", OperationID: "get_knowledge_bases_id_embedding_migration", Tag: "embedding-migration",
		Success: ok((*EmbeddingMigrationV1)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/embedding-migration/{migrationId}/cancel", OperationID: "post_knowledge_bases_id_embedding_migration_migrationId_cancel", Tag: "embedding-migration",
		Success: ok((*EmbeddingMigrationV1)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/embedding-migration/{migrationId}/cutover", OperationID: "post_knowledge_bases_id_embedding_migration_migrationId_cutover", Tag: "embedding-migration",
		Success: ok((*EmbeddingMigrationV1)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/embedding-migration/{migrationId}/rollback", OperationID: "post_knowledge_bases_id_embedding_migration_migrationId_rollback", Tag: "embedding-migration",
		Success: ok((*EmbeddingMigrationV1)(nil)), Errors: commonErrors},

	// access reviews (B33)
	{Method: http.MethodGet, Path: "/api/v1/access-reviews/findings", OperationID: "get_access_reviews_findings", Tag: "compliance",
		Success: ok((*AccessReviewFindingsResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/access-reviews/export", OperationID: "get_access_reviews_export", Tag: "compliance",
		Success: binaryBody(), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/access-reviews", OperationID: "get_access_reviews", Tag: "compliance",
		Query: []Param{
			{Name: "status", Type: "string", Description: "Filter access review campaigns by status"},
		},
		Success: ok((*AccessReviewCampaignList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/access-reviews", OperationID: "post_access_reviews", Tag: "compliance",
		Request: jsonBody((*AccessReviewCampaignCreateRequest)(nil)), Success: created((*AccessReviewCampaign)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/access-reviews/{id}", OperationID: "get_access_reviews_id", Tag: "compliance",
		Success: ok((*AccessReviewCampaignDetail)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/access-reviews/{id}/items/{itemId}/decision", OperationID: "post_access_reviews_id_items_itemId_decision", Tag: "compliance",
		Request: jsonBody((*AccessReviewDecisionRequest)(nil)), Success: ok((*AccessReviewItem)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/access-reviews/{id}/complete", OperationID: "post_access_reviews_id_complete", Tag: "compliance",
		Success: ok((*AccessReviewCampaign)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/access-reviews/{id}/cancel", OperationID: "post_access_reviews_id_cancel", Tag: "compliance",
		Success: ok((*AccessReviewCampaign)(nil)), Errors: commonErrors},

	// legal holds, retention policies & eDiscovery (B32)
	{Method: http.MethodGet, Path: "/api/v1/legal-holds", OperationID: "get_legal_holds", Tag: "compliance",
		Success: ok((*LegalHoldList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/legal-holds", OperationID: "post_legal_holds", Tag: "compliance",
		Request: jsonBody((*LegalHoldCreateRequest)(nil)), Success: created((*LegalHold)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/legal-holds/{id}", OperationID: "get_legal_holds_id", Tag: "compliance",
		Success: ok((*LegalHold)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/legal-holds/{id}/release", OperationID: "post_legal_holds_id_release", Tag: "compliance",
		Request: jsonBody((*LegalHoldReleaseRequest)(nil)), Success: ok((*LegalHold)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/retention-policies", OperationID: "get_retention_policies", Tag: "compliance",
		Success: ok((*RetentionPolicyList)(nil)), Errors: commonErrors},
	{Method: http.MethodPut, Path: "/api/v1/retention-policies", OperationID: "put_retention_policies", Tag: "compliance",
		Request: jsonBody((*RetentionPolicyUpsertRequest)(nil)), Success: ok((*RetentionPolicy)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/ediscovery/exports", OperationID: "get_ediscovery_exports", Tag: "compliance",
		Query: []Param{
			{Name: "status", Type: "string", Description: "Optional filter for eDiscovery export job status"},
		},
		Success: ok((*EDiscoveryExportList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/ediscovery/exports", OperationID: "post_ediscovery_exports", Tag: "compliance",
		Request: jsonBody((*EDiscoveryExportCreateRequest)(nil)), Success: accepted((*EDiscoveryExport)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/ediscovery/exports/{id}", OperationID: "get_ediscovery_exports_id", Tag: "compliance",
		Success: ok((*EDiscoveryExport)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/ediscovery/exports/{id}/download-link", OperationID: "post_ediscovery_exports_id_download_link", Tag: "compliance",
		Success: ok((*EDiscoveryDownloadLink)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/ediscovery/exports/{id}/download", OperationID: "get_ediscovery_exports_id_download", Tag: "compliance",
		Success: binaryBody(), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/knowledge-bases/{id}/embedding-migration/{migrationId}/finalize", OperationID: "post_knowledge_bases_id_embedding_migration_migrationId_finalize", Tag: "embedding-migration",
		Success: ok((*EmbeddingMigrationV1)(nil)), Errors: commonErrors},

	// remote MCP (B22-C: Streamable HTTP + legacy SSE)
	{Method: http.MethodPost, Path: "/api/v1/mcp", OperationID: "post_mcp_message", Tag: "mcp",
		Request: jsonBody((*MCPJSONRPCMessage)(nil)), Success: ok((*MCPJSONRPCMessage)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/mcp", OperationID: "get_mcp_stream", Tag: "mcp",
		Success: eventStream((*MCPJSONRPCMessage)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/mcp", OperationID: "delete_mcp_session", Tag: "mcp",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodGet, Path: "/api/v1/mcp/sse", OperationID: "get_mcp_sse", Tag: "mcp",
		Success: eventStream((*MCPJSONRPCMessage)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/mcp/sse", OperationID: "post_mcp_sse_message", Tag: "mcp",
		Request: jsonBody((*MCPJSONRPCMessage)(nil)), Success: accepted((*MCPJSONRPCMessage)(nil)), Errors: commonErrors},

	// compliance hardening (B8: audit integrity/export, KMS rotation, PII/DLP, model egress)
	{Method: http.MethodPost, Path: "/api/v1/audit/verify", OperationID: "post_audit_verify", Tag: "compliance",
		Success: ok((*AuditChainVerifyResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/audit/export", OperationID: "get_audit_export", Tag: "compliance",
		Query: []Param{
			{Name: "format", Type: "string", Description: "Export format (json or csv)"},
			{Name: "from", Type: "string", Description: "RFC3339 inclusive start timestamp"},
			{Name: "to", Type: "string", Description: "RFC3339 inclusive end timestamp"},
			{Name: "limit", Type: "integer", Description: "Maximum number of rows to export"},
		},
		Success: binaryBody(), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/compliance/status", OperationID: "get_compliance_status", Tag: "compliance",
		Success: ok((*ComplianceStatus)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/compliance/kms/rotate-credentials", OperationID: "post_compliance_kms_rotate_credentials", Tag: "compliance",
		Success: ok((*KMSRotationReport)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/compliance/dlp-policies", OperationID: "get_compliance_dlp_policies", Tag: "compliance",
		Success: ok((*DLPPolicyList)(nil)), Errors: commonErrors},
	{Method: http.MethodPut, Path: "/api/v1/compliance/dlp-policies", OperationID: "put_compliance_dlp_policies", Tag: "compliance",
		Request: jsonBody((*DLPPolicyUpsertRequest)(nil)), Success: ok((*DLPPolicy)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/compliance/dlp-policies/{id}", OperationID: "delete_compliance_dlp_policies_id", Tag: "compliance",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodPost, Path: "/api/v1/compliance/dlp/test", OperationID: "post_compliance_dlp_test", Tag: "compliance",
		Request: jsonBody((*DLPTestRequest)(nil)), Success: ok((*DLPTestResponse)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/compliance/egress-policy", OperationID: "get_compliance_egress_policy", Tag: "compliance",
		Success: ok((*EgressPolicy)(nil)), Errors: commonErrors},
	{Method: http.MethodPut, Path: "/api/v1/compliance/egress-policy", OperationID: "put_compliance_egress_policy", Tag: "compliance",
		Request: jsonBody((*EgressPolicyUpsertRequest)(nil)), Success: ok((*EgressPolicy)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/compliance/egress/check", OperationID: "post_compliance_egress_check", Tag: "compliance",
		Request: jsonBody((*EgressCheckRequest)(nil)), Success: ok((*EgressCheckResponse)(nil)), Errors: commonErrors},

	// provenance audit enhancement (B18: W3C PROV-O export & point-in-time evidence snapshots)
	{Method: http.MethodGet, Path: "/api/v1/provenance/answers/{messageId}", OperationID: "get_provenance_answer", Tag: "compliance",
		Query: []Param{
			{Name: "includeText", Type: "boolean", Description: "Include chunk text excerpts in provenance nodes"},
		},
		Success: ok((*AnswerProvenance)(nil)), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/provenance/answers/{messageId}/export", OperationID: "get_provenance_answer_export", Tag: "compliance",
		Query: []Param{
			{Name: "format", Type: "string", Description: "Export format: jsonld or turtle"},
			{Name: "includeText", Type: "boolean", Description: "Include chunk text excerpts in exported graph"},
		},
		Success: binaryBody(), Errors: commonErrors},
	{Method: http.MethodGet, Path: "/api/v1/provenance/snapshots", OperationID: "get_provenance_snapshots", Tag: "compliance",
		Query: []Param{
			{Name: "at", Type: "string", Required: true, Description: "RFC3339 point-in-time timestamp"},
			{Name: "format", Type: "string", Description: "Response format: json, jsonld, or turtle"},
			{Name: "knowledgeBaseId", Type: "string", Description: "Filter snapshot to a single knowledge base"},
			{Name: "documentId", Type: "string", Description: "Filter snapshot to a single document"},
			{Name: "limit", Type: "integer", Description: "Maximum number of evidence items to return"},
			{Name: "offset", Type: "integer", Description: "Pagination offset"},
			{Name: "includeText", Type: "boolean", Description: "Include chunk text excerpts"},
		},
		Success: ok((*PointInTimeSnapshot)(nil)), Errors: commonErrors},

	// department tree & organization principals (B6-d)
	{Method: http.MethodGet, Path: "/api/v1/departments", OperationID: "get_departments", Tag: "tenant",
		Success: ok((*DepartmentList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/departments", OperationID: "post_departments", Tag: "tenant",
		Request: jsonBody((*DepartmentCreateRequest)(nil)), Success: created((*Department)(nil)), Errors: commonErrors},
	{Method: http.MethodPatch, Path: "/api/v1/departments/{id}", OperationID: "patch_departments_id", Tag: "tenant",
		Request: jsonBody((*DepartmentUpdateRequest)(nil)), Success: ok((*Department)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/departments/{id}", OperationID: "delete_departments_id", Tag: "tenant",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodGet, Path: "/api/v1/departments/{id}/members", OperationID: "get_departments_id_members", Tag: "tenant",
		Success: ok((*DepartmentMemberList)(nil)), Errors: commonErrors},
	{Method: http.MethodPost, Path: "/api/v1/departments/{id}/members", OperationID: "post_departments_id_members", Tag: "tenant",
		Request: jsonBody((*DepartmentMembersAddRequest)(nil)), Success: ok((*DepartmentMemberList)(nil)), Errors: commonErrors},
	{Method: http.MethodDelete, Path: "/api/v1/departments/{id}/members/{userID}", OperationID: "delete_departments_id_members_userID", Tag: "tenant",
		Success: noContent(), Errors: deleteErrors},
	{Method: http.MethodGet, Path: "/api/v1/identity/groups", OperationID: "get_identity_groups", Tag: "tenant",
		Success: ok((*IdentityGroupList)(nil)), Errors: commonErrors},

	// OpenAI-compatible facade
	{Method: http.MethodGet, Path: "/v1/models", OperationID: "get_openai_models", Tag: "openai",
		Success: ok((*OpenAIModelList)(nil)), Errors: []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusInternalServerError}},
	{Method: http.MethodPost, Path: "/v1/chat/completions", OperationID: "post_openai_chat_completions", Tag: "openai",
		Request: jsonBody((*OpenAIChatCompletionRequest)(nil)),
		Success: ok((*OpenAIChatCompletionResponse)(nil)),
		Errors:  []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity, http.StatusTooManyRequests, http.StatusGatewayTimeout, http.StatusInternalServerError}},
}
