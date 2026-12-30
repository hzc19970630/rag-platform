package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"testing"

	configassets "github.com/hzc19970630/rag-platform/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type stubBackend struct {
	identity       IdentityInfo
	idErr          error
	failErr        error
	lastSearch     SearchParams
	lastUpload     UploadDocumentParams
	lastACL        SetFolderACLParams
	kbSummaries    []KnowledgeBaseSummary
	docKBID        string
	uploadCalls    int
	folderCalls    int
	moveCalls      int
	tagCreateCalls int
	tagCalls       int
	untagCalls     int
	aclCalls       int
}

func (b *stubBackend) LoadIdentity(context.Context) (IdentityInfo, error) {
	if b.idErr != nil {
		return IdentityInfo{}, b.idErr
	}
	return b.identity, nil
}
func (b *stubBackend) ListKnowledgeBases(context.Context) (any, []KnowledgeBaseSummary, error) {
	if b.failErr != nil {
		return nil, nil, b.failErr
	}
	items := b.kbSummaries
	if items == nil {
		items = []KnowledgeBaseSummary{{ID: "kb-1", Name: "KB 1"}, {ID: "kb-2", Name: "KB 2", Description: "Finance"}}
	}
	return map[string]any{"items": items}, items, nil
}
func (b *stubBackend) GetKnowledgeBase(_ context.Context, kbID string) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	if kbID == "missing" {
		return nil, ErrNotFound
	}
	return map[string]any{"id": kbID}, nil
}
func (b *stubBackend) CountKnowledgeBaseDocuments(context.Context, string) (int, bool, error) {
	if b.failErr != nil {
		return 0, false, b.failErr
	}
	return 2, false, nil
}
func (b *stubBackend) ListDocuments(context.Context, string, string, int) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	return map[string]any{"items": []any{}}, nil
}
func (b *stubBackend) ListFolders(_ context.Context, kbID string) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	return map[string]any{"items": []any{map[string]any{"id": "fld-1", "knowledgeBaseId": kbID}}}, nil
}
func (b *stubBackend) ListTags(_ context.Context, kbID string) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	return map[string]any{"items": []any{map[string]any{"id": "tag-1", "knowledgeBaseId": kbID}}}, nil
}
func (b *stubBackend) GetDocument(_ context.Context, docID string) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	if docID == "missing" {
		return nil, &StatusError{Status: 404, Code: "not_found", Message: "missing"}
	}
	kbID := b.docKBID
	if kbID == "" {
		kbID = "kb-1"
	}
	return map[string]any{"document": map[string]any{"id": docID, "knowledgeBaseId": kbID}}, nil
}
func (b *stubBackend) GetDocumentContent(_ context.Context, docID string) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	return map[string]any{"documentId": docID, "blocks": []any{}}, nil
}
func (b *stubBackend) GetDocumentStatus(_ context.Context, docID string) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	return map[string]any{"documentId": docID, "status": "EVIDENCE_READY"}, nil
}
func (b *stubBackend) Search(_ context.Context, req SearchParams) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	b.lastSearch = req
	return map[string]any{"items": []any{}, "knowledgeBaseCounts": map[string]int{"kb-1": 1, "kb-2": 1}}, nil
}
func (b *stubBackend) Ask(_ context.Context, req AskParams) (AskResult, error) {
	if b.failErr != nil {
		return AskResult{}, b.failErr
	}
	return AskResult{SessionID: "ses-1", RequestID: "req-1", Content: "ok", Status: "COMPLETED"}, nil
}
func (b *stubBackend) GetCitation(_ context.Context, chunkID string) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	return map[string]any{"id": chunkID}, nil
}
func (b *stubBackend) ListTables(context.Context, string) ([]map[string]any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	return []map[string]any{{"id": "tbl-1", "sheet": "Summary"}}, nil
}
func (b *stubBackend) QueryTable(context.Context, string, string, string) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	return map[string]any{"rows": []any{}}, nil
}
func (b *stubBackend) UploadDocument(_ context.Context, req UploadDocumentParams) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	b.uploadCalls++
	b.lastUpload = req
	return map[string]any{"document": map[string]any{"id": "doc-new", "filename": req.Filename}}, nil
}
func (b *stubBackend) CreateFolder(_ context.Context, kbID, name, parentID string) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	b.folderCalls++
	return map[string]any{"id": "fld-new", "knowledgeBaseId": kbID, "name": name, "parentId": parentID}, nil
}
func (b *stubBackend) MoveDocuments(_ context.Context, kbID string, docIDs []string, folderID string) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	b.moveCalls++
	return map[string]any{"items": docIDs, "folderId": folderID}, nil
}
func (b *stubBackend) CreateTag(_ context.Context, kbID, name string) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	b.tagCreateCalls++
	return map[string]any{"id": "tag-new", "knowledgeBaseId": kbID, "name": name}, nil
}
func (b *stubBackend) TagDocuments(_ context.Context, kbID string, docIDs, tagIDs []string) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	b.tagCalls++
	return map[string]any{"items": docIDs, "tagIds": tagIDs}, nil
}
func (b *stubBackend) UntagDocuments(_ context.Context, kbID string, docIDs, tagIDs []string) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	b.untagCalls++
	return map[string]any{"items": docIDs, "tagIds": tagIDs}, nil
}
func (b *stubBackend) SetFolderACL(_ context.Context, req SetFolderACLParams) (any, error) {
	if b.failErr != nil {
		return nil, b.failErr
	}
	b.aclCalls++
	b.lastACL = req
	return map[string]any{"folderId": req.FolderID, "userId": req.UserID, "role": req.Role, "removed": req.Remove}, nil
}

func loadEmbeddedPrompts(t *testing.T) *prompts.Registry {
	t.Helper()
	sub, err := fs.Sub(configassets.PromptTemplates, "prompt_templates")
	if err != nil {
		t.Fatalf("fs.Sub: %v", err)
	}
	reg, err := prompts.LoadFS(sub)
	if err != nil {
		t.Fatalf("prompts.LoadFS: %v", err)
	}
	return reg
}

func connectInMemory(t *testing.T, backend Backend, hooks Hooks) *mcp.ClientSession {
	t.Helper()
	server := New(backend, loadEmbeddedPrompts(t), hooks)
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0"}, nil)
	ct, st := mcp.NewInMemoryTransports()
	if _, err := server.Connect(context.Background(), st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	sess, err := client.Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func decodeToolJSON(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	var out map[string]any
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			_ = json.Unmarshal([]byte(tc.Text), &out)
		}
	}
	return out
}

func TestWriteToolsHiddenAndDeniedUnlessFullyAuthorized(t *testing.T) {
	deniedTools := []string{}
	backend := &stubBackend{
		identity: IdentityInfo{
			Available:         true,
			CredentialType:    "api_key",
			Capabilities:      []string{"knowledge_base:read", "knowledge_base:write", "chat"},
			ScopeKBIDs:        []string{"kb-1"},
			WriteToolsEnabled: true, // missing mcp:write on key!
		},
	}
	sess := connectInMemory(t, backend, Hooks{
		OnDenied: func(_ context.Context, tool string) { deniedTools = append(deniedTools, tool) },
	})

	listed, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tool := range listed.Tools {
		if mcptools.IsWriteTool(tool.Name) {
			t.Fatalf("write tool %q must not be advertised without mcp:write", tool.Name)
		}
	}
	res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      mcptools.UploadDocument,
		Arguments: map[string]any{"filename": "note.md", "content": "hi", "confirm": true},
	})
	if err != nil {
		t.Fatalf("CallTool transport err: %v", err)
	}
	if !res.IsError || backend.uploadCalls != 0 {
		t.Fatalf("expected denied write tool, got isError=%v uploadCalls=%d", res.IsError, backend.uploadCalls)
	}
	if len(deniedTools) != 1 || deniedTools[0] != mcptools.UploadDocument {
		t.Fatalf("deniedTools = %v, want [upload_document]", deniedTools)
	}

	// Also verify denial messages across all write-gate failure modes.
	if !strings.Contains(writeToolDeniedMessage(mcptools.UploadDocument, IdentityInfo{WriteToolsEnabled: false}), "MCP_WRITE_TOOLS_ENABLED") {
		t.Fatal("expected disabled switch hint")
	}
	if !strings.Contains(writeToolDeniedMessage(mcptools.SetFolderACL, IdentityInfo{WriteToolsEnabled: true, CredentialType: "api_key", Capabilities: []string{mcptools.CapabilityWrite}}), "knowledge_base:manage_members") {
		t.Fatal("expected missing business capability hint")
	}
	if !strings.Contains(writeToolDeniedMessage(mcptools.UploadDocument, IdentityInfo{WriteToolsEnabled: true, CredentialType: "api_key", Capabilities: []string{mcptools.CapabilityWrite, "knowledge_base:write"}}), "not allowed") {
		t.Fatal("expected allowlist denial hint")
	}
}

func TestReadToolsResourcesPromptsAndValidationErrors(t *testing.T) {
	invocations := []InvocationEvent{}
	backend := &stubBackend{
		identity: IdentityInfo{
			Available:      true,
			CredentialType: "api_key",
			Capabilities:   []string{"knowledge_base:read", "chat"},
			ScopeKBIDs:     []string{"kb-1"},
		},
	}
	sess := connectInMemory(t, backend, Hooks{
		BeforeCall: func(ctx context.Context, _, _ string) (context.Context, error) { return ctx, nil },
		OnInvocation: func(_ context.Context, ev InvocationEvent) {
			invocations = append(invocations, ev)
		},
	})

	// All 14 read/generate tools succeed cleanly.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{mcptools.ListKnowledgeBases, nil},
		{mcptools.ListDocuments, map[string]any{"cursor": "c1", "limit": 10}},
		{mcptools.ListFolders, nil},
		{mcptools.ListTags, nil},
		{mcptools.GetDocument, map[string]any{"documentId": "doc-1"}},
		{mcptools.GetDocumentContent, map[string]any{"documentId": "doc-1"}},
		{mcptools.GetDocumentStatus, map[string]any{"documentId": "doc-1"}},
		{mcptools.Search, map[string]any{"query": "hello", "topK": 5, "contextTokenLimit": 1000, "sessionOverride": `{"top_k":5}`}},
		{mcptools.SearchFederated, map[string]any{"query": "hello", "knowledgeBaseIds": []string{"kb-1", "kb-2"}, "tagIds": []string{"t1"}}},
		{mcptools.Ask, map[string]any{"question": "what is this?", "title": "T"}},
		{mcptools.Ask, map[string]any{"question": "follow up", "sessionId": "ses-1"}},
		{mcptools.GetCitation, map[string]any{"chunkId": "chk-1"}},
		{mcptools.ListTables, nil},
		{mcptools.TableSchema, map[string]any{"assetId": "asset://tbl-1"}},
		{mcptools.TableQuery, map[string]any{"question": "sum total", "assetId": "asset://tbl-1"}},
	} {
		res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil || res.IsError {
			t.Fatalf("read tool %s failed: err=%v res=%+v", tc.name, err, res)
		}
	}

	// Validation error branches across read tools.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{mcptools.ListDocuments, map[string]any{"limit": -1}},
		{mcptools.GetDocument, map[string]any{"documentId": ""}},
		{mcptools.GetDocument, map[string]any{"documentId": "../escape"}},
		{mcptools.GetDocumentContent, map[string]any{"documentId": ""}},
		{mcptools.GetDocumentStatus, map[string]any{"documentId": ""}},
		{mcptools.Search, map[string]any{"query": ""}},
		{mcptools.Search, map[string]any{"query": "q", "topK": 999}},
		{mcptools.Search, map[string]any{"query": "q", "contextTokenLimit": 10}},
		{mcptools.SearchFederated, map[string]any{"query": ""}},
		{mcptools.SearchFederated, map[string]any{"query": "q", "maxPerKnowledgeBase": 99}},
		{mcptools.Ask, map[string]any{"question": ""}},
		{mcptools.Ask, map[string]any{"question": "q", "sessionId": "../bad"}},
		{mcptools.GetCitation, map[string]any{"chunkId": ""}},
		{mcptools.TableSchema, map[string]any{"assetId": ""}},
		{mcptools.TableSchema, map[string]any{"assetId": "missing-tbl"}},
		{mcptools.TableQuery, map[string]any{"question": ""}},
	} {
		res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil || !res.IsError {
			t.Fatalf("expected validation error for %s(%v), got err=%v isError=%v", tc.name, tc.args, err, res != nil && res.IsError)
		}
	}

	// Resources list & read templates (valid + mismatch + not found + bad URI).
	resList, err := sess.ListResources(context.Background(), nil)
	if err != nil || len(resList.Resources) != 2 {
		t.Fatalf("ListResources = (%+v, %v), want 2", resList, err)
	}
	for _, uri := range []string{
		"rag://knowledge-bases/kb-1",
		"rag://knowledge-bases/kb-1/documents/doc-1",
		"rag://documents/doc-1/content",
	} {
		readRes, err := sess.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})
		if err != nil || len(readRes.Contents) != 1 {
			t.Fatalf("ReadResource(%s) failed: %v", uri, err)
		}
	}
	for _, badURI := range []string{
		"rag://knowledge-bases/missing",
		"rag://knowledge-bases/kb-2/documents/doc-1", // kb mismatch
		"rag://knowledge-bases/kb-1/documents/missing",
	} {
		if _, err := sess.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: badURI}); err == nil {
			t.Fatalf("ReadResource(%s) expected error", badURI)
		}
	}

	// Prompts get (valid + missing args).
	p1, err := sess.GetPrompt(context.Background(), &mcp.GetPromptParams{
		Name:      "grounded_answer",
		Arguments: map[string]string{"question": "What is the policy?"},
	})
	if err != nil || len(p1.Messages) != 1 {
		t.Fatalf("grounded_answer prompt failed: %v", err)
	}
	p2, err := sess.GetPrompt(context.Background(), &mcp.GetPromptParams{
		Name:      "evidence_review",
		Arguments: map[string]string{"question": "q", "answer": "a", "citations": "c1"},
	})
	if err != nil || len(p2.Messages) != 1 {
		t.Fatalf("evidence_review prompt failed: %v", err)
	}
	if _, err := sess.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "grounded_answer", Arguments: map[string]string{}}); err == nil {
		t.Fatal("expected error for missing question")
	}
	if _, err := sess.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "evidence_review", Arguments: map[string]string{"question": "q"}}); err == nil {
		t.Fatal("expected error for missing answer/citations")
	}

	if len(invocations) < 20 {
		t.Fatalf("expected >=20 observed invocations, got %d", len(invocations))
	}
}

func TestFederatedSearchAndControlledWriteConfirmationFlow(t *testing.T) {
	invocations := []InvocationEvent{}
	backend := &stubBackend{
		identity: IdentityInfo{
			Available:           true,
			CredentialType:      "api_key",
			Capabilities:        []string{"knowledge_base:read", "knowledge_base:write", "knowledge_base:manage_members", "chat", mcptools.CapabilityWrite},
			ScopeKBIDs:          []string{"kb-1"},
			WriteToolsEnabled:   true,
			WriteMaxUploadBytes: 1024,
		},
	}
	sess := connectInMemory(t, backend, Hooks{
		OnInvocation: func(_ context.Context, ev InvocationEvent) { invocations = append(invocations, ev) },
	})

	listed, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(listed.Tools) != 21 {
		t.Fatalf("tools count = %d, want 21", len(listed.Tools))
	}

	// Federated search forwards multi-KB options.
	res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name: mcptools.SearchFederated,
		Arguments: map[string]any{
			"query":                      "revenue policy",
			"knowledgeBaseIds":           []string{"kb-1", "kb-2"},
			"maxPerKnowledgeBase":        3,
			"dedupeAcrossKnowledgeBases": true,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("search_federated failed: %v %+v", err, res)
	}
	if len(backend.lastSearch.KnowledgeBaseIDs) != 2 || backend.lastSearch.MaxPerKnowledgeBase == nil || *backend.lastSearch.MaxPerKnowledgeBase != 3 {
		t.Fatalf("lastSearch = %+v", backend.lastSearch)
	}

	// Dry-run previews (confirm=false) for all 7 write tools must not mutate backend.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{mcptools.UploadDocument, map[string]any{"filename": "guide.md", "content": "# Hello"}},
		{mcptools.CreateFolder, map[string]any{"name": "Policies"}},
		{mcptools.MoveDocuments, map[string]any{"documentIds": []string{"doc-1"}, "folderId": "fld-1"}},
		{mcptools.CreateTag, map[string]any{"name": "finance"}},
		{mcptools.TagDocuments, map[string]any{"documentIds": []string{"doc-1"}, "tagIds": []string{"tag-1"}}},
		{mcptools.UntagDocuments, map[string]any{"documentIds": []string{"doc-1"}, "tagIds": []string{"tag-1"}}},
		{mcptools.SetFolderACL, map[string]any{"folderId": "fld-1", "userId": "user-2", "role": "viewer"}},
	} {
		previewRes, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil || previewRes.IsError {
			t.Fatalf("%s preview failed: %v %+v", tc.name, err, previewRes)
		}
		body := decodeToolJSON(t, previewRes)
		if body["requiresConfirmation"] != true || body["confirmed"] != false {
			t.Fatalf("%s preview body = %+v", tc.name, body)
		}
	}
	if backend.uploadCalls+backend.folderCalls+backend.moveCalls+backend.tagCreateCalls+backend.tagCalls+backend.untagCalls+backend.aclCalls != 0 {
		t.Fatal("dry-run previews must not invoke backend writes")
	}

	// Write tool validation errors.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{mcptools.UploadDocument, map[string]any{"filename": "", "content": "hi", "confirm": true}},
		{mcptools.UploadDocument, map[string]any{"filename": "../x.md", "content": "hi", "confirm": true}},
		{mcptools.UploadDocument, map[string]any{"filename": "script.exe", "content": "nope", "confirm": true}},
		{mcptools.UploadDocument, map[string]any{"filename": "empty.txt", "content": "   ", "confirm": true}},
		{mcptools.UploadDocument, map[string]any{"filename": "big.txt", "content": strings.Repeat("a", 2048), "confirm": true}},
		{mcptools.CreateFolder, map[string]any{"name": "", "confirm": true}},
		{mcptools.CreateTag, map[string]any{"name": "", "confirm": true}},
		{mcptools.MoveDocuments, map[string]any{"documentIds": []string{}, "confirm": true}},
		{mcptools.TagDocuments, map[string]any{"documentIds": []string{"d1"}, "tagIds": []string{}, "confirm": true}},
		{mcptools.SetFolderACL, map[string]any{"folderId": "fld-1", "userId": "u1", "action": "bogus", "confirm": true}},
		{mcptools.SetFolderACL, map[string]any{"folderId": "fld-1", "userId": "u1", "role": "owner", "confirm": true}},
	} {
		out, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil || !out.IsError {
			t.Fatalf("expected validation error for %s(%v)", tc.name, tc.args)
		}
	}

	// Confirmed write calls succeed across all 7 write tools.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{mcptools.UploadDocument, map[string]any{"filename": "guide.md", "content": "# Hello", "confirm": true}},
		{mcptools.CreateFolder, map[string]any{"name": "Policies", "confirm": true}},
		{mcptools.MoveDocuments, map[string]any{"documentIds": []string{"doc-1"}, "folderId": "fld-1", "confirm": true}},
		{mcptools.CreateTag, map[string]any{"name": "finance", "confirm": true}},
		{mcptools.TagDocuments, map[string]any{"documentIds": []string{"doc-1"}, "tagIds": []string{"tag-1"}, "confirm": true}},
		{mcptools.UntagDocuments, map[string]any{"documentIds": []string{"doc-1"}, "tagIds": []string{"tag-1"}, "confirm": true}},
		{mcptools.SetFolderACL, map[string]any{"folderId": "fld-1", "userId": "user-2", "role": "editor", "confirm": true}},
		{mcptools.SetFolderACL, map[string]any{"folderId": "fld-1", "userId": "user-2", "action": "remove", "confirm": true}},
	} {
		out, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil || out.IsError {
			t.Fatalf("confirmed %s failed: err=%v res=%+v", tc.name, err, out)
		}
	}
	if backend.uploadCalls != 1 || backend.folderCalls != 1 || backend.moveCalls != 1 || backend.tagCreateCalls != 1 || backend.tagCalls != 1 || backend.untagCalls != 1 || backend.aclCalls != 2 {
		t.Fatalf("write call counts mismatch: %+v", backend)
	}
	if len(invocations) == 0 {
		t.Fatal("expected telemetry invocations to be recorded")
	}
}

func TestAllowlistBeforeCallAndHelperEdgeCases(t *testing.T) {
	// StatusError formatting & unwrapping + CleanPathSegment + KB resolution fallbacks.
	se := &StatusError{Status: 403, Code: "forbidden", Err: errors.New("denied")}
	if se.Error() != "denied" || !errors.Is(se, se.Err) {
		t.Fatalf("StatusError unexpected: %q", se.Error())
	}
	if (&StatusError{Status: 500, Code: "boom"}).Error() == "" {
		t.Fatal("expected fallback StatusError message")
	}
	if _, ok := CleanPathSegment("../bad"); ok {
		t.Fatal("expected traversal segment rejected")
	}
	if _, ok := CleanPathSegment("a\x00b"); ok {
		t.Fatal("expected control char rejected")
	}
	if resourceTelemetryLabel("rag://knowledge-bases/kb-1") != mcptools.TelemetryResourceKnowledgeBase ||
		resourceTelemetryLabel("rag://documents/d1/content") != mcptools.TelemetryResourceContent {
		t.Fatal("resourceTelemetryLabel mismatch")
	}

	// Allowlist blocks read tool + resources/list returns empty when list_knowledge_bases disallowed.
	backend := &stubBackend{
		identity: IdentityInfo{
			Available:       true,
			CredentialType:  "api_key",
			Capabilities:    []string{"knowledge_base:read"},
			AllowedMCPTools: []string{mcptools.Search},
			ScopeKBIDs:      []string{"kb-1", "kb-2"},
			DefaultKBID:     "kb-1",
		},
	}
	sess := connectInMemory(t, backend, Hooks{})
	listed, err := sess.ListTools(context.Background(), nil)
	if err != nil || len(listed.Tools) != 1 || listed.Tools[0].Name != mcptools.Search {
		t.Fatalf("filtered tools = %+v, err=%v", listed, err)
	}
	deniedRes, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: mcptools.ListDocuments})
	if err != nil || !deniedRes.IsError {
		t.Fatalf("expected allowlist denial on list_documents, got %v %+v", err, deniedRes)
	}
	resList, err := sess.ListResources(context.Background(), nil)
	if err != nil || len(resList.Resources) != 0 {
		t.Fatalf("expected empty resources/list when list_knowledge_bases disallowed, got %+v %v", resList, err)
	}

	// Fallback KB resolution when IdentityInfo.Available is false.
	fallbackBackend := &stubBackend{
		identity:    IdentityInfo{Available: false},
		kbSummaries: []KnowledgeBaseSummary{{ID: "kb-only", Name: "Only"}},
	}
	if kb, err := resolveKnowledgeBaseID(context.Background(), fallbackBackend, ""); err != nil || kb != "kb-only" {
		t.Fatalf("fallback single KB = (%q, %v)", kb, err)
	}
	fallbackBackend.kbSummaries = []KnowledgeBaseSummary{{ID: "kb-1"}, {ID: "kb-2"}}
	if _, err := resolveKnowledgeBaseID(context.Background(), fallbackBackend, ""); err == nil {
		t.Fatal("expected error for multiple KBs without default")
	}
	fallbackBackend.kbSummaries = []KnowledgeBaseSummary{}
	if _, err := resolveKnowledgeBaseID(context.Background(), fallbackBackend, ""); err == nil {
		t.Fatal("expected error for zero KBs")
	}
}

func TestResourcesReadEnforcesAPIKeyMCPToolAllowlist(t *testing.T) {
	denied := []string{}
	invocations := []InvocationEvent{}
	searchOnlyBackend := &stubBackend{
		identity: IdentityInfo{
			Available:       true,
			CredentialType:  "api_key",
			Capabilities:    []string{"knowledge_base:read"},
			AllowedMCPTools: []string{mcptools.Search},
			ScopeKBIDs:      []string{"kb-1"},
		},
	}
	sess := connectInMemory(t, searchOnlyBackend, Hooks{
		OnDenied:     func(_ context.Context, tool string) { denied = append(denied, tool) },
		OnInvocation: func(_ context.Context, ev InvocationEvent) { invocations = append(invocations, ev) },
	})

	// Search-only key must be denied on every rag:// resource URI template AND fail closed on unknown/unmapped URIs.
	cases := []struct {
		uri      string
		wantTool string
	}{
		{"rag://knowledge-bases/kb-1", mcptools.ListKnowledgeBases},
		{"rag://knowledge-bases/kb-1/documents/doc-1", mcptools.GetDocument},
		{"rag://documents/doc-1/content", mcptools.GetDocumentContent},
		{"rag://unknown/future-resource", mcptools.TelemetryResourceDocument},
		{"rag://documents/doc-1/content?bypass=1", mcptools.TelemetryResourceDocument},
	}
	for _, tc := range cases {
		if _, err := sess.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: tc.uri}); err == nil {
			t.Fatalf("search-only key must be denied reading %s", tc.uri)
		}
	}
	if len(denied) != len(cases) {
		t.Fatalf("denied tools = %v, want %d denials", denied, len(cases))
	}
	for i, tc := range cases {
		if denied[i] != tc.wantTool {
			t.Fatalf("denied[%d] = %q, want %q", i, denied[i], tc.wantTool)
		}
	}
	for _, ev := range invocations {
		if ev.StatusCode != 403 || ev.ErrorCode != "forbidden" {
			t.Fatalf("expected 403 forbidden telemetry for denied resource read, got %+v", ev)
		}
	}

	// Key with get_document may read document metadata resource, but NOT document content or KB summary.
	docMetaBackend := &stubBackend{
		identity: IdentityInfo{
			Available:       true,
			CredentialType:  "api_key",
			Capabilities:    []string{"knowledge_base:read"},
			AllowedMCPTools: []string{mcptools.GetDocument},
			ScopeKBIDs:      []string{"kb-1"},
		},
	}
	docMetaSess := connectInMemory(t, docMetaBackend, Hooks{})
	if res, err := docMetaSess.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "rag://knowledge-bases/kb-1/documents/doc-1"}); err != nil || len(res.Contents) != 1 {
		t.Fatalf("get_document key should read doc metadata resource: res=%+v err=%v", res, err)
	}
	if _, err := docMetaSess.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "rag://documents/doc-1/content"}); err == nil {
		t.Fatal("get_document-only key must not read document content resource")
	}
	if _, err := docMetaSess.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "rag://knowledge-bases/kb-1"}); err == nil {
		t.Fatal("get_document-only key must not read knowledge base summary resource")
	}

	// Key with get_document_content may read document content resource, but NOT document metadata.
	contentBackend := &stubBackend{
		identity: IdentityInfo{
			Available:       true,
			CredentialType:  "api_key",
			Capabilities:    []string{"knowledge_base:read"},
			AllowedMCPTools: []string{mcptools.GetDocumentContent},
			ScopeKBIDs:      []string{"kb-1"},
		},
	}
	contentSess := connectInMemory(t, contentBackend, Hooks{})
	if res, err := contentSess.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "rag://documents/doc-1/content"}); err != nil || len(res.Contents) != 1 {
		t.Fatalf("get_document_content key should read doc content resource: res=%+v err=%v", res, err)
	}
	if _, err := contentSess.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "rag://knowledge-bases/kb-1/documents/doc-1"}); err == nil {
		t.Fatal("get_document_content-only key must not read doc metadata resource")
	}
}
