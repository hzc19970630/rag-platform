package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hzc19970630/rag-platform/internal/agenttools/builtin"
	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
)

const (
	minSearchTopK              = 1
	maxSearchTopK              = 50
	minSearchContextTokenLimit = 500
	maxSearchContextTokenLimit = 8000
)

type listKnowledgeBasesInput struct{}

type listDocumentsInput struct {
	KnowledgeBaseID string `json:"knowledgeBaseId,omitempty" jsonschema:"the knowledge base whose documents should be listed; may be omitted for single-knowledge-base keys or when RAG_DEFAULT_KNOWLEDGE_BASE_ID is set"`
	Cursor          string `json:"cursor,omitempty" jsonschema:"opaque cursor returned by a previous list_documents call"`
	Limit           int    `json:"limit,omitempty" jsonschema:"page size; the server validates the range (default 20)"`
}

type documentInput struct {
	DocumentID string `json:"documentId" jsonschema:"the document id returned by list_documents or search"`
}

type searchInput struct {
	Query             string `json:"query" jsonschema:"the question or keywords to search for"`
	KnowledgeBaseID   string `json:"knowledgeBaseId,omitempty" jsonschema:"the knowledge base to search; may be omitted for single-knowledge-base keys or when RAG_DEFAULT_KNOWLEDGE_BASE_ID is set"`
	SessionOverride   string `json:"sessionOverride,omitempty" jsonschema:"optional JSON retrieval parameter override"`
	TopK              *int   `json:"topK,omitempty" jsonschema:"optional number of final evidence chunks (1-50)"`
	ContextTokenLimit *int   `json:"contextTokenLimit,omitempty" jsonschema:"optional assembled context token budget (500-8000)"`
}

type askInput struct {
	KnowledgeBaseID string `json:"knowledgeBaseId,omitempty" jsonschema:"the knowledge base used to create a session when sessionId is absent; may be omitted for single-knowledge-base keys"`
	Question        string `json:"question" jsonschema:"the question to answer from the knowledge base"`
	SessionID       string `json:"sessionId,omitempty" jsonschema:"reuse an existing conversation instead of creating one"`
	Title           string `json:"title,omitempty" jsonschema:"optional title when a new session is created"`
	RequestID       string `json:"requestId,omitempty" jsonschema:"optional idempotency/request id"`
}

type documentStatusInput struct {
	DocumentID string `json:"documentId" jsonschema:"the document whose processing status is requested"`
}

type citationInput struct {
	ChunkID string `json:"chunkId" jsonschema:"the chunk id returned in a search result or citation"`
}

type tableListInput struct {
	KnowledgeBaseID string `json:"knowledgeBaseId,omitempty" jsonschema:"the knowledge base whose table assets should be listed; may be omitted for single-knowledge-base keys"`
}

type tableSchemaInput struct {
	KnowledgeBaseID string `json:"knowledgeBaseId,omitempty" jsonschema:"the knowledge base that owns the table asset; may be omitted for single-knowledge-base keys"`
	AssetID         string `json:"assetId" jsonschema:"asset:// handle or asset id returned by list_tables"`
}

type tableQueryInput struct {
	KnowledgeBaseID string `json:"knowledgeBaseId,omitempty" jsonschema:"the knowledge base that owns the table asset; may be omitted for single-knowledge-base keys"`
	Question        string `json:"question" jsonschema:"the table question to answer"`
	AssetID         string `json:"assetId,omitempty" jsonschema:"optional asset:// handle; omit when the question names the sheet"`
}

func registerTools(server *mcp.Server, api *apiClient) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.ListKnowledgeBases,
		Description: "List knowledge bases visible to the configured API key.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ listKnowledgeBasesInput) (*mcp.CallToolResult, any, error) {
		ctx = withMCPTelemetry(ctx, mcptools.ListKnowledgeBases, req.ClientInfo())
		var output any
		if err := api.doJSON(ctx, http.MethodGet, "/knowledge-bases", nil, &output); err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{"knowledgeBases": output}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.ListDocuments,
		Description: "List documents in one knowledge base with their processing status and current version. Read-only and cursor-paginated.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in listDocumentsInput) (*mcp.CallToolResult, any, error) {
		ctx = withMCPTelemetry(ctx, mcptools.ListDocuments, req.ClientInfo())
		kbID, err := api.resolveKnowledgeBaseID(ctx, in.KnowledgeBaseID)
		if err != nil {
			return nil, nil, err
		}
		if in.Limit < 0 {
			return nil, nil, fmt.Errorf("limit must be non-negative")
		}
		query := url.Values{}
		if cursor := strings.TrimSpace(in.Cursor); cursor != "" {
			query.Set("cursor", cursor)
		}
		if in.Limit > 0 {
			query.Set("limit", strconv.Itoa(in.Limit))
		}
		path := "/knowledge-bases/" + url.PathEscape(kbID) + "/documents"
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
		var page any
		if err := api.doJSON(ctx, http.MethodGet, path, nil, &page); err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{"documentPage": page}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.GetDocument,
		Description: "Read one document's metadata, current version and pipeline stages.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in documentInput) (*mcp.CallToolResult, any, error) {
		ctx = withMCPTelemetry(ctx, mcptools.GetDocument, req.ClientInfo())
		docID, ok := cleanPathSegment(in.DocumentID)
		if !ok {
			if strings.TrimSpace(in.DocumentID) == "" {
				return nil, nil, fmt.Errorf("documentId is required")
			}
			return nil, nil, fmt.Errorf("invalid documentId %q", in.DocumentID)
		}
		var document any
		path := "/documents/" + url.PathEscape(docID)
		if err := api.doJSON(ctx, http.MethodGet, path, nil, &document); err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{"document": document}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.GetDocumentContent,
		Description: "Read the parsed content preview (normalized blocks) for one document. Only available after the current version reaches EVIDENCE_READY.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in documentInput) (*mcp.CallToolResult, any, error) {
		ctx = withMCPTelemetry(ctx, mcptools.GetDocumentContent, req.ClientInfo())
		docID, ok := cleanPathSegment(in.DocumentID)
		if !ok {
			if strings.TrimSpace(in.DocumentID) == "" {
				return nil, nil, fmt.Errorf("documentId is required")
			}
			return nil, nil, fmt.Errorf("invalid documentId %q", in.DocumentID)
		}
		var content any
		path := "/documents/" + url.PathEscape(docID) + "/content"
		if err := api.doJSON(ctx, http.MethodGet, path, nil, &content); err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{"content": content}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.Search,
		Description: "Retrieve authorized evidence chunks from one knowledge base. Returns chunk ids, document ids, quotes and source locations.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in searchInput) (*mcp.CallToolResult, any, error) {
		ctx = withMCPTelemetry(ctx, mcptools.Search, req.ClientInfo())
		if strings.TrimSpace(in.Query) == "" {
			return nil, nil, fmt.Errorf("query is required")
		}
		if err := validateSearchBounds(in.TopK, in.ContextTokenLimit); err != nil {
			return nil, nil, err
		}
		kbID, err := api.resolveKnowledgeBaseID(ctx, in.KnowledgeBaseID)
		if err != nil {
			return nil, nil, err
		}
		var evidence any
		request := map[string]any{"query": in.Query, "knowledgeBaseId": kbID}
		if override := strings.TrimSpace(in.SessionOverride); override != "" {
			request["sessionOverride"] = override
		}
		if in.TopK != nil {
			request["topK"] = *in.TopK
		}
		if in.ContextTokenLimit != nil {
			request["contextTokenLimit"] = *in.ContextTokenLimit
		}
		if err := api.doJSON(ctx, http.MethodPost, "/search", request, &evidence); err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{"evidence": evidence}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.Ask,
		Description: "Ask a question against a knowledge base and return the final answer with validated citations. Creates a session when sessionId is absent.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in askInput) (*mcp.CallToolResult, any, error) {
		ctx = withMCPTelemetry(ctx, mcptools.Ask, req.ClientInfo())
		if strings.TrimSpace(in.Question) == "" {
			return nil, nil, fmt.Errorf("question is required")
		}
		result, err := api.ask(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		citations := result.Citations
		if citations == nil {
			citations = []any{}
		}
		return nil, map[string]any{
			"sessionId": result.SessionID,
			"requestId": result.RequestID,
			"content":   result.Content,
			"status":    result.Status,
			"citations": citations,
		}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.GetDocumentStatus,
		Description: "Read a document's processing status, current version and pipeline stages.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in documentStatusInput) (*mcp.CallToolResult, any, error) {
		ctx = withMCPTelemetry(ctx, mcptools.GetDocumentStatus, req.ClientInfo())
		docID, ok := cleanPathSegment(in.DocumentID)
		if !ok {
			if strings.TrimSpace(in.DocumentID) == "" {
				return nil, nil, fmt.Errorf("documentId is required")
			}
			return nil, nil, fmt.Errorf("invalid documentId %q", in.DocumentID)
		}
		var status any
		path := "/documents/" + url.PathEscape(docID) + "/status"
		if err := api.doJSON(ctx, http.MethodGet, path, nil, &status); err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{"documentStatus": status}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.GetCitation,
		Description: "Read the source chunk behind a search result or answer citation. The server re-checks document authorization.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in citationInput) (*mcp.CallToolResult, any, error) {
		ctx = withMCPTelemetry(ctx, mcptools.GetCitation, req.ClientInfo())
		chunkID, ok := cleanPathSegment(in.ChunkID)
		if !ok {
			if strings.TrimSpace(in.ChunkID) == "" {
				return nil, nil, fmt.Errorf("chunkId is required")
			}
			return nil, nil, fmt.Errorf("invalid chunkId %q", in.ChunkID)
		}
		var chunk any
		path := "/chunks/" + url.PathEscape(chunkID)
		if err := api.doJSON(ctx, http.MethodGet, path, nil, &chunk); err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{"chunk": chunk}, nil
	})

	registerTableTools(server, api)
}

func validateSearchBounds(topK, contextTokenLimit *int) error {
	if topK != nil && (*topK < minSearchTopK || *topK > maxSearchTopK) {
		return fmt.Errorf("topK must be between %d and %d", minSearchTopK, maxSearchTopK)
	}
	if contextTokenLimit != nil && (*contextTokenLimit < minSearchContextTokenLimit || *contextTokenLimit > maxSearchContextTokenLimit) {
		return fmt.Errorf("contextTokenLimit must be between %d and %d", minSearchContextTokenLimit, maxSearchContextTokenLimit)
	}
	return nil
}

// registerTableTools exposes the same schemas the conversation loop uses. Only
// the transport differs: MCP calls the REST surface with the API key.
func registerTableTools(server *mcp.Server, api *apiClient) {
	specs := map[string]struct {
		description string
		schema      any
	}{}
	for _, spec := range builtin.Specs() {
		specs[spec.Name] = struct {
			description string
			schema      any
		}{description: spec.Description, schema: spec.InputSchema}
	}
	mcp.AddTool(server, &mcp.Tool{
		Name: builtin.ListTables, Description: specs[builtin.ListTables].description,
		InputSchema: specs[builtin.ListTables].schema,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in tableListInput) (*mcp.CallToolResult, any, error) {
		ctx = withMCPTelemetry(ctx, builtin.ListTables, req.ClientInfo())
		kbID, err := api.resolveKnowledgeBaseID(ctx, in.KnowledgeBaseID)
		if err != nil {
			return nil, nil, err
		}
		var output struct {
			Items []any `json:"items"`
		}
		path := "/knowledge-bases/" + url.PathEscape(kbID) + "/tables"
		if err := api.doJSON(ctx, http.MethodGet, path, nil, &output); err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{"tables": output.Items}, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: builtin.TableSchema, Description: specs[builtin.TableSchema].description,
		InputSchema: specs[builtin.TableSchema].schema,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in tableSchemaInput) (*mcp.CallToolResult, any, error) {
		ctx = withMCPTelemetry(ctx, builtin.TableSchema, req.ClientInfo())
		kbID, err := api.resolveKnowledgeBaseID(ctx, in.KnowledgeBaseID)
		if err != nil {
			return nil, nil, err
		}
		assetID := strings.TrimPrefix(strings.TrimSpace(in.AssetID), "asset://")
		if assetID == "" {
			return nil, nil, fmt.Errorf("assetId is required")
		}
		var output struct {
			Items []map[string]any `json:"items"`
		}
		path := "/knowledge-bases/" + url.PathEscape(kbID) + "/tables"
		if err := api.doJSON(ctx, http.MethodGet, path, nil, &output); err != nil {
			return nil, nil, err
		}
		for _, item := range output.Items {
			if fmt.Sprint(item["id"]) == assetID {
				return nil, map[string]any{"table": item}, nil
			}
		}
		return nil, nil, fmt.Errorf("table asset %q not found", assetID)
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: builtin.TableQuery, Description: specs[builtin.TableQuery].description,
		InputSchema: specs[builtin.TableQuery].schema,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in tableQueryInput) (*mcp.CallToolResult, any, error) {
		ctx = withMCPTelemetry(ctx, builtin.TableQuery, req.ClientInfo())
		kbID, err := api.resolveKnowledgeBaseID(ctx, in.KnowledgeBaseID)
		if err != nil {
			return nil, nil, err
		}
		if strings.TrimSpace(in.Question) == "" {
			return nil, nil, fmt.Errorf("question is required")
		}
		body := map[string]any{
			"question": in.Question,
			"assetId":  strings.TrimPrefix(strings.TrimSpace(in.AssetID), "asset://"),
		}
		var output any
		path := "/knowledge-bases/" + url.PathEscape(kbID) + "/tables/ask/sql"
		if err := api.doJSON(ctx, http.MethodPost, path, body, &output); err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{"tableQuery": output}, nil
	})
}
