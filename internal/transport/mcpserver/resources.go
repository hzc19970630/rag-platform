package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	kbResourceTemplate      = "rag://knowledge-bases/{kbId}"
	docMetaResourceTemplate = "rag://knowledge-bases/{kbId}/documents/{docId}"
	docBodyResourceTemplate = "rag://documents/{docId}/content"
)

func registerResources(server *mcp.Server, backend Backend) {
	// List only knowledge-base roots in the caller's live scope so large
	// document collections are never enumerated wholesale on resources/list.
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "resources/list" {
				return next(ctx, method, req)
			}
			ctx = WithTelemetry(ctx, mcptools.TelemetryResourcesList, sessionClientInfo(req))
			identity, err := backend.LoadIdentity(ctx)
			if err != nil {
				return nil, err
			}
			if identity.Available && !mcptools.AllowsTool(identity.AllowedMCPTools, mcptools.ListKnowledgeBases) {
				return &mcp.ListResourcesResult{Resources: []*mcp.Resource{}}, nil
			}
			_, summaries, err := backend.ListKnowledgeBases(ctx)
			if err != nil {
				return nil, err
			}
			resources := make([]*mcp.Resource, 0, len(summaries))
			for _, kb := range summaries {
				desc := strings.TrimSpace(kb.Description)
				if desc == "" {
					desc = "Authorized knowledge base root summary"
				}
				resources = append(resources, &mcp.Resource{
					URI:         "rag://knowledge-bases/" + url.PathEscape(kb.ID),
					Name:        kb.Name,
					Title:       kb.Name,
					Description: desc,
					MIMEType:    "application/json",
				})
			}
			return &mcp.ListResourcesResult{Resources: resources}, nil
		}
	})

	server.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: kbResourceTemplate,
		Name:        "knowledge_base_summary",
		Title:       "Knowledge base summary",
		Description: "Summary metadata and accessible document count for one knowledge base.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		ctx = WithTelemetry(ctx, mcptools.TelemetryResourceKnowledgeBase, req.ClientInfo())
		kbID, ok := ParseKBResourceURI(req.Params.URI)
		if !ok {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		kb, err := backend.GetKnowledgeBase(ctx, kbID)
		if err != nil {
			return nil, mapResourceError(req.Params.URI, err)
		}
		docCount, truncated, err := backend.CountKnowledgeBaseDocuments(WithTool(ctx, ""), kbID)
		if err != nil {
			return nil, mapResourceError(req.Params.URI, err)
		}
		return jsonResourceResult(req.Params.URI, map[string]any{
			"schemaVersion":  "MCPKnowledgeBaseResourceV1",
			"uri":            req.Params.URI,
			"knowledgeBase":  kb,
			"documentCount":  docCount,
			"countTruncated": truncated,
		})
	})

	server.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: docMetaResourceTemplate,
		Name:        "document_metadata",
		Title:       "Document metadata",
		Description: "Metadata, current version and pipeline status for one authorized document inside a knowledge base.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		ctx = WithTelemetry(ctx, mcptools.TelemetryResourceDocument, req.ClientInfo())
		kbID, docID, ok := ParseDocMetaResourceURI(req.Params.URI)
		if !ok {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		detail, err := backend.GetDocument(ctx, docID)
		if err != nil {
			return nil, mapResourceError(req.Params.URI, err)
		}
		if extractDocumentKBID(detail) != kbID {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		return jsonResourceResult(req.Params.URI, map[string]any{
			"schemaVersion": "MCPDocumentResourceV1",
			"uri":           req.Params.URI,
			"document":      detail,
		})
	})

	server.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: docBodyResourceTemplate,
		Name:        "document_content",
		Title:       "Document parsed content",
		Description: "Normalized parsed content blocks for one document after its current version reaches EVIDENCE_READY.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		ctx = WithTelemetry(ctx, mcptools.TelemetryResourceContent, req.ClientInfo())
		docID, ok := ParseDocContentResourceURI(req.Params.URI)
		if !ok {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		content, err := backend.GetDocumentContent(ctx, docID)
		if err != nil {
			return nil, mapResourceError(req.Params.URI, err)
		}
		return jsonResourceResult(req.Params.URI, map[string]any{
			"schemaVersion": "MCPDocumentContentResourceV1",
			"uri":           req.Params.URI,
			"content":       content,
		})
	})
}

func extractDocumentKBID(detail any) string {
	if m, ok := detail.(map[string]any); ok {
		if docMap, ok := m["document"].(map[string]any); ok {
			val := strings.TrimSpace(fmt.Sprint(docMap["knowledgeBaseId"]))
			if val != "" && val != "<nil>" {
				return val
			}
		}
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return ""
	}
	var parsed struct {
		Document struct {
			KnowledgeBaseID string `json:"knowledgeBaseId"`
		} `json:"document"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Document.KnowledgeBaseID)
}

func mapResourceError(uri string, err error) error {
	if errors.Is(err, ErrNotFound) {
		return mcp.ResourceNotFoundError(uri)
	}
	var statusErr *StatusError
	if errors.As(err, &statusErr) && statusErr.Status == 404 {
		return mcp.ResourceNotFoundError(uri)
	}
	return err
}

func jsonResourceResult(uri string, payload any) (*mcp.ReadResourceResult, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode resource payload: %w", err)
	}
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{{
			URI:      uri,
			MIMEType: "application/json",
			Text:     string(encoded),
		}},
	}, nil
}

func parseRAGSegments(rawURI string) ([]string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(rawURI))
	if err != nil || parsed.Scheme != "rag" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, false
	}
	host, ok := CleanPathSegment(parsed.Host)
	if !ok {
		return nil, false
	}
	trimmedPath := strings.TrimPrefix(parsed.EscapedPath(), "/")
	segments := []string{host}
	if trimmedPath != "" {
		for _, part := range strings.Split(trimmedPath, "/") {
			unescaped, err := url.PathUnescape(part)
			if err != nil {
				return nil, false
			}
			clean, ok := CleanPathSegment(unescaped)
			if !ok {
				return nil, false
			}
			segments = append(segments, clean)
		}
	}
	return segments, true
}

func ParseKBResourceURI(rawURI string) (string, bool) {
	segs, ok := parseRAGSegments(rawURI)
	if !ok || len(segs) != 2 || segs[0] != "knowledge-bases" {
		return "", false
	}
	return segs[1], true
}

func ParseDocMetaResourceURI(rawURI string) (string, string, bool) {
	segs, ok := parseRAGSegments(rawURI)
	if !ok || len(segs) != 4 || segs[0] != "knowledge-bases" || segs[2] != "documents" {
		return "", "", false
	}
	return segs[1], segs[3], true
}

func ParseDocContentResourceURI(rawURI string) (string, bool) {
	segs, ok := parseRAGSegments(rawURI)
	if !ok || len(segs) != 3 || segs[0] != "documents" || segs[2] != "content" {
		return "", false
	}
	return segs[1], true
}

// requiredToolForResourceURI maps each rag:// resource URI template to the
// corresponding read tool checked against APIKeyAllowedMCPTools so restricted
// API keys cannot bypass tool allowlists via resources/read.
func requiredToolForResourceURI(rawURI string) string {
	if _, ok := ParseKBResourceURI(rawURI); ok {
		return mcptools.ListKnowledgeBases
	}
	if _, _, ok := ParseDocMetaResourceURI(rawURI); ok {
		return mcptools.GetDocument
	}
	if _, ok := ParseDocContentResourceURI(rawURI); ok {
		return mcptools.GetDocumentContent
	}
	return ""
}
