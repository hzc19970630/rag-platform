package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/ops"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/transport/mcpserver"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

// inProcessMCPBackend executes MCP operations directly against the domain
// services using the caller's live, re-authenticated principal.
type inProcessMCPBackend struct {
	cfg           config.Config
	deps          MCPRemoteDeps
	rawToken      string
	basePrincipal authz.Principal
	transportPath string
}

var _ mcpserver.Backend = (*inProcessMCPBackend)(nil)

// liveContext resolves the authenticated principal for one MCP operation.
// It first reuses the principal already verified by mcpRemoteAuthMiddleware for
// the active HTTP request (avoiding a duplicate DB credential lookup per call),
// falling back to re-authentication only when no per-request verified principal
// is attached (e.g., async legacy SSE delivery after POST returned 202).
func (b *inProcessMCPBackend) liveContext(ctx context.Context) (context.Context, authz.Principal, error) {
	if cached, ok := ctx.Value(mcpCallPrincipalCtxKey{}).(authz.Principal); ok && cached.TenantID != "" {
		return tenantdb.WithTenant(ctx, cached.TenantID), cached, nil
	}
	if verified, ok := verifiedRequestPrincipal(ctx); ok {
		if verified.MustChangePassword {
			return ctx, authz.Principal{}, mapDomainError(apperror.ErrPasswordChangeRequired)
		}
		if verified.MFASetupRequired {
			return ctx, authz.Principal{}, mapDomainError(apperror.ErrMFASetupRequired)
		}
		return tenantdb.WithTenant(ctx, verified.TenantID), verified, nil
	}
	if b.deps.Identity == nil {
		return ctx, authz.Principal{}, mapDomainError(apperror.ErrUnauthenticated)
	}
	var principal authz.Principal
	var err error
	if strings.HasPrefix(b.rawToken, "rk_") {
		principal, err = b.deps.Identity.AuthenticateAPIKey(ctx, b.rawToken)
	} else {
		principal, err = b.deps.Identity.Authenticate(ctx, b.rawToken)
	}
	if err != nil {
		return ctx, authz.Principal{}, mapDomainError(err)
	}
	if principal.MustChangePassword {
		return ctx, authz.Principal{}, mapDomainError(apperror.ErrPasswordChangeRequired)
	}
	if principal.MFASetupRequired {
		return ctx, authz.Principal{}, mapDomainError(apperror.ErrMFASetupRequired)
	}
	principal = b.withFreshRequestMetadata(ctx, principal)
	return tenantdb.WithTenant(ctx, principal.TenantID), principal, nil
}

// mcpCallCache memoizes the resolved principal, IdentityInfo, and base
// AuthorizationScope for the duration of a single MCP call so middleware
// policy checks, default KB resolution, and tool execution share one
// BuildScope round-trip instead of repeating 2-3x per tools/call.
type mcpCallCache struct {
	mu           sync.Mutex
	principal    authz.Principal
	identitySet  bool
	identity     mcpserver.IdentityInfo
	baseScopeSet bool
	baseScope    authz.AuthorizationScope
}

func mcpCallCacheFromContext(ctx context.Context) *mcpCallCache {
	if ctx == nil {
		return nil
	}
	cache, _ := ctx.Value(mcpCallCacheCtxKey{}).(*mcpCallCache)
	return cache
}

func verifiedRequestPrincipal(ctx context.Context) (authz.Principal, bool) {
	if headers := mcpserver.RequestHeadersFromContext(ctx); headers != nil {
		if nonce := strings.TrimSpace(headers.Get(mcpInternalMetaHeader)); nonce != "" {
			if meta, ok := loadMCPRequestMeta(nonce); ok && meta.Principal.TenantID != "" {
				return meta.Principal, true
			}
		}
	}
	return authz.Principal{}, false
}

func (b *inProcessMCPBackend) traceID(ctx context.Context) string {
	if headers := mcpserver.RequestHeadersFromContext(ctx); headers != nil {
		if nonce := strings.TrimSpace(headers.Get(mcpInternalMetaHeader)); nonce != "" {
			if meta, ok := loadMCPRequestMeta(nonce); ok && meta.TraceID != "" {
				return meta.TraceID
			}
		}
		if traceID := sanitizeHeaderValue(headers.Get("X-Trace-ID"), 128); traceID != "" {
			return traceID
		}
	}
	if authInfo, ok := ctx.Value(mcpRemoteAuthCtxKey{}).(mcpRemoteAuth); ok && authInfo.TraceID != "" {
		return authInfo.TraceID
	}
	return observability.TraceID(ctx)
}

// withFreshRequestMetadata refreshes per-request RequestID, IPAddress, and
// UserAgent from the current HTTP request instead of reusing stale
// session-creation metadata from basePrincipal. Stateful Streamable HTTP and
// SSE sessions execute tool calls on the session context while carrying each
// incoming HTTP request's headers on RequestExtra.Header.
func (b *inProcessMCPBackend) withFreshRequestMetadata(ctx context.Context, principal authz.Principal) authz.Principal {
	reqPrincipal := b.basePrincipal
	if authInfo, ok := ctx.Value(mcpRemoteAuthCtxKey{}).(mcpRemoteAuth); ok {
		if authInfo.Principal.RequestID != "" {
			reqPrincipal.RequestID = authInfo.Principal.RequestID
		} else if authInfo.RequestID != "" {
			reqPrincipal.RequestID = authInfo.RequestID
		}
		if authInfo.Principal.IPAddress != "" {
			reqPrincipal.IPAddress = authInfo.Principal.IPAddress
		}
		if authInfo.Principal.UserAgent != "" {
			reqPrincipal.UserAgent = authInfo.Principal.UserAgent
		}
	}
	if headers := mcpserver.RequestHeadersFromContext(ctx); headers != nil {
		if nonce := strings.TrimSpace(headers.Get(mcpInternalMetaHeader)); nonce != "" {
			if meta, ok := loadMCPRequestMeta(nonce); ok {
				if meta.RequestID != "" {
					reqPrincipal.RequestID = meta.RequestID
				}
				if meta.IPAddress != "" {
					reqPrincipal.IPAddress = meta.IPAddress
				}
				if meta.UserAgent != "" {
					reqPrincipal.UserAgent = meta.UserAgent
				}
				principal.RequestID = reqPrincipal.RequestID
				principal.IPAddress = reqPrincipal.IPAddress
				principal.UserAgent = reqPrincipal.UserAgent
				return principal
			}
		}
		if reqID := sanitizeHeaderValue(headers.Get("X-Request-ID"), 128); reqID != "" {
			reqPrincipal.RequestID = reqID
		}
		if ua := sanitizeHeaderValue(headers.Get("User-Agent"), 512); ua != "" {
			reqPrincipal.UserAgent = ua
		}
	}
	principal.RequestID = reqPrincipal.RequestID
	principal.IPAddress = reqPrincipal.IPAddress
	principal.UserAgent = reqPrincipal.UserAgent
	return principal
}

func (b *inProcessMCPBackend) auditPrincipal(ctx context.Context) authz.Principal {
	principal := b.basePrincipal
	if cached, ok := ctx.Value(mcpCallPrincipalCtxKey{}).(authz.Principal); ok && cached.TenantID != "" {
		principal = cached
	}
	return b.withFreshRequestMetadata(ctx, principal)
}

func (b *inProcessMCPBackend) hooks() mcpserver.Hooks {
	return mcpserver.Hooks{
		// Rate limiting is already enforced once per HTTP request in
		// mcpRemoteAuthMiddleware (no double-charging); BeforeCall re-verifies
		// the credential once and attaches it to callCtx for O(1) reuse.
		BeforeCall: func(ctx context.Context, _, _ string) (context.Context, error) {
			nextCtx, principal, err := b.liveContext(ctx)
			if err != nil {
				return ctx, err
			}
			cache := &mcpCallCache{principal: principal}
			nextCtx = context.WithValue(nextCtx, mcpCallPrincipalCtxKey{}, principal)
			return context.WithValue(nextCtx, mcpCallCacheCtxKey{}, cache), nil
		},
		OnDenied: func(ctx context.Context, toolName string) {
			if b.deps.Authorization == nil {
				return
			}
			principal := b.auditPrincipal(ctx)
			auditCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), principal.TenantID), 2*time.Second)
			defer cancel()
			_ = b.deps.Authorization.RecordMCPToolDenied(auditCtx, principal, toolName, b.transportPath)
		},
		OnInvocation: func(ctx context.Context, ev mcpserver.InvocationEvent) {
			outcome := mcpOutcome(ev.StatusCode)
			if b.deps.Metrics != nil {
				metricTool := mcpMetricToolLabel(ev.ToolName)
				b.deps.Metrics.Inc("mcp_tool_calls_total", observability.Labels(
					"tool", metricTool,
					"status", strconv.Itoa(ev.StatusCode),
					"outcome", outcome,
				))
				b.deps.Metrics.Observe("mcp_tool_duration_ms", ev.Duration, observability.Labels("tool", metricTool))
			}
			principal := b.auditPrincipal(ctx)
			if b.deps.Ops == nil || principal.CredentialType != "api_key" || principal.CredentialID == "" {
				return
			}
			recordCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), principal.TenantID), 2*time.Second)
			defer cancel()
			_ = b.deps.Ops.RecordMCPInvocation(recordCtx, ops.MCPToolInvocationInput{
				TenantID:   principal.TenantID,
				APIKeyID:   principal.CredentialID,
				ActorID:    principal.SubjectID,
				ToolName:   sanitizeHeaderValue(ev.ToolName, 64),
				ClientName: sanitizeHeaderValue(ev.ClientName, 128),
				Method:     "MCP",
				Path:       b.transportPath,
				StatusCode: ev.StatusCode,
				Outcome:    outcome,
				ErrorCode:  ev.ErrorCode,
				DurationMS: ev.Duration.Milliseconds(),
				RequestID:  principal.RequestID,
				CreatedAt:  time.Now(),
			})
		},
	}
}

func (b *inProcessMCPBackend) LoadIdentity(ctx context.Context) (mcpserver.IdentityInfo, error) {
	if b.deps.Authorization == nil {
		return mcpserver.IdentityInfo{}, serviceUnavailableMCPError("authorization")
	}
	if cache := mcpCallCacheFromContext(ctx); cache != nil {
		cache.mu.Lock()
		if cache.identitySet {
			cached := cache.identity
			cache.mu.Unlock()
			return cached, nil
		}
		cache.mu.Unlock()
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return mcpserver.IdentityInfo{}, err
	}
	scope, err := b.deps.Authorization.BuildScope(ctx, principal, authz.QueryTarget{})
	if err != nil {
		return mcpserver.IdentityInfo{}, mapDomainError(err)
	}
	info := mcpserver.IdentityInfo{
		Available:           true,
		CredentialType:      principal.CredentialType,
		Capabilities:        append([]string(nil), scope.Capabilities...),
		AllowedMCPTools:     append([]string(nil), principal.APIKeyAllowedMCPTools...),
		ScopeKBIDs:          append([]string(nil), scope.KnowledgeBaseIDs...),
		WriteToolsEnabled:   b.cfg.MCP.WriteToolsEnabled,
		WriteMaxUploadBytes: b.cfg.MCP.WriteMaxUploadBytes,
	}
	if cache := mcpCallCacheFromContext(ctx); cache != nil {
		cache.mu.Lock()
		cache.baseScope = scope
		cache.baseScopeSet = true
		cache.identity = info
		cache.identitySet = true
		cache.mu.Unlock()
	}
	return info, nil
}

func (b *inProcessMCPBackend) scopeForQueryTarget(ctx context.Context, principal authz.Principal, target authz.QueryTarget) (authz.AuthorizationScope, error) {
	if cache := mcpCallCacheFromContext(ctx); cache != nil {
		cache.mu.Lock()
		hasBase := cache.baseScopeSet
		base := cache.baseScope
		cache.mu.Unlock()
		if hasBase {
			if err := validateQueryTargetInScope(base, target); err != nil {
				return authz.AuthorizationScope{}, err
			}
			return base, nil
		}
	}
	return b.deps.Authorization.BuildScope(ctx, principal, target)
}

func validateQueryTargetInScope(scope authz.AuthorizationScope, target authz.QueryTarget) error {
	allowed := make(map[string]struct{}, len(scope.KnowledgeBaseIDs))
	for _, id := range scope.KnowledgeBaseIDs {
		allowed[id] = struct{}{}
	}
	if target.KnowledgeBaseID != "" {
		if _, ok := allowed[target.KnowledgeBaseID]; !ok {
			return apperror.ErrForbidden
		}
	}
	for _, requestedKB := range target.KnowledgeBaseIDs {
		trimmed := strings.TrimSpace(requestedKB)
		if trimmed == "" {
			continue
		}
		if _, ok := allowed[trimmed]; !ok {
			return apperror.ErrForbidden
		}
	}
	return nil
}

func (b *inProcessMCPBackend) ListKnowledgeBases(ctx context.Context) (any, []mcpserver.KnowledgeBaseSummary, error) {
	if b.deps.KnowledgeBase == nil {
		return nil, nil, serviceUnavailableMCPError("knowledge_base")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	rows, err := b.deps.KnowledgeBase.List(ctx, principal)
	if err != nil {
		return nil, nil, mapDomainError(err)
	}
	items := make([]contract.KnowledgeBase, 0, len(rows))
	summaries := make([]mcpserver.KnowledgeBaseSummary, 0, len(rows))
	for _, row := range rows {
		items = append(items, views.KnowledgeBase(row))
		summaries = append(summaries, mcpserver.KnowledgeBaseSummary{
			ID:          row.ID,
			Name:        row.Name,
			Description: row.Description,
		})
	}
	return contract.KnowledgeBaseList{Items: items}, summaries, nil
}

func (b *inProcessMCPBackend) GetKnowledgeBase(ctx context.Context, kbID string) (any, error) {
	if b.deps.KnowledgeBase == nil {
		return nil, serviceUnavailableMCPError("knowledge_base")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	row, err := b.deps.KnowledgeBase.Get(ctx, principal, kbID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.KnowledgeBase(row), nil
}

func (b *inProcessMCPBackend) CountKnowledgeBaseDocuments(ctx context.Context, kbID string) (int, bool, error) {
	if b.deps.Ingestion == nil {
		return 0, false, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return 0, false, err
	}
	total := 0
	cursor := ""
	for pageNum := 0; pageNum < mcpMaxResourceCountPage; pageNum++ {
		page, err := b.deps.Ingestion.ListDocuments(ctx, principal, kbID, ingestion.DocumentFilter{}, cursor, 200)
		if err != nil {
			return 0, false, mapDomainError(err)
		}
		total += len(page.Items)
		if !page.HasMore || page.NextCursor == "" {
			return total, false, nil
		}
		cursor = page.NextCursor
	}
	return total, true, nil
}

func (b *inProcessMCPBackend) ListDocuments(ctx context.Context, kbID, cursor string, limit int) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	page, err := b.deps.Ingestion.ListDocuments(ctx, principal, kbID, ingestion.DocumentFilter{}, cursor, limit)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.DocumentPage(page), nil
}

func (b *inProcessMCPBackend) ListFolders(ctx context.Context, kbID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := b.deps.Ingestion.ListFolders(ctx, principal, kbID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.FolderList(rows), nil
}

func (b *inProcessMCPBackend) ListTags(ctx context.Context, kbID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := b.deps.Ingestion.ListTags(ctx, principal, kbID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.TagList(rows), nil
}

func (b *inProcessMCPBackend) GetDocument(ctx context.Context, docID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	detail, err := b.deps.Ingestion.Get(ctx, principal, docID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.DocumentView(detail), nil
}

func (b *inProcessMCPBackend) GetDocumentContent(ctx context.Context, docID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	preview, err := b.deps.Ingestion.Preview(ctx, principal, docID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.DocumentPreview(preview), nil
}

func (b *inProcessMCPBackend) GetDocumentStatus(ctx context.Context, docID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	status, err := b.deps.Ingestion.Status(ctx, principal, docID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.DocumentStatus(status), nil
}

func (b *inProcessMCPBackend) Search(ctx context.Context, req mcpserver.SearchParams) (any, error) {
	if b.deps.Authorization == nil || b.deps.Retrieval == nil {
		return nil, serviceUnavailableMCPError("retrieval")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	scope, err := b.scopeForQueryTarget(ctx, principal, authz.QueryTarget{
		KnowledgeBaseID:  req.KnowledgeBaseID,
		KnowledgeBaseIDs: req.KnowledgeBaseIDs,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	sessionOverride, err := mergeSearchSessionOverride(req.SessionOverride, req.TopK, req.ContextTokenLimit)
	if err != nil {
		return nil, mapDomainError(err)
	}
	maxPerKB := 0
	if req.MaxPerKnowledgeBase != nil {
		maxPerKB = *req.MaxPerKnowledgeBase
	}
	dedupeCrossKB := req.DedupeAcrossKnowledgeBases != nil && *req.DedupeAcrossKnowledgeBases
	evidence, err := b.deps.Retrieval.Retrieve(ctx, scope, retrieval.QueryInput{
		RequestID:                  newMCPRequestID(),
		Query:                      req.Query,
		KnowledgeBaseID:            req.KnowledgeBaseID,
		KnowledgeBaseIDs:           req.KnowledgeBaseIDs,
		MaxPerKnowledgeBase:        maxPerKB,
		DedupeAcrossKnowledgeBases: dedupeCrossKB,
		SessionOverride:            sessionOverride,
		TagIDs:                     req.TagIDs,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.EvidenceSet(evidence), nil
}

func (b *inProcessMCPBackend) Ask(ctx context.Context, req mcpserver.AskParams) (mcpserver.AskResult, error) {
	if b.deps.Conversation == nil {
		return mcpserver.AskResult{}, serviceUnavailableMCPError("conversation")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return mcpserver.AskResult{}, err
	}
	sessionID := req.SessionID
	if sessionID == "" {
		conv, err := b.deps.Conversation.CreateConversation(ctx, principal, views.CreateConversationInput(contract.ConversationCreateRequest{
			KnowledgeBaseID: req.KnowledgeBaseID,
			Title:           req.Title,
		}))
		if err != nil {
			return mcpserver.AskResult{}, mapDomainError(err)
		}
		sessionID = conv.ID
	}
	requestID := req.RequestID
	if requestID == "" {
		requestID = newMCPRequestID()
	}
	askIn := views.AskInput(sessionID, contract.MessageCreateRequest{
		Query:     req.Question,
		RequestID: requestID,
	}, requestID)

	if !b.deps.Conversation.AsyncEnabled() {
		ans, err := b.deps.Conversation.Ask(ctx, principal, askIn, func(conversation.Event) error { return nil })
		if err != nil {
			return mcpserver.AskResult{}, mapDomainError(err)
		}
		return mcpAskResultFromAnswer(sessionID, ans.RequestID, ans)
	}

	prepared, err := b.deps.Conversation.PrepareAnswer(ctx, principal, askIn)
	if err != nil {
		return mcpserver.AskResult{}, mapDomainError(err)
	}
	if prepared.Existing != nil {
		return mcpAskResultFromAnswer(sessionID, prepared.RequestID, *prepared.Existing)
	}
	return b.waitAsyncAnswer(ctx, principal, sessionID, prepared.RequestID, prepared.StartAfterSequence)
}

func mcpAskResultFromAnswer(sessionID, requestID string, ans conversation.AnswerResult) (mcpserver.AskResult, error) {
	if requestID == "" {
		requestID = ans.RequestID
	}
	result := mcpserver.AskResult{
		SessionID: sessionID,
		RequestID: requestID,
		Content:   ans.Content,
		Status:    ans.Status,
		Code:      ans.ErrorCode,
		Citations: views.Citations(ans.Citations),
	}
	if spec, isErr := classifyAnswerFailure(ans.Status, ans.ErrorCode); isErr {
		return result, &mcpserver.StatusError{
			Status:  spec.status,
			Code:    spec.code,
			Message: fmt.Sprintf("rag api %d %s: %s", spec.status, spec.code, spec.message),
		}
	}
	return result, nil
}

func mcpErrorEventStatusError(code string) *mcpserver.StatusError {
	switch code {
	case conversation.CodeTimeout:
		spec, _ := classifyAnswerFailure(conversation.AnswerTimedOut, code)
		return &mcpserver.StatusError{
			Status:  spec.status,
			Code:    spec.code,
			Message: fmt.Sprintf("rag api %d %s: %s", spec.status, spec.code, spec.message),
		}
	case conversation.CodeCancelled, conversation.CodeClientDisconnected, "request_cancelled":
		spec, _ := classifyAnswerFailure(conversation.AnswerCancelled, code)
		return &mcpserver.StatusError{
			Status:  spec.status,
			Code:    spec.code,
			Message: fmt.Sprintf("rag api %d %s: %s", spec.status, spec.code, spec.message),
		}
	case conversation.CodeForbidden:
		return &mcpserver.StatusError{
			Status:  http.StatusForbidden,
			Code:    apperror.CodeForbidden,
			Message: "rag api 403 forbidden: access denied",
		}
	case apperror.CodeDLPBlocked:
		return &mcpserver.StatusError{
			Status:  http.StatusUnprocessableEntity,
			Code:    apperror.CodeDLPBlocked,
			Message: "rag api 422 dlp_policy_blocked: content blocked by DLP policy",
		}
	case apperror.CodeRateLimited:
		return &mcpserver.StatusError{
			Status:  http.StatusTooManyRequests,
			Code:    apperror.CodeRateLimited,
			Message: "rag api 429 rate_limited: rate limit exceeded",
		}
	case apperror.CodeNotFound:
		return &mcpserver.StatusError{
			Status:  http.StatusNotFound,
			Code:    apperror.CodeNotFound,
			Message: "rag api 404 not_found: resource not found",
			Err:     mcpserver.ErrNotFound,
		}
	case apperror.CodeInvalidRequest:
		return &mcpserver.StatusError{
			Status:  http.StatusBadRequest,
			Code:    apperror.CodeInvalidRequest,
			Message: "rag api 400 invalid_request: invalid request",
		}
	default:
		spec, _ := classifyAnswerFailure(conversation.AnswerFailed, code)
		return &mcpserver.StatusError{
			Status:  spec.status,
			Code:    spec.code,
			Message: fmt.Sprintf("rag api %d %s: %s", spec.status, spec.code, spec.message),
		}
	}
}

func decodeEventCitations(raw any) []conversation.CitationView {
	if raw == nil {
		return nil
	}
	if typed, ok := raw.([]conversation.CitationView); ok {
		return typed
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out []conversation.CitationView
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil
	}
	return out
}

func (b *inProcessMCPBackend) waitAsyncAnswer(ctx context.Context, principal authz.Principal, sessionID, requestID string, startAfter int) (mcpserver.AskResult, error) {
	defer enterAnswerTail(b.deps.Metrics)()
	poll := time.Duration(b.cfg.Answer.PollIntervalMS) * time.Millisecond
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	timeout := time.Duration(b.cfg.MCP.RemoteToolTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	deadline := time.Now().Add(timeout)
	after := startAfter
	answer := conversation.AnswerResult{RequestID: requestID}

	for {
		if ctx.Err() != nil {
			res, _ := mcpAskResultFromAnswer(sessionID, requestID, answer)
			return res, mapDomainError(ctx.Err())
		}
		events, err := b.deps.Conversation.ReplayEvents(ctx, principal, requestID, after)
		if err != nil {
			res, _ := mcpAskResultFromAnswer(sessionID, requestID, answer)
			return res, mapDomainError(err)
		}
		for _, event := range events {
			if event.Sequence > after {
				after = event.Sequence
			}
			switch event.Type {
			case conversation.EventAnswer:
				if content, ok := event.Data["content"].(string); ok {
					answer.Content = content
				}
				if citations, ok := event.Data["citations"]; ok && citations != nil {
					answer.Citations = decodeEventCitations(citations)
				}
				if status, ok := event.Data["status"].(string); ok {
					answer.Status = status
				}
			case conversation.EventComplete:
				if status, ok := event.Data["status"].(string); ok {
					answer.Status = status
				}
				if code, ok := event.Data["code"].(string); ok {
					answer.ErrorCode = code
				}
				return mcpAskResultFromAnswer(sessionID, requestID, answer)
			case conversation.EventError:
				code, _ := event.Data["code"].(string)
				if code == tailTimeoutCode {
					continue
				}
				answer.ErrorCode = code
				res := mcpserver.AskResult{
					SessionID: sessionID,
					RequestID: requestID,
					Content:   answer.Content,
					Status:    answer.Status,
					Code:      code,
					Citations: views.Citations(answer.Citations),
				}
				return res, mcpErrorEventStatusError(code)
			}
		}
		if !time.Now().Before(deadline) {
			res, _ := mcpAskResultFromAnswer(sessionID, requestID, answer)
			return res, &mcpserver.StatusError{
				Status:  http.StatusGatewayTimeout,
				Code:    apperror.CodeTimeout,
				Message: "timed out waiting for answer completion (request " + requestID + ")",
				Err:     context.DeadlineExceeded,
			}
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			res, _ := mcpAskResultFromAnswer(sessionID, requestID, answer)
			return res, mapDomainError(ctx.Err())
		case <-timer.C:
		}
	}
}

func (b *inProcessMCPBackend) GetCitation(ctx context.Context, chunkID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	chunk, err := b.deps.Ingestion.ChunkDetailRevision(ctx, principal, chunkID, 0)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.Chunk(chunk), nil
}

func (b *inProcessMCPBackend) ListTables(ctx context.Context, kbID string) ([]map[string]any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := b.deps.Ingestion.ListTableAssets(ctx, principal, kbID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	wire := views.TableAssets(rows)
	encoded, err := json.Marshal(wire)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *inProcessMCPBackend) QueryTable(ctx context.Context, kbID, question, assetID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	result, err := b.deps.Ingestion.AskTableSQL(ctx, principal, kbID, ingestion.TableAskSQLInput{
		Question: question,
		AssetID:  assetID,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.TableAskSQLResult(result), nil
}

func (b *inProcessMCPBackend) UploadDocument(ctx context.Context, req mcpserver.UploadDocumentParams) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	result, err := b.deps.Ingestion.Upload(ctx, principal, ingestion.UploadInput{
		KnowledgeBaseID: req.KnowledgeBaseID,
		DocumentID:      req.DocumentID,
		FolderID:        req.FolderID,
		Filename:        req.Filename,
		MimeType:        req.MimeType,
		Content:         req.Content,
		IdempotencyKey:  req.IdempotencyKey,
		RequestID:       principal.RequestID,
		TraceID:         b.traceID(ctx),
		ActorID:         principal.SubjectID,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.UploadResult(result), nil
}

func (b *inProcessMCPBackend) CreateFolder(ctx context.Context, kbID, name, parentID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	row, err := b.deps.Ingestion.CreateFolder(ctx, principal, kbID, name, parentID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.Folder(row), nil
}

func (b *inProcessMCPBackend) MoveDocuments(ctx context.Context, kbID string, documentIDs []string, folderID string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	results, err := b.deps.Ingestion.BatchDocuments(ctx, principal, kbID, ingestion.BatchInput{
		Action:      ingestion.BatchMove,
		DocumentIDs: documentIDs,
		FolderID:    folderID,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.BatchResults(results), nil
}

func (b *inProcessMCPBackend) CreateTag(ctx context.Context, kbID, name string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	row, err := b.deps.Ingestion.CreateTag(ctx, principal, kbID, name)
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.Tag(row), nil
}

func (b *inProcessMCPBackend) TagDocuments(ctx context.Context, kbID string, documentIDs, tagIDs []string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	results, err := b.deps.Ingestion.BatchDocuments(ctx, principal, kbID, ingestion.BatchInput{
		Action:      ingestion.BatchTag,
		DocumentIDs: documentIDs,
		TagIDs:      tagIDs,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.BatchResults(results), nil
}

func (b *inProcessMCPBackend) UntagDocuments(ctx context.Context, kbID string, documentIDs, tagIDs []string) (any, error) {
	if b.deps.Ingestion == nil {
		return nil, serviceUnavailableMCPError("ingestion")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	results, err := b.deps.Ingestion.BatchDocuments(ctx, principal, kbID, ingestion.BatchInput{
		Action:      ingestion.BatchUntag,
		DocumentIDs: documentIDs,
		TagIDs:      tagIDs,
	})
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.BatchResults(results), nil
}

func (b *inProcessMCPBackend) SetFolderACL(ctx context.Context, req mcpserver.SetFolderACLParams) (any, error) {
	if b.deps.KnowledgeBase == nil {
		return nil, serviceUnavailableMCPError("knowledge_base")
	}
	ctx, principal, err := b.liveContext(ctx)
	if err != nil {
		return nil, err
	}
	if req.Remove {
		if err := b.deps.KnowledgeBase.DeleteFolderACL(ctx, principal, req.FolderID, req.UserID); err != nil {
			return nil, mapDomainError(err)
		}
		return map[string]any{"folderId": req.FolderID, "userId": req.UserID, "removed": true}, nil
	}
	entry, err := b.deps.KnowledgeBase.SetFolderACL(ctx, principal, req.FolderID, views.SetFolderACLInput(contract.FolderACLUpsertRequest{
		UserID: req.UserID,
		Role:   req.Role,
	}))
	if err != nil {
		return nil, mapDomainError(err)
	}
	return views.FolderACLEntry(entry), nil
}

func mapDomainError(err error) error {
	if err == nil {
		return nil
	}
	spec := classifyDomainError(err)
	if !spec.matched {
		// Never expose raw internal/database error strings to remote MCP clients.
		return &mcpserver.StatusError{
			Status:  http.StatusInternalServerError,
			Code:    apperror.CodeInternal,
			Message: "rag api 500 internal_error",
			Err:     err,
		}
	}
	detail := spec.message
	if detail == "" {
		detail = err.Error()
	}
	cause := err
	if spec.code == apperror.CodeNotFound {
		cause = mcpserver.ErrNotFound
	}
	return &mcpserver.StatusError{
		Status:  spec.status,
		Code:    spec.code,
		Message: fmt.Sprintf("rag api %d %s: %s", spec.status, spec.code, detail),
		Err:     cause,
	}
}

func serviceUnavailableMCPError(service string) error {
	return &mcpserver.StatusError{
		Status:  http.StatusServiceUnavailable,
		Code:    "service_unavailable",
		Message: "rag api 503 service_unavailable: " + service + " service is unavailable",
	}
}
