package mcpserver

import (
	"context"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/agenttools/builtin"
	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	minSearchTopK              = 1
	maxSearchTopK              = 50
	minSearchContextTokenLimit = 500
	maxSearchContextTokenLimit = 8000
	maxFederatedKnowledgeBases = 20
	maxMCPWriteBatchDocuments  = 20
	maxMCPWriteBatchTags       = 20
	defaultWriteMaxUploadBytes = 512 * 1024
)

var allowedInlineUploadMIMEs = map[string]string{
	".md":   "text/markdown",
	".txt":  "text/plain",
	".csv":  "text/csv",
	".html": "text/html",
	".htm":  "text/html",
}

type listKnowledgeBasesInput struct{}

type listDocumentsInput struct {
	KnowledgeBaseID string `json:"knowledgeBaseId,omitempty" jsonschema:"the knowledge base whose documents should be listed; may be omitted for single-knowledge-base keys or when RAG_DEFAULT_KNOWLEDGE_BASE_ID is set"`
	Cursor          string `json:"cursor,omitempty" jsonschema:"opaque cursor returned by a previous list_documents call"`
	Limit           int    `json:"limit,omitempty" jsonschema:"page size; the server validates the range (default 20)"`
}

type kbOnlyInput struct {
	KnowledgeBaseID string `json:"knowledgeBaseId,omitempty" jsonschema:"target knowledge base id; may be omitted for single-knowledge-base keys or when RAG_DEFAULT_KNOWLEDGE_BASE_ID is set"`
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

type searchFederatedInput struct {
	Query                      string   `json:"query" jsonschema:"the question or keywords to search across multiple knowledge bases"`
	KnowledgeBaseIDs           []string `json:"knowledgeBaseIds,omitempty" jsonschema:"optional list of knowledge base ids to search (up to 20); omit to search every authorized knowledge base for this credential"`
	TagIDs                     []string `json:"tagIds,omitempty" jsonschema:"optional tag ids to filter documents (ALL semantics)"`
	SessionOverride            string   `json:"sessionOverride,omitempty" jsonschema:"optional JSON retrieval parameter override"`
	TopK                       *int     `json:"topK,omitempty" jsonschema:"optional number of final evidence chunks (1-50)"`
	ContextTokenLimit          *int     `json:"contextTokenLimit,omitempty" jsonschema:"optional assembled context token budget (500-8000)"`
	MaxPerKnowledgeBase        *int     `json:"maxPerKnowledgeBase,omitempty" jsonschema:"optional cap on evidence items contributed per knowledge base (0-50)"`
	DedupeAcrossKnowledgeBases *bool    `json:"dedupeAcrossKnowledgeBases,omitempty" jsonschema:"when true, collapse identical content hashes across different knowledge bases"`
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

// Controlled write tool inputs (every mutating tool requires confirm=true).

type uploadDocumentInput struct {
	KnowledgeBaseID string `json:"knowledgeBaseId,omitempty" jsonschema:"target knowledge base id; may be omitted for single-knowledge-base keys"`
	Filename        string `json:"filename" jsonschema:"filename with supported inline text extension (.md, .txt, .csv, .html, .htm)"`
	Content         string `json:"content" jsonschema:"UTF-8 text content of the document (bounded by MCP_WRITE_MAX_UPLOAD_KB, default 512 KiB)"`
	FolderID        string `json:"folderId,omitempty" jsonschema:"optional destination folder id inside the knowledge base"`
	DocumentID      string `json:"documentId,omitempty" jsonschema:"optional existing document id to replace with a new version"`
	IdempotencyKey  string `json:"idempotencyKey,omitempty" jsonschema:"optional idempotency key for safe retries"`
	Confirm         bool   `json:"confirm,omitempty" jsonschema:"explicit confirmation required to execute the write; when false or omitted, returns a dry-run preview without modifying data"`
}

type createFolderInput struct {
	KnowledgeBaseID string `json:"knowledgeBaseId,omitempty" jsonschema:"target knowledge base id; may be omitted for single-knowledge-base keys"`
	Name            string `json:"name" jsonschema:"folder name (must be unique among siblings)"`
	ParentID        string `json:"parentId,omitempty" jsonschema:"optional parent folder id; omit to create at root"`
	Confirm         bool   `json:"confirm,omitempty" jsonschema:"explicit confirmation required to execute the write; when false or omitted, returns a dry-run preview without modifying data"`
}

type moveDocumentsInput struct {
	KnowledgeBaseID string   `json:"knowledgeBaseId,omitempty" jsonschema:"target knowledge base id; may be omitted for single-knowledge-base keys"`
	DocumentIDs     []string `json:"documentIds" jsonschema:"1 to 20 document ids to move"`
	FolderID        string   `json:"folderId,omitempty" jsonschema:"destination folder id; omit or pass empty string to move to root"`
	Confirm         bool     `json:"confirm,omitempty" jsonschema:"explicit confirmation required to execute the write; when false or omitted, returns a dry-run preview without modifying data"`
}

type createTagInput struct {
	KnowledgeBaseID string `json:"knowledgeBaseId,omitempty" jsonschema:"target knowledge base id; may be omitted for single-knowledge-base keys"`
	Name            string `json:"name" jsonschema:"tag name (unique within the knowledge base)"`
	Confirm         bool   `json:"confirm,omitempty" jsonschema:"explicit confirmation required to execute the write; when false or omitted, returns a dry-run preview without modifying data"`
}

type tagDocumentsInput struct {
	KnowledgeBaseID string   `json:"knowledgeBaseId,omitempty" jsonschema:"target knowledge base id; may be omitted for single-knowledge-base keys"`
	DocumentIDs     []string `json:"documentIds" jsonschema:"1 to 20 document ids"`
	TagIDs          []string `json:"tagIds" jsonschema:"1 to 20 tag ids belonging to the knowledge base"`
	Confirm         bool     `json:"confirm,omitempty" jsonschema:"explicit confirmation required to execute the write; when false or omitted, returns a dry-run preview without modifying data"`
}

type setFolderACLInput struct {
	FolderID string `json:"folderId" jsonschema:"target folder id"`
	UserID   string `json:"userId" jsonschema:"target tenant user id"`
	Role     string `json:"role,omitempty" jsonschema:"folder role to grant: viewer or editor (required unless action=remove)"`
	Action   string `json:"action,omitempty" jsonschema:"grant (default) or remove"`
	Confirm  bool   `json:"confirm,omitempty" jsonschema:"explicit confirmation required to execute the write; when false or omitted, returns a dry-run preview without modifying data"`
}

func registerTools(server *mcp.Server, backend Backend) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.ListKnowledgeBases,
		Description: "List knowledge bases visible to the configured credential.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ listKnowledgeBasesInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.ListKnowledgeBases, req.ClientInfo())
		output, _, err := backend.ListKnowledgeBases(ctx)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"knowledgeBases": output}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.ListDocuments,
		Description: "List documents in one knowledge base with their processing status and current version. Read-only and cursor-paginated.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in listDocumentsInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.ListDocuments, req.ClientInfo())
		kbID, err := resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		if in.Limit < 0 {
			err := fmt.Errorf("limit must be non-negative")
			recordCallError(ctx, err)
			return nil, nil, err
		}
		page, err := backend.ListDocuments(ctx, kbID, strings.TrimSpace(in.Cursor), in.Limit)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"documentPage": page}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.ListFolders,
		Description: "List authorized folders inside one knowledge base, ordered by path.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in kbOnlyInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.ListFolders, req.ClientInfo())
		kbID, err := resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		folders, err := backend.ListFolders(ctx, kbID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"folders": folders}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.ListTags,
		Description: "List manual tags defined inside one knowledge base.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in kbOnlyInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.ListTags, req.ClientInfo())
		kbID, err := resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		tags, err := backend.ListTags(ctx, kbID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"tags": tags}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.GetDocument,
		Description: "Read one document's metadata, current version and pipeline stages.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in documentInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.GetDocument, req.ClientInfo())
		docID, err := requireCleanSegment("documentId", in.DocumentID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		document, err := backend.GetDocument(ctx, docID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"document": document}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.GetDocumentContent,
		Description: "Read the parsed content preview (normalized blocks) for one document. Only available after the current version reaches EVIDENCE_READY.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in documentInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.GetDocumentContent, req.ClientInfo())
		docID, err := requireCleanSegment("documentId", in.DocumentID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		content, err := backend.GetDocumentContent(ctx, docID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"content": content}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.Search,
		Description: "Retrieve authorized evidence chunks from one knowledge base. Returns chunk ids, document ids, quotes and source locations.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in searchInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.Search, req.ClientInfo())
		if strings.TrimSpace(in.Query) == "" {
			err := fmt.Errorf("query is required")
			recordCallError(ctx, err)
			return nil, nil, err
		}
		if err := validateSearchBounds(in.TopK, in.ContextTokenLimit, nil); err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		kbID, err := resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		evidence, err := backend.Search(ctx, SearchParams{
			Query:             in.Query,
			KnowledgeBaseID:   kbID,
			SessionOverride:   strings.TrimSpace(in.SessionOverride),
			TopK:              in.TopK,
			ContextTokenLimit: in.ContextTokenLimit,
		})
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"evidence": evidence}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.SearchFederated,
		Description: "Retrieve and fuse authorized evidence chunks across multiple knowledge bases in one call. Omit knowledgeBaseIds to search every knowledge base authorized for this credential (up to 20). Preserves per-KB provenance and folder ACL boundaries.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in searchFederatedInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.SearchFederated, req.ClientInfo())
		if strings.TrimSpace(in.Query) == "" {
			err := fmt.Errorf("query is required")
			recordCallError(ctx, err)
			return nil, nil, err
		}
		if err := validateSearchBounds(in.TopK, in.ContextTokenLimit, in.MaxPerKnowledgeBase); err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		kbIDs, err := normalizeIDList("knowledgeBaseIds", in.KnowledgeBaseIDs, maxFederatedKnowledgeBases, false)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		tagIDs, err := normalizeIDList("tagIds", in.TagIDs, maxMCPWriteBatchTags, false)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		evidence, err := backend.Search(ctx, SearchParams{
			Query:                      in.Query,
			KnowledgeBaseIDs:           kbIDs,
			TagIDs:                     tagIDs,
			SessionOverride:            strings.TrimSpace(in.SessionOverride),
			TopK:                       in.TopK,
			ContextTokenLimit:          in.ContextTokenLimit,
			MaxPerKnowledgeBase:        in.MaxPerKnowledgeBase,
			DedupeAcrossKnowledgeBases: in.DedupeAcrossKnowledgeBases,
		})
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"evidence": evidence}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.Ask,
		Description: "Ask a question against a knowledge base and return the final answer with validated citations. Creates a session when sessionId is absent.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in askInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.Ask, req.ClientInfo())
		if strings.TrimSpace(in.Question) == "" {
			err := fmt.Errorf("question is required")
			recordCallError(ctx, err)
			return nil, nil, err
		}
		sessionID := strings.TrimSpace(in.SessionID)
		if sessionID != "" {
			clean, ok := CleanPathSegment(sessionID)
			if !ok {
				err := fmt.Errorf("invalid sessionId %q", in.SessionID)
				recordCallError(ctx, err)
				return nil, nil, err
			}
			sessionID = clean
		}
		kbID := ""
		if sessionID == "" {
			var err error
			kbID, err = resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
			if err != nil {
				recordCallError(ctx, err)
				return nil, nil, err
			}
		}
		result, err := backend.Ask(ctx, AskParams{
			KnowledgeBaseID: kbID,
			Question:        in.Question,
			SessionID:       sessionID,
			Title:           strings.TrimSpace(in.Title),
			RequestID:       strings.TrimSpace(in.RequestID),
		})
		if err != nil {
			recordCallError(ctx, err)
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
		ctx = WithTelemetry(ctx, mcptools.GetDocumentStatus, req.ClientInfo())
		docID, err := requireCleanSegment("documentId", in.DocumentID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		status, err := backend.GetDocumentStatus(ctx, docID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"documentStatus": status}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.GetCitation,
		Description: "Read the source chunk behind a search result or answer citation. The server re-checks document authorization.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in citationInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.GetCitation, req.ClientInfo())
		chunkID, err := requireCleanSegment("chunkId", in.ChunkID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		chunk, err := backend.GetCitation(ctx, chunkID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"chunk": chunk}, nil
	})

	registerTableTools(server, backend)
	registerWriteTools(server, backend)
}

func registerTableTools(server *mcp.Server, backend Backend) {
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
		ctx = WithTelemetry(ctx, builtin.ListTables, req.ClientInfo())
		kbID, err := resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		items, err := backend.ListTables(ctx, kbID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		out := make([]any, 0, len(items))
		for _, item := range items {
			out = append(out, item)
		}
		return nil, map[string]any{"tables": out}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name: builtin.TableSchema, Description: specs[builtin.TableSchema].description,
		InputSchema: specs[builtin.TableSchema].schema,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in tableSchemaInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, builtin.TableSchema, req.ClientInfo())
		kbID, err := resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		assetID := strings.TrimPrefix(strings.TrimSpace(in.AssetID), "asset://")
		if assetID == "" {
			err := fmt.Errorf("assetId is required")
			recordCallError(ctx, err)
			return nil, nil, err
		}
		items, err := backend.ListTables(ctx, kbID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		for _, item := range items {
			if fmt.Sprint(item["id"]) == assetID {
				return nil, map[string]any{"table": item}, nil
			}
		}
		err = &StatusError{Status: 404, Code: "not_found", Message: fmt.Sprintf("table asset %q not found", assetID)}
		recordCallError(ctx, err)
		return nil, nil, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name: builtin.TableQuery, Description: specs[builtin.TableQuery].description,
		InputSchema: specs[builtin.TableQuery].schema,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in tableQueryInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, builtin.TableQuery, req.ClientInfo())
		kbID, err := resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		if strings.TrimSpace(in.Question) == "" {
			err := fmt.Errorf("question is required")
			recordCallError(ctx, err)
			return nil, nil, err
		}
		output, err := backend.QueryTable(ctx, kbID, in.Question, strings.TrimPrefix(strings.TrimSpace(in.AssetID), "asset://"))
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"tableQuery": output}, nil
	})
}

func registerWriteTools(server *mcp.Server, backend Backend) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.UploadDocument,
		Description: "Upload an inline UTF-8 text/markdown/csv/html document to a knowledge base (controlled write; requires MCP_WRITE_TOOLS_ENABLED=true, mcp:write + knowledge_base:write, and confirm=true). Omit confirm or set confirm=false for a dry-run preview.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in uploadDocumentInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.UploadDocument, req.ClientInfo())
		kbID, err := resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		filename, mimeType, err := validateInlineFilename(in.Filename)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		if strings.TrimSpace(in.Content) == "" {
			err := fmt.Errorf("content is required")
			recordCallError(ctx, err)
			return nil, nil, err
		}
		if !utf8.ValidString(in.Content) {
			err := fmt.Errorf("content must be valid UTF-8 text")
			recordCallError(ctx, err)
			return nil, nil, err
		}
		identity, err := backend.LoadIdentity(ctx)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		maxBytes := identity.WriteMaxUploadBytes
		if maxBytes <= 0 {
			maxBytes = defaultWriteMaxUploadBytes
		}
		contentBytes := []byte(in.Content)
		if int64(len(contentBytes)) > maxBytes {
			err := fmt.Errorf("content size %d bytes exceeds MCP upload limit of %d bytes", len(contentBytes), maxBytes)
			recordCallError(ctx, err)
			return nil, nil, err
		}
		folderID, err := optionalCleanSegment("folderId", in.FolderID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		documentID, err := optionalCleanSegment("documentId", in.DocumentID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		if !in.Confirm {
			return nil, confirmationPreview(mcptools.UploadDocument, map[string]any{
				"knowledgeBaseId": kbID,
				"filename":        filename,
				"mimeType":        mimeType,
				"contentBytes":    len(contentBytes),
				"folderId":        folderID,
				"documentId":      documentID,
			}), nil
		}
		result, err := backend.UploadDocument(ctx, UploadDocumentParams{
			KnowledgeBaseID: kbID,
			Filename:        filename,
			MimeType:        mimeType,
			Content:         contentBytes,
			FolderID:        folderID,
			DocumentID:      documentID,
			IdempotencyKey:  strings.TrimSpace(in.IdempotencyKey),
		})
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"confirmed": true, "upload": result}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.CreateFolder,
		Description: "Create a folder inside a knowledge base (controlled write; requires confirm=true). Omit confirm for a dry-run preview.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in createFolderInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.CreateFolder, req.ClientInfo())
		kbID, err := resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			err := fmt.Errorf("name is required")
			recordCallError(ctx, err)
			return nil, nil, err
		}
		parentID, err := optionalCleanSegment("parentId", in.ParentID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		if !in.Confirm {
			return nil, confirmationPreview(mcptools.CreateFolder, map[string]any{
				"knowledgeBaseId": kbID,
				"name":            name,
				"parentId":        parentID,
			}), nil
		}
		folder, err := backend.CreateFolder(ctx, kbID, name, parentID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"confirmed": true, "folder": folder}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.MoveDocuments,
		Description: "Move 1 to 20 documents into a target folder or root without re-parsing (controlled write; requires confirm=true). Omit confirm for a dry-run preview.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in moveDocumentsInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.MoveDocuments, req.ClientInfo())
		kbID, err := resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		docIDs, err := normalizeIDList("documentIds", in.DocumentIDs, maxMCPWriteBatchDocuments, true)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		folderID, err := optionalCleanSegment("folderId", in.FolderID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		if !in.Confirm {
			return nil, confirmationPreview(mcptools.MoveDocuments, map[string]any{
				"knowledgeBaseId": kbID,
				"documentIds":     docIDs,
				"affectedCount":   len(docIDs),
				"folderId":        folderID,
			}), nil
		}
		results, err := backend.MoveDocuments(ctx, kbID, docIDs, folderID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"confirmed": true, "results": results}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.CreateTag,
		Description: "Create a manual tag inside a knowledge base (controlled write; requires confirm=true). Omit confirm for a dry-run preview.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in createTagInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.CreateTag, req.ClientInfo())
		kbID, err := resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			err := fmt.Errorf("name is required")
			recordCallError(ctx, err)
			return nil, nil, err
		}
		if !in.Confirm {
			return nil, confirmationPreview(mcptools.CreateTag, map[string]any{
				"knowledgeBaseId": kbID,
				"name":            name,
			}), nil
		}
		tag, err := backend.CreateTag(ctx, kbID, name)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"confirmed": true, "tag": tag}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.TagDocuments,
		Description: "Attach manual tags to 1 to 20 documents inside a knowledge base (controlled write; requires confirm=true). Omit confirm for a dry-run preview.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in tagDocumentsInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.TagDocuments, req.ClientInfo())
		kbID, err := resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		docIDs, err := normalizeIDList("documentIds", in.DocumentIDs, maxMCPWriteBatchDocuments, true)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		tagIDs, err := normalizeIDList("tagIds", in.TagIDs, maxMCPWriteBatchTags, true)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		if !in.Confirm {
			return nil, confirmationPreview(mcptools.TagDocuments, map[string]any{
				"knowledgeBaseId": kbID,
				"documentIds":     docIDs,
				"tagIds":          tagIDs,
				"affectedCount":   len(docIDs),
			}), nil
		}
		results, err := backend.TagDocuments(ctx, kbID, docIDs, tagIDs)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"confirmed": true, "results": results}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.UntagDocuments,
		Description: "Remove manual tags from 1 to 20 documents inside a knowledge base (controlled write; requires confirm=true). Omit confirm for a dry-run preview.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in tagDocumentsInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.UntagDocuments, req.ClientInfo())
		kbID, err := resolveKnowledgeBaseID(ctx, backend, in.KnowledgeBaseID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		docIDs, err := normalizeIDList("documentIds", in.DocumentIDs, maxMCPWriteBatchDocuments, true)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		tagIDs, err := normalizeIDList("tagIds", in.TagIDs, maxMCPWriteBatchTags, true)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		if !in.Confirm {
			return nil, confirmationPreview(mcptools.UntagDocuments, map[string]any{
				"knowledgeBaseId": kbID,
				"documentIds":     docIDs,
				"tagIds":          tagIDs,
				"affectedCount":   len(docIDs),
			}), nil
		}
		results, err := backend.UntagDocuments(ctx, kbID, docIDs, tagIDs)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"confirmed": true, "results": results}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcptools.SetFolderACL,
		Description: "Grant (viewer/editor) or remove a folder-level ACL entry for one tenant user (controlled permission change; requires MCP_WRITE_TOOLS_ENABLED=true, mcp:write + knowledge_base:manage_members, and confirm=true). Omit confirm for a dry-run preview.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in setFolderACLInput) (*mcp.CallToolResult, any, error) {
		ctx = WithTelemetry(ctx, mcptools.SetFolderACL, req.ClientInfo())
		folderID, err := requireCleanSegment("folderId", in.FolderID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		userID, err := requireCleanSegment("userId", in.UserID)
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		action := strings.ToLower(strings.TrimSpace(in.Action))
		if action == "" {
			action = "grant"
		}
		if action != "grant" && action != "remove" {
			err := fmt.Errorf("action must be grant or remove")
			recordCallError(ctx, err)
			return nil, nil, err
		}
		role := strings.ToLower(strings.TrimSpace(in.Role))
		if action == "grant" && role != "viewer" && role != "editor" {
			err := fmt.Errorf("role must be viewer or editor when action=grant")
			recordCallError(ctx, err)
			return nil, nil, err
		}
		if !in.Confirm {
			return nil, confirmationPreview(mcptools.SetFolderACL, map[string]any{
				"folderId": folderID,
				"userId":   userID,
				"action":   action,
				"role":     role,
			}), nil
		}
		result, err := backend.SetFolderACL(ctx, SetFolderACLParams{
			FolderID: folderID,
			UserID:   userID,
			Role:     role,
			Remove:   action == "remove",
		})
		if err != nil {
			recordCallError(ctx, err)
			return nil, nil, err
		}
		return nil, map[string]any{"confirmed": true, "acl": result}, nil
	})
}

func confirmationPreview(tool string, summary map[string]any) map[string]any {
	out := map[string]any{
		"requiresConfirmation": true,
		"confirmed":            false,
		"tool":                 tool,
		"message":              "Dry-run preview only. Re-run with confirm=true after verifying target scope.",
	}
	for k, v := range summary {
		out[k] = v
	}
	return out
}

func validateSearchBounds(topK, contextTokenLimit, maxPerKnowledgeBase *int) error {
	if topK != nil && (*topK < minSearchTopK || *topK > maxSearchTopK) {
		return fmt.Errorf("topK must be between %d and %d", minSearchTopK, maxSearchTopK)
	}
	if contextTokenLimit != nil && (*contextTokenLimit < minSearchContextTokenLimit || *contextTokenLimit > maxSearchContextTokenLimit) {
		return fmt.Errorf("contextTokenLimit must be between %d and %d", minSearchContextTokenLimit, maxSearchContextTokenLimit)
	}
	if maxPerKnowledgeBase != nil && (*maxPerKnowledgeBase < 0 || *maxPerKnowledgeBase > maxSearchTopK) {
		return fmt.Errorf("maxPerKnowledgeBase must be between 0 and %d", maxSearchTopK)
	}
	return nil
}

func validateInlineFilename(raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", fmt.Errorf("filename is required")
	}
	if strings.ContainsAny(trimmed, `/\`) || strings.HasPrefix(trimmed, ".") {
		return "", "", fmt.Errorf("filename must be a plain basename without directory separators")
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", "", fmt.Errorf("filename contains invalid control characters")
		}
	}
	ext := strings.ToLower(path.Ext(trimmed))
	mimeType, ok := allowedInlineUploadMIMEs[ext]
	if !ok {
		return "", "", fmt.Errorf("unsupported inline upload extension %q; allowed: .md, .txt, .csv, .html, .htm", ext)
	}
	return trimmed, mimeType, nil
}

func requireCleanSegment(field, raw string) (string, error) {
	clean, ok := CleanPathSegment(raw)
	if !ok {
		if strings.TrimSpace(raw) == "" {
			return "", fmt.Errorf("%s is required", field)
		}
		return "", fmt.Errorf("invalid %s %q", field, raw)
	}
	return clean, nil
}

func optionalCleanSegment(field, raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	clean, ok := CleanPathSegment(raw)
	if !ok {
		return "", fmt.Errorf("invalid %s %q", field, raw)
	}
	return clean, nil
}

func normalizeIDList(field string, values []string, maxLen int, required bool) ([]string, error) {
	if len(values) == 0 {
		if required {
			return nil, fmt.Errorf("%s is required", field)
		}
		return nil, nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		clean, ok := CleanPathSegment(raw)
		if !ok {
			return nil, fmt.Errorf("invalid %s entry %q", field, raw)
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
		if maxLen > 0 && len(out) > maxLen {
			return nil, fmt.Errorf("%s accepts at most %d items", field, maxLen)
		}
	}
	if required && len(out) == 0 {
		return nil, fmt.Errorf("%s is required", field)
	}
	return out, nil
}
