// Package mcpserver owns the shared Model Context Protocol surface (tools,
// resources, prompts, allowlist/write-gate middleware, and invocation hooks)
// used by both the standalone stdio binary (cmd/mcp) and the hosted remote
// Streamable HTTP / SSE endpoints in internal/httpapi.
//
// It intentionally depends on zero database, ORM, or web-framework packages so
// cmd/mcp stays a tiny, standalone binary while sharing one single source of
// truth for schemas, validation, and security gates.
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/buildinfo"
	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ErrNotFound signals that a requested resource does not exist or is invisible
// to the caller so resource handlers can emit MCP ResourceNotFoundError.
var ErrNotFound = errors.New("not found")

// StatusError carries an HTTP-equivalent status code and machine error code so
// remote telemetry records accurate status/outcome labels without parsing text.
type StatusError struct {
	Status  int
	Code    string
	Message string
	Err     error
}

func (e *StatusError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("mcp error %d %s", e.Status, e.Code)
}

func (e *StatusError) Unwrap() error { return e.Err }

// IdentityInfo describes the caller's live authorization and deployment policy
// posture for MCP filtering and default knowledge-base resolution.
type IdentityInfo struct {
	Available           bool
	CredentialType      string
	Capabilities        []string
	AllowedMCPTools     []string
	ScopeKBIDs          []string
	DefaultKBID         string
	WriteToolsEnabled   bool
	WriteMaxUploadBytes int64
}

// KnowledgeBaseSummary is the lightweight projection needed by resources/list
// and fallback KB resolution.
type KnowledgeBaseSummary struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// SearchParams drives both single-KB search and multi-KB federated search.
type SearchParams struct {
	Query                      string
	KnowledgeBaseID            string
	KnowledgeBaseIDs           []string
	SessionOverride            string
	TagIDs                     []string
	TopK                       *int
	ContextTokenLimit          *int
	MaxPerKnowledgeBase        *int
	DedupeAcrossKnowledgeBases *bool
}

// AskParams invokes grounded Q&A against one knowledge base or existing session.
type AskParams struct {
	KnowledgeBaseID string
	Question        string
	SessionID       string
	Title           string
	RequestID       string
}

// AskResult is the terminal response of an ask call.
type AskResult struct {
	SessionID string
	RequestID string
	Content   string
	Status    string
	Code      string
	Citations any
}

// UploadDocumentParams creates or replaces one inline text/markdown/csv/html
// document through the normal ingestion pipeline.
type UploadDocumentParams struct {
	KnowledgeBaseID string
	Filename        string
	MimeType        string
	Content         []byte
	FolderID        string
	DocumentID      string
	IdempotencyKey  string
}

// SetFolderACLParams sets or removes one user's folder-level ACL entry.
type SetFolderACLParams struct {
	FolderID string
	UserID   string
	Role     string
	Remove   bool
}

// Backend executes authorized operations on behalf of the MCP protocol layer.
// Both cmd/mcp (HTTP client) and internal/httpapi (in-process services)
// implement this interface without opening any second authorization path.
type Backend interface {
	LoadIdentity(ctx context.Context) (IdentityInfo, error)
	ListKnowledgeBases(ctx context.Context) (any, []KnowledgeBaseSummary, error)
	GetKnowledgeBase(ctx context.Context, kbID string) (any, error)
	CountKnowledgeBaseDocuments(ctx context.Context, kbID string) (count int, truncated bool, err error)
	ListDocuments(ctx context.Context, kbID, cursor string, limit int) (any, error)
	ListFolders(ctx context.Context, kbID string) (any, error)
	ListTags(ctx context.Context, kbID string) (any, error)
	GetDocument(ctx context.Context, docID string) (any, error)
	GetDocumentContent(ctx context.Context, docID string) (any, error)
	GetDocumentStatus(ctx context.Context, docID string) (any, error)
	Search(ctx context.Context, req SearchParams) (any, error)
	Ask(ctx context.Context, req AskParams) (AskResult, error)
	GetCitation(ctx context.Context, chunkID string) (any, error)
	ListTables(ctx context.Context, kbID string) ([]map[string]any, error)
	QueryTable(ctx context.Context, kbID, question, assetID string) (any, error)

	UploadDocument(ctx context.Context, req UploadDocumentParams) (any, error)
	CreateFolder(ctx context.Context, kbID, name, parentID string) (any, error)
	MoveDocuments(ctx context.Context, kbID string, documentIDs []string, folderID string) (any, error)
	CreateTag(ctx context.Context, kbID, name string) (any, error)
	TagDocuments(ctx context.Context, kbID string, documentIDs, tagIDs []string) (any, error)
	UntagDocuments(ctx context.Context, kbID string, documentIDs, tagIDs []string) (any, error)
	SetFolderACL(ctx context.Context, req SetFolderACLParams) (any, error)
}

// InvocationEvent captures one completed remote MCP call for metrics and ops
// telemetry recording.
type InvocationEvent struct {
	ToolName   string
	ClientName string
	StatusCode int
	ErrorCode  string
	Duration   time.Duration
}

// Hooks lets the hosted remote server enforce per-call rate limits, write
// denial audits, and invocation telemetry without coupling mcpserver to ops or
// database packages. Stdio callers leave Hooks empty.
type Hooks struct {
	BeforeCall   func(ctx context.Context, toolName, clientName string) (context.Context, error)
	OnDenied     func(ctx context.Context, toolName string)
	OnInvocation func(ctx context.Context, event InvocationEvent)
}

type toolCtxKey struct{}
type clientCtxKey struct{}
type outcomeCtxKey struct{}
type requestHeaderCtxKey struct{}
type callIdentityCtxKey struct{}

func withCachedIdentity(ctx context.Context, info IdentityInfo) context.Context {
	return context.WithValue(ctx, callIdentityCtxKey{}, info)
}

func cachedIdentityFromContext(ctx context.Context) (IdentityInfo, bool) {
	if ctx == nil {
		return IdentityInfo{}, false
	}
	info, ok := ctx.Value(callIdentityCtxKey{}).(IdentityInfo)
	return info, ok
}

// RequestHeadersFromContext returns the per-request HTTP headers forwarded by
// the MCP transport (Streamable HTTP or SSE) for the active JSON-RPC call.
func RequestHeadersFromContext(ctx context.Context) http.Header {
	if ctx == nil {
		return nil
	}
	headers, _ := ctx.Value(requestHeaderCtxKey{}).(http.Header)
	return headers
}

type callOutcome struct {
	statusCode int
	errorCode  string
	recorded   bool
}

func WithTool(ctx context.Context, tool string) context.Context {
	return context.WithValue(ctx, toolCtxKey{}, strings.TrimSpace(tool))
}

func WithTelemetry(ctx context.Context, tool string, clientInfo *mcp.Implementation) context.Context {
	ctx = WithTool(ctx, tool)
	if client := FormatClientInfo(clientInfo); client != "" {
		ctx = context.WithValue(ctx, clientCtxKey{}, client)
	}
	return ctx
}

func ToolFromContext(ctx context.Context) string {
	value, _ := ctx.Value(toolCtxKey{}).(string)
	return value
}

func ClientFromContext(ctx context.Context) string {
	value, _ := ctx.Value(clientCtxKey{}).(string)
	return value
}

func FormatClientInfo(impl *mcp.Implementation) string {
	if impl == nil {
		return ""
	}
	name := strings.TrimSpace(impl.Name)
	version := strings.TrimSpace(impl.Version)
	if name == "" {
		return ""
	}
	if version != "" {
		return name + "/" + version
	}
	return name
}

func recordCallError(ctx context.Context, err error) {
	if err == nil {
		return
	}
	tracker, _ := ctx.Value(outcomeCtxKey{}).(*callOutcome)
	if tracker == nil {
		return
	}
	tracker.recorded = true
	var statusErr *StatusError
	if errors.As(err, &statusErr) && statusErr.Status > 0 {
		tracker.statusCode = statusErr.Status
		tracker.errorCode = statusErr.Code
		return
	}
	if errors.Is(err, ErrNotFound) {
		tracker.statusCode = 404
		tracker.errorCode = "not_found"
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		tracker.statusCode = 504
		tracker.errorCode = "timeout"
		return
	}
	tracker.statusCode = 400
	tracker.errorCode = "invalid_argument"
}

// New constructs an MCP server wired to backend, prompt registry, and optional
// lifecycle hooks.
func New(backend Backend, registry *prompts.Registry, hooks Hooks) *mcp.Server {
	server := mcp.NewServer(
		&mcp.Implementation{Name: "rag-platform", Version: buildinfo.Version},
		&mcp.ServerOptions{
			Capabilities: &mcp.ServerCapabilities{
				Tools:     &mcp.ToolCapabilities{ListChanged: false},
				Resources: &mcp.ResourceCapabilities{},
				Prompts:   &mcp.PromptCapabilities{},
			},
		},
	)
	registerTools(server, backend)
	registerResources(server, backend)
	registerPrompts(server, backend, registry)
	registerPolicyAndTelemetryMiddleware(server, backend, hooks)
	return server
}

func registerPolicyAndTelemetryMiddleware(server *mcp.Server, backend Backend, hooks Hooks) {
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if req != nil {
				if extra := req.GetExtra(); extra != nil && extra.Header != nil {
					ctx = context.WithValue(ctx, requestHeaderCtxKey{}, extra.Header)
				}
			}
			clientInfo := sessionClientInfo(req)
			clientName := FormatClientInfo(clientInfo)

			switch method {
			case "tools/list":
				res, err := next(ctx, method, req)
				if err != nil {
					return nil, err
				}
				listRes, ok := res.(*mcp.ListToolsResult)
				if !ok {
					return res, nil
				}
				identity, err := backend.LoadIdentity(ctx)
				if err != nil {
					return nil, err
				}
				filtered := make([]*mcp.Tool, 0, len(listRes.Tools))
				for _, tool := range listRes.Tools {
					if mcptools.IsWriteTool(tool.Name) {
						if identity.Available && mcptools.AllowsWriteTool(identity.AllowedMCPTools, identity.Capabilities, identity.CredentialType, identity.WriteToolsEnabled, tool.Name) {
							filtered = append(filtered, tool)
						}
						continue
					}
					if !identity.Available || mcptools.AllowsTool(identity.AllowedMCPTools, tool.Name) {
						filtered = append(filtered, tool)
					}
				}
				listRes.Tools = filtered
				return listRes, nil

			case "tools/call":
				callReq, ok := req.(*mcp.CallToolRequest)
				toolName := ""
				if ok && callReq.Params != nil {
					toolName = strings.TrimSpace(callReq.Params.Name)
				}
				return runObservedCall(ctx, toolName, clientName, hooks, func(callCtx context.Context) (mcp.Result, error) {
					if toolName != "" {
						identity, err := backend.LoadIdentity(callCtx)
						if err != nil {
							recordCallError(callCtx, err)
							return toolErrorResult(err.Error()), nil
						}
						callCtx = withCachedIdentity(callCtx, identity)
						if mcptools.IsWriteTool(toolName) {
							if !identity.Available || !mcptools.AllowsWriteTool(identity.AllowedMCPTools, identity.Capabilities, identity.CredentialType, identity.WriteToolsEnabled, toolName) {
								if hooks.OnDenied != nil {
									hooks.OnDenied(callCtx, toolName)
								}
								deniedErr := &StatusError{
									Status:  403,
									Code:    "forbidden",
									Message: writeToolDeniedMessage(toolName, identity),
								}
								recordCallError(callCtx, deniedErr)
								return toolErrorResult(deniedErr.Message), nil
							}
						} else if identity.Available && !mcptools.AllowsTool(identity.AllowedMCPTools, toolName) {
							if hooks.OnDenied != nil {
								hooks.OnDenied(callCtx, toolName)
							}
							deniedErr := &StatusError{
								Status:  403,
								Code:    "forbidden",
								Message: fmt.Sprintf("rag api 403 forbidden: mcp tool %q is not allowed by this API key", toolName),
							}
							recordCallError(callCtx, deniedErr)
							return toolErrorResult(deniedErr.Message), nil
						}
					}
					res, err := next(callCtx, method, req)
					if err != nil {
						recordCallError(callCtx, err)
						return nil, err
					}
					if callRes, ok := res.(*mcp.CallToolResult); ok && callRes != nil && callRes.IsError {
						tracker, _ := callCtx.Value(outcomeCtxKey{}).(*callOutcome)
						if tracker != nil && !tracker.recorded {
							tracker.statusCode = 400
							tracker.errorCode = "tool_error"
							tracker.recorded = true
						}
					}
					return res, nil
				})

			case "resources/list":
				return runObservedCall(ctx, mcptools.TelemetryResourcesList, clientName, hooks, func(callCtx context.Context) (mcp.Result, error) {
					res, err := next(callCtx, method, req)
					if err != nil {
						recordCallError(callCtx, err)
					}
					return res, err
				})

			case "resources/read":
				toolLabel := mcptools.TelemetryResourceDocument
				rawURI := ""
				if readReq, ok := req.(*mcp.ReadResourceRequest); ok && readReq.Params != nil {
					rawURI = readReq.Params.URI
					toolLabel = resourceTelemetryLabel(rawURI)
				}
				return runObservedCall(ctx, toolLabel, clientName, hooks, func(callCtx context.Context) (mcp.Result, error) {
					identity, err := backend.LoadIdentity(callCtx)
					if err != nil {
						recordCallError(callCtx, err)
						return nil, err
					}
					callCtx = withCachedIdentity(callCtx, identity)
					if identity.Available && len(identity.AllowedMCPTools) > 0 {
						requiredTool := requiredToolForResourceURI(rawURI)
						if requiredTool == "" || !mcptools.AllowsTool(identity.AllowedMCPTools, requiredTool) {
							deniedTarget := requiredTool
							if deniedTarget == "" {
								deniedTarget = toolLabel
							}
							if hooks.OnDenied != nil {
								hooks.OnDenied(callCtx, deniedTarget)
							}
							deniedMsg := fmt.Sprintf("rag api 403 forbidden: mcp tool %q is not allowed by this API key", requiredTool)
							if requiredTool == "" {
								deniedMsg = fmt.Sprintf("rag api 403 forbidden: resource %q is not allowed by this API key", rawURI)
							}
							deniedErr := &StatusError{
								Status:  403,
								Code:    "forbidden",
								Message: deniedMsg,
							}
							recordCallError(callCtx, deniedErr)
							return nil, deniedErr
						}
					}
					res, err := next(callCtx, method, req)
					if err != nil {
						recordCallError(callCtx, err)
					}
					return res, err
				})

			case "prompts/get":
				toolLabel := mcptools.TelemetryPromptGroundedAnswer
				if promptReq, ok := req.(*mcp.GetPromptRequest); ok && promptReq.Params != nil {
					if strings.TrimSpace(promptReq.Params.Name) == "evidence_review" {
						toolLabel = mcptools.TelemetryPromptEvidenceReview
					}
				}
				return runObservedCall(ctx, toolLabel, clientName, hooks, func(callCtx context.Context) (mcp.Result, error) {
					res, err := next(callCtx, method, req)
					if err != nil {
						recordCallError(callCtx, err)
					}
					return res, err
				})
			}

			return next(ctx, method, req)
		}
	})
}

func runObservedCall(ctx context.Context, toolName, clientName string, hooks Hooks, fn func(context.Context) (mcp.Result, error)) (mcp.Result, error) {
	started := time.Now()
	tracker := &callOutcome{statusCode: 200}
	callCtx := context.WithValue(ctx, outcomeCtxKey{}, tracker)
	if toolName != "" {
		callCtx = WithTool(callCtx, toolName)
	}
	if clientName != "" {
		callCtx = context.WithValue(callCtx, clientCtxKey{}, clientName)
	}
	defer func() {
		if hooks.OnInvocation != nil && toolName != "" {
			hooks.OnInvocation(callCtx, InvocationEvent{
				ToolName:   toolName,
				ClientName: clientName,
				StatusCode: tracker.statusCode,
				ErrorCode:  tracker.errorCode,
				Duration:   time.Since(started),
			})
		}
	}()
	if hooks.BeforeCall != nil && toolName != "" {
		nextCtx, err := hooks.BeforeCall(callCtx, toolName, clientName)
		if err != nil {
			recordCallError(callCtx, err)
			return nil, err
		}
		if nextCtx != nil {
			callCtx = nextCtx
		}
	}
	return fn(callCtx)
}

func writeToolDeniedMessage(toolName string, identity IdentityInfo) string {
	if !identity.WriteToolsEnabled {
		return fmt.Sprintf("rag api 403 forbidden: mcp write tool %q is disabled (set MCP_WRITE_TOOLS_ENABLED=true to enable)", toolName)
	}
	if identity.CredentialType == "api_key" && !hasCapability(identity.Capabilities, mcptools.CapabilityWrite) {
		return fmt.Sprintf("rag api 403 forbidden: mcp write tool %q requires capability %q", toolName, mcptools.CapabilityWrite)
	}
	requiredBiz := mcptools.RequiredCapability(toolName)
	if !hasCapability(identity.Capabilities, requiredBiz) {
		return fmt.Sprintf("rag api 403 forbidden: mcp write tool %q requires capability %q", toolName, requiredBiz)
	}
	return fmt.Sprintf("rag api 403 forbidden: mcp tool %q is not allowed by this API key", toolName)
}

func hasCapability(capabilities []string, target string) bool {
	for _, item := range capabilities {
		if strings.TrimSpace(item) == target {
			return true
		}
	}
	return false
}

func toolErrorResult(message string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: message}},
	}
}

func sessionClientInfo(req mcp.Request) *mcp.Implementation {
	if req == nil {
		return nil
	}
	if ss, ok := req.GetSession().(*mcp.ServerSession); ok && ss != nil {
		if init := ss.InitializeParams(); init != nil {
			return init.ClientInfo
		}
	}
	return nil
}

func resourceTelemetryLabel(rawURI string) string {
	if _, ok := ParseKBResourceURI(rawURI); ok {
		return mcptools.TelemetryResourceKnowledgeBase
	}
	if _, _, ok := ParseDocMetaResourceURI(rawURI); ok {
		return mcptools.TelemetryResourceDocument
	}
	if _, ok := ParseDocContentResourceURI(rawURI); ok {
		return mcptools.TelemetryResourceContent
	}
	return mcptools.TelemetryResourceDocument
}

// CleanPathSegment rejects path traversal, delimiters, and control characters.
func CleanPathSegment(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return "", false
	}
	if strings.ContainsAny(trimmed, `/\?#`) {
		return "", false
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	return trimmed, true
}

func resolveKnowledgeBaseID(ctx context.Context, backend Backend, explicit string) (string, error) {
	if id := strings.TrimSpace(explicit); id != "" {
		clean, ok := CleanPathSegment(id)
		if !ok {
			return "", fmt.Errorf("invalid knowledgeBaseId %q", explicit)
		}
		return clean, nil
	}
	identity, ok := cachedIdentityFromContext(ctx)
	if !ok {
		var err error
		identity, err = backend.LoadIdentity(ctx)
		if err != nil {
			return "", err
		}
	}
	if identity.DefaultKBID != "" {
		clean, ok := CleanPathSegment(identity.DefaultKBID)
		if !ok {
			return "", fmt.Errorf("invalid RAG_DEFAULT_KNOWLEDGE_BASE_ID %q", identity.DefaultKBID)
		}
		return clean, nil
	}
	if identity.Available {
		switch len(identity.ScopeKBIDs) {
		case 0:
			return "", fmt.Errorf("no accessible knowledge bases found for this credential")
		case 1:
			clean, ok := CleanPathSegment(identity.ScopeKBIDs[0])
			if !ok {
				return "", fmt.Errorf("api returned invalid knowledge base id %q", identity.ScopeKBIDs[0])
			}
			return clean, nil
		default:
			return "", fmt.Errorf("knowledgeBaseId is required when credential accesses multiple knowledge bases (%d available); pass knowledgeBaseId or configure RAG_DEFAULT_KNOWLEDGE_BASE_ID", len(identity.ScopeKBIDs))
		}
	}
	_, summaries, err := backend.ListKnowledgeBases(WithTool(ctx, ""))
	if err != nil {
		return "", err
	}
	switch len(summaries) {
	case 0:
		return "", fmt.Errorf("no accessible knowledge bases found for this credential")
	case 1:
		clean, ok := CleanPathSegment(summaries[0].ID)
		if !ok {
			return "", fmt.Errorf("api returned invalid knowledge base id %q", summaries[0].ID)
		}
		return clean, nil
	default:
		return "", fmt.Errorf("knowledgeBaseId is required when credential accesses multiple knowledge bases (%d available); pass knowledgeBaseId or configure RAG_DEFAULT_KNOWLEDGE_BASE_ID", len(summaries))
	}
}
