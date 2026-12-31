package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/transport/mcpserver"
)

const (
	maxResourceCountPages   = 5
	maxJSONResponseBytes    = 16 << 20
	defaultIdentityCacheTTL = 60 * time.Second
)

var (
	multipartFilenameReplacer = strings.NewReplacer("\r", "", "\n", "", `"`, "")
	headerLineReplacer        = strings.NewReplacer("\r", "", "\n", "")
)

func sanitizeMultipartFilename(name string) string {
	return multipartFilenameReplacer.Replace(name)
}

func newStreamHTTPClient(headerTimeout time.Duration) *http.Client {
	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}
	if headerTimeout <= 0 {
		headerTimeout = 60 * time.Second
	}
	transport.ResponseHeaderTimeout = headerTimeout
	return &http.Client{
		// Leave Client.Timeout unset so long-lived SSE answer streams are not
		// aborted mid-body; ResponseHeaderTimeout bounds initial headers and
		// caller context cancellation bounds total request lifetime.
		Transport: transport,
	}
}

// apiClient is a thin HTTP client implementing mcpserver.Backend against the
// platform API. Every call carries the caller's API key; the server resolves
// tenant and knowledge-base scope, so the MCP server never bypasses
// authorization.
type apiClient struct {
	baseURL     string
	apiKey      string
	defaultKBID string
	http        *http.Client
	streamHTTP  *http.Client

	meMu        sync.Mutex
	meLoaded    bool
	meExpiresAt time.Time
	identity    mcpserver.IdentityInfo
	identityTTL time.Duration
	now         func() time.Time
}

var _ mcpserver.Backend = (*apiClient)(nil)

type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("rag api %d %s: %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("rag api %d %s", e.Status, e.Code)
}

func (e *apiError) Unwrap() error {
	if e.Status == http.StatusNotFound {
		return mcpserver.ErrNotFound
	}
	return nil
}

func newAPIClient(baseURL, apiKey string, timeout time.Duration) *apiClient {
	return newAPIClientWithDefault(baseURL, apiKey, "", timeout)
}

func newAPIClientWithDefault(baseURL, apiKey, defaultKBID string, timeout time.Duration) *apiClient {
	return &apiClient{
		baseURL:     strings.TrimRight(baseURL, "/"),
		apiKey:      apiKey,
		defaultKBID: strings.TrimSpace(defaultKBID),
		http:        &http.Client{Timeout: timeout},
		streamHTTP:  newStreamHTTPClient(timeout),
		identityTTL: defaultIdentityCacheTTL,
		now:         time.Now,
	}
}

func (c *apiClient) LoadIdentity(ctx context.Context) (mcpserver.IdentityInfo, error) {
	nowFn := c.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	ttl := c.identityTTL
	if ttl <= 0 {
		ttl = defaultIdentityCacheTTL
	}
	c.meMu.Lock()
	if c.meLoaded && now.Before(c.meExpiresAt) {
		id := cloneIdentity(c.identity)
		c.meMu.Unlock()
		return id, nil
	}
	c.meMu.Unlock()

	var payload struct {
		Principal struct {
			CredentialType  string   `json:"credentialType"`
			Capabilities    []string `json:"capabilities"`
			AllowedMCPTools []string `json:"allowedMcpTools"`
		} `json:"principal"`
		Scope struct {
			KnowledgeBaseIDs []string `json:"knowledgeBaseIds"`
			Capabilities     []string `json:"capabilities"`
		} `json:"scope"`
		MCP *struct {
			WriteToolsEnabled   bool  `json:"writeToolsEnabled"`
			WriteMaxUploadBytes int64 `json:"writeMaxUploadBytes"`
		} `json:"mcp"`
	}
	if callErr := c.doJSON(mcpserver.WithTool(ctx, ""), http.MethodGet, "/me", nil, &payload); callErr != nil {
		var apiErr *apiError
		if errors.As(callErr, &apiErr) && apiErr.Status == http.StatusNotFound {
			// Lightweight unit-test servers may not mount /me; treat as absent
			// so existing tests keep falling back to /knowledge-bases without a policy.
			id := mcpserver.IdentityInfo{Available: false, DefaultKBID: c.defaultKBID}
			c.meMu.Lock()
			c.meLoaded = true
			c.meExpiresAt = nowFn().Add(ttl)
			c.identity = id
			c.meMu.Unlock()
			return id, nil
		}
		return mcpserver.IdentityInfo{}, callErr
	}

	caps := payload.Scope.Capabilities
	if len(caps) == 0 {
		caps = payload.Principal.Capabilities
	}
	credType := strings.TrimSpace(payload.Principal.CredentialType)
	if credType == "" {
		credType = "api_key"
	}
	id := mcpserver.IdentityInfo{
		Available:       true,
		CredentialType:  credType,
		Capabilities:    append([]string(nil), caps...),
		AllowedMCPTools: append([]string(nil), payload.Principal.AllowedMCPTools...),
		ScopeKBIDs:      append([]string(nil), payload.Scope.KnowledgeBaseIDs...),
		DefaultKBID:     c.defaultKBID,
	}
	if payload.MCP != nil {
		id.WriteToolsEnabled = payload.MCP.WriteToolsEnabled
		id.WriteMaxUploadBytes = payload.MCP.WriteMaxUploadBytes
	}
	c.meMu.Lock()
	c.meLoaded = true
	c.meExpiresAt = nowFn().Add(ttl)
	c.identity = cloneIdentity(id)
	c.meMu.Unlock()
	return id, nil
}

func cloneIdentity(in mcpserver.IdentityInfo) mcpserver.IdentityInfo {
	out := in
	out.Capabilities = append([]string(nil), in.Capabilities...)
	out.AllowedMCPTools = append([]string(nil), in.AllowedMCPTools...)
	out.ScopeKBIDs = append([]string(nil), in.ScopeKBIDs...)
	return out
}

func (c *apiClient) ListKnowledgeBases(ctx context.Context) (any, []mcpserver.KnowledgeBaseSummary, error) {
	var raw any
	if err := c.doJSON(ctx, http.MethodGet, "/knowledge-bases", nil, &raw); err != nil {
		return nil, nil, err
	}
	summaries := extractKBSummaries(raw)
	return raw, summaries, nil
}

func extractKBSummaries(raw any) []mcpserver.KnowledgeBaseSummary {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var payload struct {
		Items []mcpserver.KnowledgeBaseSummary `json:"items"`
	}
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return nil
	}
	return payload.Items
}

func (c *apiClient) GetKnowledgeBase(ctx context.Context, kbID string) (any, error) {
	var out any
	if err := c.doJSON(ctx, http.MethodGet, "/knowledge-bases/"+url.PathEscape(kbID), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *apiClient) CountKnowledgeBaseDocuments(ctx context.Context, kbID string) (int, bool, error) {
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
		if err := c.doJSON(mcpserver.WithTool(ctx, ""), http.MethodGet, path, nil, &page); err != nil {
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

func (c *apiClient) ListDocuments(ctx context.Context, kbID, cursor string, limit int) (any, error) {
	query := url.Values{}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	path := "/knowledge-bases/" + url.PathEscape(kbID) + "/documents"
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	var page any
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &page); err != nil {
		return nil, err
	}
	return page, nil
}

func (c *apiClient) ListFolders(ctx context.Context, kbID string) (any, error) {
	var out any
	if err := c.doJSON(ctx, http.MethodGet, "/knowledge-bases/"+url.PathEscape(kbID)+"/folders", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *apiClient) ListTags(ctx context.Context, kbID string) (any, error) {
	var out any
	if err := c.doJSON(ctx, http.MethodGet, "/knowledge-bases/"+url.PathEscape(kbID)+"/tags", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *apiClient) GetDocument(ctx context.Context, docID string) (any, error) {
	var out any
	if err := c.doJSON(ctx, http.MethodGet, "/documents/"+url.PathEscape(docID), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *apiClient) GetDocumentContent(ctx context.Context, docID string) (any, error) {
	var out any
	if err := c.doJSON(ctx, http.MethodGet, "/documents/"+url.PathEscape(docID)+"/content", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *apiClient) GetDocumentStatus(ctx context.Context, docID string) (any, error) {
	var out any
	if err := c.doJSON(ctx, http.MethodGet, "/documents/"+url.PathEscape(docID)+"/status", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *apiClient) Search(ctx context.Context, req mcpserver.SearchParams) (any, error) {
	body := map[string]any{"query": req.Query}
	if req.KnowledgeBaseID != "" {
		body["knowledgeBaseId"] = req.KnowledgeBaseID
	}
	if len(req.KnowledgeBaseIDs) > 0 {
		body["knowledgeBaseIds"] = req.KnowledgeBaseIDs
	}
	if req.SessionOverride != "" {
		body["sessionOverride"] = req.SessionOverride
	}
	if len(req.TagIDs) > 0 {
		body["tagIds"] = req.TagIDs
	}
	if req.TopK != nil {
		body["topK"] = *req.TopK
	}
	if req.ContextTokenLimit != nil {
		body["contextTokenLimit"] = *req.ContextTokenLimit
	}
	if req.MaxPerKnowledgeBase != nil {
		body["maxPerKnowledgeBase"] = *req.MaxPerKnowledgeBase
	}
	if req.DedupeAcrossKnowledgeBases != nil {
		body["dedupeAcrossKnowledgeBases"] = *req.DedupeAcrossKnowledgeBases
	}
	var evidence any
	if err := c.doJSON(ctx, http.MethodPost, "/search", body, &evidence); err != nil {
		return nil, err
	}
	return evidence, nil
}

func (c *apiClient) GetCitation(ctx context.Context, chunkID string) (any, error) {
	var out any
	if err := c.doJSON(ctx, http.MethodGet, "/chunks/"+url.PathEscape(chunkID), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *apiClient) ListTables(ctx context.Context, kbID string) ([]map[string]any, error) {
	var output struct {
		Items []map[string]any `json:"items"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/knowledge-bases/"+url.PathEscape(kbID)+"/tables", nil, &output); err != nil {
		return nil, err
	}
	return output.Items, nil
}

func (c *apiClient) QueryTable(ctx context.Context, kbID, question, assetID string) (any, error) {
	body := map[string]any{"question": question, "assetId": assetID}
	var output any
	if err := c.doJSON(ctx, http.MethodPost, "/knowledge-bases/"+url.PathEscape(kbID)+"/tables/ask/sql", body, &output); err != nil {
		return nil, err
	}
	return output, nil
}

func (c *apiClient) UploadDocument(ctx context.Context, req mcpserver.UploadDocumentParams) (any, error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	if req.FolderID != "" {
		if err := writer.WriteField("folder_id", req.FolderID); err != nil {
			return nil, err
		}
	}
	if req.DocumentID != "" {
		if err := writer.WriteField("document_id", req.DocumentID); err != nil {
			return nil, err
		}
	}
	partHeader := make(textproto.MIMEHeader)
	partHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, sanitizeMultipartFilename(req.Filename)))
	if req.MimeType != "" {
		partHeader.Set("Content-Type", headerLineReplacer.Replace(req.MimeType))
	}
	part, err := writer.CreatePart(partHeader)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(req.Content); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	path := "/knowledge-bases/" + url.PathEscape(req.KnowledgeBaseID) + "/documents"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, &buf)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Content-Type", writer.FormDataContentType())
	if req.IdempotencyKey != "" {
		httpReq.Header.Set("Idempotency-Key", req.IdempotencyKey)
	}
	if tool := mcpserver.ToolFromContext(ctx); tool != "" {
		httpReq.Header.Set("X-MCP-Tool", tool)
	}
	if client := mcpserver.ClientFromContext(ctx); client != "" {
		httpReq.Header.Set("X-MCP-Client", client)
	}
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, decodeAPIError(resp)
	}
	defer resp.Body.Close()
	var out any
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONResponseBytes)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return out, nil
}

func (c *apiClient) CreateFolder(ctx context.Context, kbID, name, parentID string) (any, error) {
	body := map[string]any{"name": name}
	if parentID != "" {
		body["parentId"] = parentID
	}
	var out any
	if err := c.doJSON(ctx, http.MethodPost, "/knowledge-bases/"+url.PathEscape(kbID)+"/folders", body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *apiClient) MoveDocuments(ctx context.Context, kbID string, documentIDs []string, folderID string) (any, error) {
	body := map[string]any{
		"action":      "move",
		"documentIds": documentIDs,
		"folderId":    folderID,
	}
	var out any
	if err := c.doJSON(ctx, http.MethodPost, "/knowledge-bases/"+url.PathEscape(kbID)+"/documents/batch", body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *apiClient) CreateTag(ctx context.Context, kbID, name string) (any, error) {
	var out any
	if err := c.doJSON(ctx, http.MethodPost, "/knowledge-bases/"+url.PathEscape(kbID)+"/tags", map[string]any{"name": name}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *apiClient) TagDocuments(ctx context.Context, kbID string, documentIDs, tagIDs []string) (any, error) {
	body := map[string]any{
		"action":      "tag",
		"documentIds": documentIDs,
		"tagIds":      tagIDs,
	}
	var out any
	if err := c.doJSON(ctx, http.MethodPost, "/knowledge-bases/"+url.PathEscape(kbID)+"/documents/batch", body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *apiClient) UntagDocuments(ctx context.Context, kbID string, documentIDs, tagIDs []string) (any, error) {
	body := map[string]any{
		"action":      "untag",
		"documentIds": documentIDs,
		"tagIds":      tagIDs,
	}
	var out any
	if err := c.doJSON(ctx, http.MethodPost, "/knowledge-bases/"+url.PathEscape(kbID)+"/documents/batch", body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *apiClient) SetFolderACL(ctx context.Context, req mcpserver.SetFolderACLParams) (any, error) {
	if req.Remove {
		path := "/folders/" + url.PathEscape(req.FolderID) + "/acl/" + url.PathEscape(req.UserID)
		if err := c.doJSON(ctx, http.MethodDelete, path, nil, nil); err != nil {
			return nil, err
		}
		return map[string]any{"folderId": req.FolderID, "userId": req.UserID, "removed": true}, nil
	}
	path := "/folders/" + url.PathEscape(req.FolderID) + "/acl"
	var out any
	if err := c.doJSON(ctx, http.MethodPost, path, contract.FolderACLUpsertRequest{UserID: req.UserID, Role: req.Role}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *apiClient) request(ctx context.Context, method, path string, body any, accept string) (*http.Response, error) {
	client := c.http
	if accept == "text/event-stream" && c.streamHTTP != nil {
		client = c.streamHTTP
	}
	return c.requestWithClient(ctx, client, method, path, body, accept)
}

func (c *apiClient) requestWithClient(ctx context.Context, client *http.Client, method, path string, body any, accept string) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode %s: %w", path, err)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tool := mcpserver.ToolFromContext(ctx); tool != "" {
		req.Header.Set("X-MCP-Tool", tool)
	}
	if clientName := mcpserver.ClientFromContext(ctx); clientName != "" {
		req.Header.Set("X-MCP-Client", clientName)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	return nil, decodeAPIError(resp)
}

func decodeAPIError(resp *http.Response) error {
	var payload struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&payload)
	msg := payload.Message
	if resp.StatusCode == http.StatusTooManyRequests {
		if retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After")); retryAfter != "" {
			if msg != "" {
				msg = fmt.Sprintf("%s (retryAfter=%ss)", msg, retryAfter)
			} else {
				msg = fmt.Sprintf("retryAfter=%ss", retryAfter)
			}
		}
	}
	return &apiError{Status: resp.StatusCode, Code: payload.Error, Message: msg}
}

func (c *apiClient) doJSON(ctx context.Context, method, path string, in, out any) error {
	resp, err := c.request(ctx, method, path, in, "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	limited := io.LimitReader(resp.Body, maxJSONResponseBytes)
	if out == nil {
		_, _ = io.Copy(io.Discard, limited)
		return nil
	}
	if err := json.NewDecoder(limited).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

type streamEvent struct {
	RequestID string         `json:"request_id"`
	Sequence  int            `json:"sequence"`
	Type      string         `json:"type"`
	Data      map[string]any `json:"data"`
}

func parseSSEDataLine(line string) (string, bool) {
	if strings.HasPrefix(line, "data:") {
		// Per WHATWG SSE spec, strip at most one single leading U+0020 space
		// after "data:" rather than trimming all whitespace.
		value := strings.TrimPrefix(line, "data:")
		if strings.HasPrefix(value, " ") {
			value = value[1:]
		}
		return value, true
	}
	if line == "data" {
		return "", true
	}
	return "", false
}

func (c *apiClient) streamEvents(ctx context.Context, method, path string, in any, handle func(streamEvent) error) error {
	resp, err := c.request(ctx, method, path, in, "text/event-stream")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if contentType := resp.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "text/event-stream") {
		return fmt.Errorf("expected an event stream, got %q", contentType)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var data []string
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if len(data) == 0 {
				continue
			}
			payload := strings.Join(data, "\n")
			data = data[:0]
			var event streamEvent
			if err := json.Unmarshal([]byte(payload), &event); err != nil {
				return fmt.Errorf("decode stream event: %w", err)
			}
			if err := handle(event); err != nil {
				return err
			}
			continue
		}
		if value, ok := parseSSEDataLine(line); ok {
			data = append(data, value)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if len(data) > 0 {
		var event streamEvent
		if err := json.Unmarshal([]byte(strings.Join(data, "\n")), &event); err != nil {
			return fmt.Errorf("decode trailing stream event: %w", err)
		}
		if err := handle(event); err != nil {
			return err
		}
	}
	return nil
}

func (c *apiClient) Ask(ctx context.Context, in mcpserver.AskParams) (mcpserver.AskResult, error) {
	result := mcpserver.AskResult{Citations: []any{}}
	sessionID := strings.TrimSpace(in.SessionID)
	if sessionID == "" {
		var conversation struct {
			ID string `json:"id"`
		}
		request := map[string]any{"knowledge_base_id": in.KnowledgeBaseID}
		if strings.TrimSpace(in.Title) != "" {
			request["title"] = in.Title
		}
		if err := c.doJSON(ctx, http.MethodPost, "/sessions", request, &conversation); err != nil {
			return result, err
		}
		if conversation.ID == "" {
			return result, fmt.Errorf("session creation returned no id")
		}
		sessionID = conversation.ID
	}
	requestID := strings.TrimSpace(in.RequestID)
	if requestID == "" {
		requestID = newRequestID()
	}
	result.SessionID = sessionID
	result.RequestID = requestID

	lastSequence := 0
	complete := false
	tailTimeout := false
	handle := func(event streamEvent) error {
		if event.Sequence > lastSequence {
			lastSequence = event.Sequence
		}
		switch event.Type {
		case "answer":
			if content, ok := event.Data["content"].(string); ok {
				result.Content = content
			}
			if citations, ok := event.Data["citations"]; ok && citations != nil {
				result.Citations = citations
			}
			if status, ok := event.Data["status"].(string); ok {
				result.Status = status
			}
		case "complete":
			if status, ok := event.Data["status"].(string); ok {
				result.Status = status
			}
			if code, ok := event.Data["code"].(string); ok {
				result.Code = code
			}
			complete = true
		case "error":
			code, _ := event.Data["code"].(string)
			message, _ := event.Data["message"].(string)
			if code == "tail_timeout" {
				tailTimeout = true
				return nil
			}
			return &apiError{Code: code, Message: message}
		}
		return nil
	}

	path := "/sessions/" + url.PathEscape(sessionID) + "/messages"
	if err := c.streamEvents(ctx, http.MethodPost, path, map[string]any{"query": in.Question, "requestId": requestID}, handle); err != nil {
		return result, err
	}
	pollCtx := mcpserver.WithTool(ctx, "")
	for attempt := 0; attempt < 3 && !complete; attempt++ {
		if !tailTimeout && lastSequence == 0 {
			break
		}
		tailTimeout = false
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 250 * time.Millisecond):
		}
		eventsPath := fmt.Sprintf("/requests/%s/events?stream=1&after=%d", url.PathEscape(requestID), lastSequence)
		if err := c.streamEvents(pollCtx, http.MethodGet, eventsPath, nil, handle); err != nil {
			return result, err
		}
	}
	if !complete {
		return result, fmt.Errorf("answer stream ended before a terminal event (request %s)", requestID)
	}
	switch result.Status {
	case "FAILED", "TIMEOUT", "CANCELLED":
		return result, &apiError{Code: result.Code, Message: "answer finished with status " + result.Status}
	}
	return result, nil
}

func newRequestID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("mcp-%d", time.Now().UnixNano())
	}
	return "mcp-" + hex.EncodeToString(raw[:])
}
