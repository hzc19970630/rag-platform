package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	kbResourceTemplate      = "rag://knowledge-bases/{kbId}"
	docMetaResourceTemplate = "rag://knowledge-bases/{kbId}/documents/{docId}"
	docBodyResourceTemplate = "rag://documents/{docId}/content"
	maxResourceCountPages   = 5
)

func registerResources(server *mcp.Server, api *apiClient) {
	// List only knowledge-base roots in the caller's live scope so large
	// document collections are never enumerated wholesale on resources/list.
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "resources/list" {
				return next(ctx, method, req)
			}
			var clientInfo *mcp.Implementation
			if ss, ok := req.GetSession().(*mcp.ServerSession); ok && ss != nil {
				if init := ss.InitializeParams(); init != nil {
					clientInfo = init.ClientInfo
				}
			}
			ctx = withMCPTelemetry(ctx, mcptools.TelemetryResourcesList, clientInfo)
			if allowed, err := api.isToolAllowed(ctx, mcptools.ListKnowledgeBases); err != nil {
				return nil, err
			} else if !allowed {
				return &mcp.ListResourcesResult{Resources: []*mcp.Resource{}}, nil
			}
			var payload struct {
				Items []struct {
					ID          string `json:"id"`
					Name        string `json:"name"`
					Description string `json:"description"`
				} `json:"items"`
			}
			if err := api.doJSON(ctx, http.MethodGet, "/knowledge-bases", nil, &payload); err != nil {
				return nil, err
			}
			resources := make([]*mcp.Resource, 0, len(payload.Items))
			for _, kb := range payload.Items {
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
		ctx = withMCPTelemetry(ctx, mcptools.TelemetryResourceKnowledgeBase, req.ClientInfo())
		kbID, ok := parseKBResourceURI(req.Params.URI)
		if !ok {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		var kb any
		if err := api.doJSON(ctx, http.MethodGet, "/knowledge-bases/"+url.PathEscape(kbID), nil, &kb); err != nil {
			return nil, mapResourceAPIError(req.Params.URI, err)
		}
		docCount, truncated, err := countKBDocuments(ctx, api, kbID)
		if err != nil {
			return nil, mapResourceAPIError(req.Params.URI, err)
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
		ctx = withMCPTelemetry(ctx, mcptools.TelemetryResourceDocument, req.ClientInfo())
		kbID, docID, ok := parseDocMetaResourceURI(req.Params.URI)
		if !ok {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		var detail map[string]any
		if err := api.doJSON(ctx, http.MethodGet, "/documents/"+url.PathEscape(docID), nil, &detail); err != nil {
			return nil, mapResourceAPIError(req.Params.URI, err)
		}
		docMap, _ := detail["document"].(map[string]any)
		actualKB := strings.TrimSpace(fmt.Sprint(docMap["knowledgeBaseId"]))
		if actualKB == "" || actualKB == "<nil>" || actualKB != kbID {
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
		ctx = withMCPTelemetry(ctx, mcptools.TelemetryResourceContent, req.ClientInfo())
		docID, ok := parseDocContentResourceURI(req.Params.URI)
		if !ok {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		var content any
		if err := api.doJSON(ctx, http.MethodGet, "/documents/"+url.PathEscape(docID)+"/content", nil, &content); err != nil {
			return nil, mapResourceAPIError(req.Params.URI, err)
		}
		return jsonResourceResult(req.Params.URI, map[string]any{
			"schemaVersion": "MCPDocumentContentResourceV1",
			"uri":           req.Params.URI,
			"content":       content,
		})
	})
}

func countKBDocuments(ctx context.Context, api *apiClient, kbID string) (int, bool, error) {
	total := 0
	cursor := ""
	for pageNum := 0; pageNum < maxResourceCountPages; pageNum++ {
		path := "/knowledge-bases/" + url.PathEscape(kbID) + "/documents?limit=200"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		var page struct {
			Items      []any  `json:"items"`
			NextCursor string `json:"nextCursor"`
			HasMore    bool   `json:"hasMore"`
		}
		// Avoid duplicating telemetry counts for pagination hops under the same read.
		if err := api.doJSON(withMCPTool(ctx, ""), http.MethodGet, path, nil, &page); err != nil {
			return 0, false, err
		}
		total += len(page.Items)
		if !page.HasMore || page.NextCursor == "" {
			return total, false, nil
		}
		cursor = page.NextCursor
	}
	return total, true, nil
}

func mapResourceAPIError(uri string, err error) error {
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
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
	host, ok := cleanPathSegment(parsed.Host)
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
			clean, ok := cleanPathSegment(unescaped)
			if !ok {
				return nil, false
			}
			segments = append(segments, clean)
		}
	}
	return segments, true
}

func parseKBResourceURI(rawURI string) (string, bool) {
	segs, ok := parseRAGSegments(rawURI)
	if !ok || len(segs) != 2 || segs[0] != "knowledge-bases" {
		return "", false
	}
	return segs[1], true
}

func parseDocMetaResourceURI(rawURI string) (string, string, bool) {
	segs, ok := parseRAGSegments(rawURI)
	if !ok || len(segs) != 4 || segs[0] != "knowledge-bases" || segs[2] != "documents" {
		return "", "", false
	}
	return segs[1], segs[3], true
}

func parseDocContentResourceURI(rawURI string) (string, bool) {
	segs, ok := parseRAGSegments(rawURI)
	if !ok || len(segs) != 3 || segs[0] != "documents" || segs[2] != "content" {
		return "", false
	}
	return segs[1], true
}
