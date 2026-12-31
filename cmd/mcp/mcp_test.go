package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/transport/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type requestLog struct {
	mu             sync.Mutex
	requests       []string
	auth           []string
	mcpTools       []string
	mcpClients     []string
	lastSearchBody map[string]any
}

func (l *requestLog) record(r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests = append(l.requests, r.Method+" "+r.URL.Path)
	l.auth = append(l.auth, r.Header.Get("Authorization"))
	l.mcpTools = append(l.mcpTools, r.Header.Get("X-MCP-Tool"))
	l.mcpClients = append(l.mcpClients, r.Header.Get("X-MCP-Client"))
}

func (l *requestLog) has(entry string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, seen := range l.requests {
		if seen == entry {
			return true
		}
	}
	return false
}

func newTestAPIWithKBs(t *testing.T, kbsJSON string) (*httptest.Server, *requestLog) {
	t.Helper()
	log := &requestLog{}
	mux := http.NewServeMux()
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		log.record(r)
		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":"unauthenticated","message":"bad key"}`)
			return false
		}
		return true
	}
	mux.HandleFunc("/api/v1/knowledge-bases", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, kbsJSON)
	})
	mux.HandleFunc("/api/v1/knowledge-bases/kb1", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"kb1","name":"KB One","description":"Dev KB"}`)
	})
	mux.HandleFunc("/api/v1/knowledge-bases/kb-forbidden", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":"forbidden","message":"knowledge base is outside the API key scope"}`)
	})
	mux.HandleFunc("/api/v1/search", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		var raw map[string]any
		_ = json.NewDecoder(r.Body).Decode(&raw)
		log.mu.Lock()
		log.lastSearchBody = raw
		log.mu.Unlock()
		kbID, _ := raw["knowledgeBaseId"].(string)
		w.Header().Set("Content-Type", "application/json")
		if kbID == "kb-forbidden" {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":"forbidden","message":"knowledge base is outside the API key scope"}`)
			return
		}
		fmt.Fprint(w, `{"schemaVersion":"EvidenceSetV1","query":"q","items":[{"chunkId":"c1","documentId":"d1","knowledgeBaseId":"kb1","content":"hello","headingPath":"H","sourcePath":"doc.md"}]}`)
	})
	mux.HandleFunc("/api/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":"s1","knowledgeBaseId":"kb1"}`)
	})
	mux.HandleFunc("/api/v1/sessions/s1/messages", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sse("answer", "req-1:1", `{"request_id":"req-1","sequence":1,"type":"answer","data":{"content":"answer text","citations":[{"chunkId":"c1"}],"status":"COMPLETED"}}`))
		fmt.Fprint(w, sse("complete", "req-1:2", `{"request_id":"req-1","sequence":2,"type":"complete","data":{"status":"COMPLETED"}}`))
	})
	mux.HandleFunc("/api/v1/requests/req-1/events", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if r.URL.Query().Get("after") == "1" {
			fmt.Fprint(w, sse("answer", "req-1:1", `{"request_id":"req-1","sequence":1,"type":"answer","data":{"content":"resumed answer","citations":[],"status":"COMPLETED"}}`))
			fmt.Fprint(w, sse("complete", "req-1:2", `{"request_id":"req-1","sequence":2,"type":"complete","data":{"status":"COMPLETED"}}`))
			return
		}
		fmt.Fprint(w, sse("complete", "req-1:2", `{"request_id":"req-1","sequence":2,"type":"complete","data":{"status":"COMPLETED"}}`))
	})
	mux.HandleFunc("/api/v1/chunks/c1", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"chunkId":"c1","documentId":"d1","content":"hello","headingPath":"H","sourcePath":"doc.md"}`)
	})
	mux.HandleFunc("/api/v1/documents/d1/status", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"document":{"id":"d1","status":"EVIDENCE_READY"},"contentReady":true}`)
	})
	mux.HandleFunc("/api/v1/knowledge-bases/kb1/documents", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"schemaVersion":"DocumentPageV1","knowledgeBaseId":"kb1","items":[{"document":{"id":"d1","knowledgeBaseId":"kb1","filename":"doc.md","mimeType":"text/markdown","status":"EVIDENCE_READY"},"version":{"id":"v1","version":1,"status":"EVIDENCE_READY"},"contentReady":true,"previewable":true}],"nextCursor":"next","echoCursor":%q,"echoLimit":%q}`,
			r.URL.Query().Get("cursor"), r.URL.Query().Get("limit"))
	})
	mux.HandleFunc("/api/v1/knowledge-bases/kb-forbidden/documents", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":"forbidden","message":"knowledge base is outside the API key scope"}`)
	})
	mux.HandleFunc("/api/v1/documents/d1", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"document":{"id":"d1","knowledgeBaseId":"kb1","filename":"doc.md","status":"EVIDENCE_READY"},"version":{"id":"v1","version":1,"status":"EVIDENCE_READY"},"pipeline":{"status":"EVIDENCE_READY"},"stages":[]}`)
	})
	mux.HandleFunc("/api/v1/documents/d1/content", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"schemaVersion":"DocumentPreviewV1","documentId":"d1","versionId":"v1","knowledgeBaseId":"kb1","filename":"doc.md","status":"EVIDENCE_READY","blocks":[{"blockId":"b1","kind":"paragraph","text":"hello","headingPath":"H","pageNumber":1,"sourcePath":"doc.md"}]}`)
	})
	mux.HandleFunc("/api/v1/documents/d-otherkb", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"document":{"id":"d-otherkb","knowledgeBaseId":"kb2","filename":"other.md","status":"EVIDENCE_READY"}}`)
	})
	mux.HandleFunc("/api/v1/documents/d-notready/content", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"error":"not_ready","message":"document is still processing"}`)
	})
	mux.HandleFunc("/api/v1/documents/d-forbidden/content", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":"forbidden","message":"outside API key scope"}`)
	})
	mux.HandleFunc("/api/v1/documents/d-missing/content", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"not_found","message":"document deleted"}`)
	})
	return httptest.NewServer(mux), log
}

func newTestAPI(t *testing.T) (*httptest.Server, *requestLog) {
	return newTestAPIWithKBs(t, `{"items":[{"id":"kb1","name":"KB One","description":"Dev KB"}]}`)
}

func sse(eventType, id, data string) string {
	return fmt.Sprintf("event: %s\nid: %s\ndata: %s\n\n", eventType, id, data)
}

func connectTestClient(t *testing.T, api *apiClient) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	registry, err := loadPromptRegistry("")
	if err != nil {
		t.Fatalf("load prompts: %v", err)
	}
	server := newMCPServer(api, registry)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	go func() {
		_ = server.Run(ctx, serverTransport)
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	var output map[string]any
	for _, content := range result.Content {
		text, ok := content.(*mcp.TextContent)
		if !ok {
			continue
		}
		_ = json.Unmarshal([]byte(text.Text), &output)
	}
	return result, output
}

func TestSearchForwardsAPIKeyAndReturnsEvidence(t *testing.T) {
	server, log := newTestAPI(t)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))
	result, output := callTool(t, session, "search", map[string]any{"query": "hello", "knowledgeBaseId": "kb1"})
	if result.IsError {
		t.Fatalf("search returned tool error")
	}
	evidence, _ := output["evidence"].(map[string]any)
	items, _ := evidence["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %v", evidence["items"])
	}
	if log.auth[0] != "Bearer test-key" {
		t.Fatalf("authorization header = %q", log.auth[0])
	}
}

func TestSearchRejectsOutOfScopeKnowledgeBase(t *testing.T) {
	server, _ := newTestAPI(t)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))
	result, _ := callTool(t, session, "search", map[string]any{"query": "hello", "knowledgeBaseId": "kb-forbidden"})
	if !result.IsError {
		t.Fatalf("out-of-scope search must be a tool error")
	}
}

func TestAskStreamsAnswerAndCitations(t *testing.T) {
	server, log := newTestAPI(t)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))
	result, output := callTool(t, session, "ask", map[string]any{"sessionId": "s1", "question": "hello", "requestId": "req-1"})
	if result.IsError {
		t.Fatalf("ask returned tool error")
	}
	if output["content"] != "answer text" || output["status"] != "COMPLETED" {
		t.Fatalf("ask output = %v", output)
	}
	citations, _ := output["citations"].([]any)
	if len(citations) != 1 {
		t.Fatalf("citations = %v", output["citations"])
	}
	if log.has("POST /api/v1/sessions") {
		t.Fatalf("ask with sessionId must not create a new session")
	}
}

func TestAskCreatesSessionWhenAbsent(t *testing.T) {
	server, log := newTestAPI(t)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))
	result, output := callTool(t, session, "ask", map[string]any{"knowledgeBaseId": "kb1", "question": "hello", "requestId": "req-1"})
	if result.IsError {
		t.Fatalf("ask returned tool error")
	}
	if output["sessionId"] != "s1" {
		t.Fatalf("sessionId = %v", output["sessionId"])
	}
	if !log.has("POST /api/v1/sessions") {
		t.Fatalf("expected session creation")
	}
}

func TestGetCitationAndDocumentStatus(t *testing.T) {
	server, _ := newTestAPI(t)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))
	result, output := callTool(t, session, "get_citation", map[string]any{"chunkId": "c1"})
	if result.IsError {
		t.Fatalf("citation returned tool error")
	}
	chunk, _ := output["chunk"].(map[string]any)
	if chunk["documentId"] != "d1" || chunk["content"] != "hello" {
		t.Fatalf("chunk = %v", chunk)
	}
	result, output = callTool(t, session, "get_document_status", map[string]any{"documentId": "d1"})
	if result.IsError {
		t.Fatalf("status returned tool error")
	}
	status, _ := output["documentStatus"].(map[string]any)
	if status["contentReady"] != true {
		t.Fatalf("status = %v", status)
	}
}

func TestListKnowledgeBases(t *testing.T) {
	server, _ := newTestAPI(t)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))
	result, output := callTool(t, session, "list_knowledge_bases", map[string]any{})
	if result.IsError {
		t.Fatalf("list returned tool error")
	}
	list, _ := output["knowledgeBases"].(map[string]any)
	items, _ := list["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("knowledge bases = %v", list)
	}
}

func TestListDocumentsForwardsPaginationAndScope(t *testing.T) {
	server, log := newTestAPI(t)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))
	result, output := callTool(t, session, "list_documents", map[string]any{
		"knowledgeBaseId": "kb1",
		"cursor":          "next",
		"limit":           5,
	})
	if result.IsError {
		t.Fatalf("list_documents returned tool error")
	}
	page, _ := output["documentPage"].(map[string]any)
	items, _ := page["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("documents = %v", page)
	}
	if page["echoCursor"] != "next" || page["echoLimit"] != "5" {
		t.Fatalf("pagination was not forwarded: cursor=%v limit=%v", page["echoCursor"], page["echoLimit"])
	}
	if log.auth[0] != "Bearer test-key" {
		t.Fatalf("authorization header = %q", log.auth[0])
	}
}

func TestListDocumentsRejectsOutOfScopeKnowledgeBase(t *testing.T) {
	server, _ := newTestAPI(t)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))
	result, _ := callTool(t, session, "list_documents", map[string]any{"knowledgeBaseId": "kb-forbidden"})
	if !result.IsError {
		t.Fatalf("out-of-scope list_documents must be a tool error")
	}
}

func TestGetDocumentAndContent(t *testing.T) {
	server, _ := newTestAPI(t)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))

	result, output := callTool(t, session, "get_document", map[string]any{"documentId": "d1"})
	if result.IsError {
		t.Fatalf("get_document returned tool error")
	}
	detail, _ := output["document"].(map[string]any)
	document, _ := detail["document"].(map[string]any)
	if document["filename"] != "doc.md" {
		t.Fatalf("document = %v", detail)
	}

	result, output = callTool(t, session, "get_document_content", map[string]any{"documentId": "d1"})
	if result.IsError {
		t.Fatalf("get_document_content returned tool error")
	}
	content, _ := output["content"].(map[string]any)
	blocks, _ := content["blocks"].([]any)
	if len(blocks) != 1 {
		t.Fatalf("content blocks = %v", content)
	}
}

func TestDocumentToolsRequireIDs(t *testing.T) {
	server, _ := newTestAPI(t)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))
	for _, tool := range []string{"get_document", "get_document_content"} {
		result, _ := callTool(t, session, tool, map[string]any{})
		if !result.IsError {
			t.Fatalf("%s with no id must be a tool error", tool)
		}
	}
}

func TestSearchExplicitTopKAndContextTokenLimitAndTelemetry(t *testing.T) {
	server, log := newTestAPI(t)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))

	result, _ := callTool(t, session, "search", map[string]any{
		"query":             "hello",
		"topK":              15,
		"contextTokenLimit": 2400,
	})
	if result.IsError {
		t.Fatalf("search with topK/contextTokenLimit returned error")
	}
	if log.lastSearchBody["knowledgeBaseId"] != "kb1" {
		t.Fatalf("single-KB search omitted knowledgeBaseId, got %v", log.lastSearchBody["knowledgeBaseId"])
	}
	if log.lastSearchBody["topK"] != float64(15) || log.lastSearchBody["contextTokenLimit"] != float64(2400) {
		t.Fatalf("forwarded search params = %+v", log.lastSearchBody)
	}
	foundTool := false
	foundClient := false
	for index := range log.mcpTools {
		if log.mcpTools[index] == "search" {
			foundTool = true
		}
		if log.mcpClients[index] == "test-client/test" {
			foundClient = true
		}
	}
	if !foundTool || !foundClient {
		t.Fatalf("missing telemetry headers tools=%v clients=%v", log.mcpTools, log.mcpClients)
	}

	for _, invalid := range []map[string]any{
		{"query": "hello", "topK": 0},
		{"query": "hello", "topK": 51},
		{"query": "hello", "contextTokenLimit": 499},
		{"query": "hello", "contextTokenLimit": 8001},
	} {
		bad, _ := callTool(t, session, "search", invalid)
		if !bad.IsError {
			t.Fatalf("expected invalid bounds %+v to fail", invalid)
		}
	}
}

func TestDefaultKnowledgeBaseSingleAndMultiKB(t *testing.T) {
	singleSrv, _ := newTestAPI(t)
	defer singleSrv.Close()
	single := connectTestClient(t, newAPIClient(singleSrv.URL+"/api/v1", "test-key", 10*time.Second))
	if res, _ := callTool(t, single, "list_documents", map[string]any{}); res.IsError {
		t.Fatal("single-KB list_documents without knowledgeBaseId should succeed")
	}
	if res, out := callTool(t, single, "ask", map[string]any{"question": "hello", "requestId": "req-1"}); res.IsError || out["sessionId"] != "s1" {
		t.Fatalf("single-KB ask without knowledgeBaseId failed: res=%v out=%v", res, out)
	}

	multiSrv, _ := newTestAPIWithKBs(t, `{"items":[{"id":"kb1","name":"KB1"},{"id":"kb2","name":"KB2"}]}`)
	defer multiSrv.Close()
	multiNoDefault := connectTestClient(t, newAPIClient(multiSrv.URL+"/api/v1", "test-key", 10*time.Second))
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"list_documents", map[string]any{}},
		{"search", map[string]any{"query": "hello"}},
		{"ask", map[string]any{"question": "hello"}},
	} {
		res, _ := callTool(t, multiNoDefault, tc.name, tc.args)
		if !res.IsError {
			t.Fatalf("multi-KB %s omitting knowledgeBaseId without default must fail", tc.name)
		}
	}

	multiWithDefault := connectTestClient(t, newAPIClientWithDefault(multiSrv.URL+"/api/v1", "test-key", "kb1", 10*time.Second))
	if res, _ := callTool(t, multiWithDefault, "list_documents", map[string]any{}); res.IsError {
		t.Fatal("multi-KB with RAG_DEFAULT_KNOWLEDGE_BASE_ID must allow omitting knowledgeBaseId")
	}
}

func TestMCPResourcesListAndReadAuthorization(t *testing.T) {
	server, _ := newTestAPI(t)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	listed, err := session.ListResources(ctx, nil)
	if err != nil {
		t.Fatalf("ListResources: %v", err)
	}
	if len(listed.Resources) != 1 || listed.Resources[0].URI != "rag://knowledge-bases/kb1" {
		t.Fatalf("ListResources = %+v, want only kb1 root", listed.Resources)
	}

	for _, uri := range []string{
		"rag://knowledge-bases/kb1",
		"rag://knowledge-bases/kb1/documents/d1",
		"rag://documents/d1/content",
	} {
		readRes, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil || len(readRes.Contents) == 0 || readRes.Contents[0].Text == "" {
			t.Fatalf("ReadResource(%q) failed: res=%+v err=%v", uri, readRes, err)
		}
	}

	for _, blocked := range []string{
		"rag://knowledge-bases/kb-forbidden",
		"rag://knowledge-bases/kb1/documents/d-otherkb",
		"rag://documents/d-notready/content",
		"rag://documents/d-forbidden/content",
		"rag://documents/d-missing/content",
		"rag://knowledge-bases/..",
		"rag://documents/..%2Fkb-forbidden/content",
		"rag://documents/d1?query=injected",
	} {
		if _, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: blocked}); err == nil {
			t.Fatalf("expected ReadResource(%q) to fail", blocked)
		}
	}
	if res, _ := callTool(t, session, "get_document", map[string]any{"documentId": "../api-keys"}); !res.IsError {
		t.Fatal("path traversal documentId must be rejected")
	}
}

func TestMCPPromptsListAndGet(t *testing.T) {
	server, _ := newTestAPI(t)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	listRes, err := session.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatalf("ListPrompts: %v", err)
	}
	names := map[string]bool{}
	for _, p := range listRes.Prompts {
		names[p.Name] = true
	}
	if !names["grounded_answer"] || !names["evidence_review"] {
		t.Fatalf("ListPrompts missing prompts: %+v", listRes.Prompts)
	}

	ga, err := session.GetPrompt(ctx, &mcp.GetPromptParams{
		Name:      "grounded_answer",
		Arguments: map[string]string{"question": "What is hybrid recall?"},
	})
	if err != nil || len(ga.Messages) != 1 {
		t.Fatalf("GetPrompt(grounded_answer): res=%+v err=%v", ga, err)
	}
	text, _ := ga.Messages[0].Content.(*mcp.TextContent)
	if text == nil || text.Text == "" {
		t.Fatalf("expected rendered grounded_answer text, got %+v", ga.Messages[0].Content)
	}

	er, err := session.GetPrompt(ctx, &mcp.GetPromptParams{
		Name:      "evidence_review",
		Arguments: map[string]string{"question": "Q", "answer": "A", "citations": "[c1]"},
	})
	if err != nil || len(er.Messages) != 1 {
		t.Fatalf("GetPrompt(evidence_review): res=%+v err=%v", er, err)
	}
	if _, err := session.GetPrompt(ctx, &mcp.GetPromptParams{Name: "evidence_review", Arguments: map[string]string{"question": "Q"}}); err == nil {
		t.Fatal("evidence_review missing required args must fail")
	}
}

func TestAllowedMCPToolsFiltersListAndRejectsDisallowedCalls(t *testing.T) {
	log := &requestLog{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/me", func(w http.ResponseWriter, r *http.Request) {
		log.record(r)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"principal":{"subjectId":"u1","tenantId":"t1","credentialType":"api_key","allowedMcpTools":["search","list_documents","get_citation"]},"scope":{"knowledgeBaseIds":["kb1"]}}`)
	})
	mux.HandleFunc("/api/v1/search", func(w http.ResponseWriter, r *http.Request) {
		log.record(r)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"schemaVersion":"EvidenceSetV1","query":"q","items":[{"chunkId":"c1","documentId":"d1","knowledgeBaseId":"kb1","content":"hello"}]}`)
	})
	mux.HandleFunc("/api/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		log.record(r)
		t.Fatalf("disallowed ask tool must not reach POST /api/v1/sessions")
	})
	mux.HandleFunc("/api/v1/knowledge-bases", func(w http.ResponseWriter, r *http.Request) {
		log.record(r)
		t.Fatalf("single-KB resolution via /me should not require GET /api/v1/knowledge-bases")
	})

	server := httptest.NewServer(mux)
	defer server.Close()
	session := connectTestClient(t, newAPIClient(server.URL+"/api/v1", "test-key", 10*time.Second))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	gotNames := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		gotNames = append(gotNames, tool.Name)
	}
	if len(gotNames) != 3 {
		t.Fatalf("filtered ListTools = %v, want 3 tools", gotNames)
	}

	// Single-KB search omits knowledgeBaseId and resolves kb1 from /me scope.
	searchRes, searchOut := callTool(t, session, "search", map[string]any{"query": "hello"})
	if searchRes.IsError || searchOut["evidence"] == nil {
		t.Fatalf("allowed search failed: err=%v out=%v", searchRes.IsError, searchOut)
	}

	// resources/list succeeds with empty resource roots instead of failing 403 when list_knowledge_bases is disallowed.
	resList, err := session.ListResources(ctx, nil)
	if err != nil || len(resList.Resources) != 0 {
		t.Fatalf("restricted ListResources = (%+v, %v), want empty nil err", resList, err)
	}

	// Calling disallowed tools returns a deterministic MCP tool error without hitting backend endpoints.
	for _, disallowed := range []struct {
		name string
		args map[string]any
	}{
		{name: "ask", args: map[string]any{"knowledgeBaseId": "kb1", "question": "hello"}},
		{name: "table_query", args: map[string]any{"knowledgeBaseId": "kb1", "question": "sum"}},
		{name: "list_knowledge_bases", args: map[string]any{}},
	} {
		res, _ := callTool(t, session, disallowed.name, disallowed.args)
		if !res.IsError {
			t.Fatalf("disallowed tool %q must return IsError=true", disallowed.name)
		}
	}
}

func TestUploadDocumentSanitizesCRLFAndQuotesInFilename(t *testing.T) {
	var rawBody string
	var gotFilename string
	var gotInjectedHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reader, err := r.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if part.FormName() == "file" {
				gotFilename = part.FileName()
				gotInjectedHeader = part.Header.Get("X-Injected")
				data, _ := io.ReadAll(part)
				rawBody = string(data)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"doc-1"}`))
	}))
	defer srv.Close()

	client := newAPIClient(srv.URL+"/api/v1", "test-key", 5*time.Second)
	out, err := client.UploadDocument(context.Background(), mcpserver.UploadDocumentParams{
		KnowledgeBaseID: "kb1",
		Filename:        "report\"\r\nX-Injected: evil\n.md",
		MimeType:        "text/markdown\r\nX-Injected: bad",
		Content:         []byte("hello world"),
	})
	if err != nil {
		t.Fatalf("UploadDocument failed: %v", err)
	}
	if out == nil || rawBody != "hello world" {
		t.Fatalf("unexpected upload output=%v body=%q", out, rawBody)
	}
	if gotInjectedHeader != "" {
		t.Fatalf("CRLF header injection succeeded: X-Injected=%q", gotInjectedHeader)
	}
	if strings.ContainsAny(gotFilename, "\r\n\"") {
		t.Fatalf("sanitized filename still contains forbidden chars: %q", gotFilename)
	}
}

func TestDoJSONBoundsResponseSize(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"blob":"`))
		chunk := strings.Repeat("a", 64*1024)
		for written := 0; written < maxJSONResponseBytes+128*1024; written += len(chunk) {
			if _, err := w.Write([]byte(chunk)); err != nil {
				return
			}
		}
		_, _ = w.Write([]byte(`"}`))
	}))
	defer srv.Close()

	client := newAPIClient(srv.URL+"/api/v1", "test-key", 10*time.Second)
	var out map[string]any
	if err := client.doJSON(context.Background(), http.MethodGet, "/huge", nil, &out); err == nil {
		t.Fatal("expected doJSON to fail decoding response truncated at 16 MiB limit")
	}
}

func TestAskSSEStreamUsesStreamingClientWithoutWholeBodyTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, sse("answer", "req-slow:1", `{"request_id":"req-slow","sequence":1,"type":"answer","data":{"content":"streamed answer","citations":[],"status":"COMPLETED"}}`))
		if flusher != nil {
			flusher.Flush()
		}
		// Sleep longer than the client's short JSON timeout so a whole-body
		// http.Client.Timeout would abort the stream mid-response.
		time.Sleep(180 * time.Millisecond)
		_, _ = fmt.Fprint(w, sse("complete", "req-slow:2", `{"request_id":"req-slow","sequence":2,"type":"complete","data":{"status":"COMPLETED"}}`))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	client := newAPIClient(srv.URL+"/api/v1", "test-key", 100*time.Millisecond)
	if client.streamHTTP == nil || client.streamHTTP.Timeout != 0 {
		t.Fatalf("expected streamHTTP client with unset whole-body Timeout, got %+v", client.streamHTTP)
	}
	streamTransport, ok := client.streamHTTP.Transport.(*http.Transport)
	if !ok || streamTransport.ResponseHeaderTimeout != 100*time.Millisecond {
		t.Fatalf("expected bounded ResponseHeaderTimeout on streamHTTP transport, got %+v", client.streamHTTP.Transport)
	}

	res, err := client.Ask(context.Background(), mcpserver.AskParams{
		SessionID: "s1",
		RequestID: "req-slow",
		Question:  "long streaming question",
	})
	if err != nil {
		t.Fatalf("long-running SSE stream should not be aborted by whole-body timeout: %v", err)
	}
	if res.Content != "streamed answer" || res.Status != "COMPLETED" {
		t.Fatalf("unexpected ask result: %+v", res)
	}
}

func TestSetFolderACLSendsContractUserIDAndLoadIdentityHonors60sTTL(t *testing.T) {
	var rawACLPayload map[string]any
	var boundACL contract.FolderACLUpsertRequest
	meCalls := 0
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/folders/fld-1/acl":
			bodyBytes, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(bodyBytes, &rawACLPayload)
			_ = json.Unmarshal(bodyBytes, &boundACL)
			if strings.TrimSpace(boundACL.UserID) == "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_request","message":"user_id is required"}`))
				return
			}
			_, _ = w.Write([]byte(`{"folderId":"fld-1","userId":"user-42","role":"editor"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/me":
			mu.Lock()
			meCalls++
			callNum := meCalls
			mu.Unlock()
			tools := `["search"]`
			if callNum >= 2 {
				tools = `["search","list_documents"]`
			}
			fmt.Fprintf(w, `{"principal":{"credentialType":"api_key","allowedMcpTools":%s},"scope":{"knowledgeBaseIds":["kb1"]}}`, tools)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	client := newAPIClient(srv.URL+"/api/v1", "test-key", 5*time.Second)
	client.now = func() time.Time { return now }

	// 1. SetFolderACL sends typed contract.FolderACLUpsertRequest ("user_id", NOT "userId").
	out, err := client.SetFolderACL(context.Background(), mcpserver.SetFolderACLParams{
		FolderID: "fld-1",
		UserID:   "user-42",
		Role:     "editor",
	})
	if err != nil {
		t.Fatalf("SetFolderACL failed: %v", err)
	}
	if out == nil || boundACL.UserID != "user-42" || boundACL.Role != "editor" {
		t.Fatalf("SetFolderACL bound request = %+v out=%v", boundACL, out)
	}
	if _, hasCamel := rawACLPayload["userId"]; hasCamel {
		t.Fatalf("SetFolderACL must send user_id (not camelCase userId): %v", rawACLPayload)
	}
	if rawACLPayload["user_id"] != "user-42" {
		t.Fatalf("SetFolderACL payload missing user_id: %v", rawACLPayload)
	}

	// 2. LoadIdentity caches /me for 60s, then refreshes after TTL expires.
	id1, err := client.LoadIdentity(context.Background())
	if err != nil {
		t.Fatalf("first LoadIdentity: %v", err)
	}
	if len(id1.AllowedMCPTools) != 1 || id1.AllowedMCPTools[0] != "search" {
		t.Fatalf("first LoadIdentity tools = %v, want [search]", id1.AllowedMCPTools)
	}

	// Advance 30s -> still cached (no second /me call).
	now = now.Add(30 * time.Second)
	id2, err := client.LoadIdentity(context.Background())
	if err != nil {
		t.Fatalf("cached LoadIdentity: %v", err)
	}
	if meCalls != 1 || len(id2.AllowedMCPTools) != 1 {
		t.Fatalf("expected cached /me within 60s, calls=%d tools=%v", meCalls, id2.AllowedMCPTools)
	}

	// Advance past 60s -> re-fetches /me and observes updated allowed tools.
	now = now.Add(31 * time.Second)
	id3, err := client.LoadIdentity(context.Background())
	if err != nil {
		t.Fatalf("refreshed LoadIdentity: %v", err)
	}
	if meCalls != 2 || len(id3.AllowedMCPTools) != 2 {
		t.Fatalf("expected /me refresh after 60s TTL, calls=%d tools=%v", meCalls, id3.AllowedMCPTools)
	}
}

func TestStreamEventsFollowsWHATWGSingleLeadingSpaceStripping(t *testing.T) {
	// Direct WHATWG EventSource field-value tests: strip at most ONE leading U+0020 space,
	// preserving extra leading spaces, trailing spaces, and leading tabs.
	for _, tc := range []struct {
		line   string
		want   string
		wantOK bool
	}{
		{"data: hello", "hello", true},
		{"data:   hello  ", "  hello  ", true},
		{"data:hello ", "hello ", true},
		{"data:\thello", "\thello", true},
		{"data:", "", true},
		{"data: ", "", true},
		{"data:  ", " ", true},
		{"data", "", true},
		{"event: answer", "", false},
	} {
		got, ok := parseSSEDataLine(tc.line)
		if ok != tc.wantOK || got != tc.want {
			t.Fatalf("parseSSEDataLine(%q) = (%q, %v), want (%q, %v)", tc.line, got, ok, tc.want, tc.wantOK)
		}
	}

	// End-to-end multi-line SSE stream with indented JSON and no-space data: line.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w,
			"event: answer\n"+
				"data: {\"request_id\":\"req-sse\",\"sequence\":1,\"type\":\"answer\",\n"+
				"data:   \"data\":{\"content\":\"  spaced  \",\"status\":\"COMPLETED\"}}\n\n"+
				"data:{\"request_id\":\"req-sse\",\"sequence\":2,\"type\":\"complete\",\"data\":{\"status\":\"COMPLETED\"}}\n\n",
		)
	}))
	defer srv.Close()

	client := newAPIClient(srv.URL+"/api/v1", "test-key", 5*time.Second)
	var events []streamEvent
	if err := client.streamEvents(context.Background(), http.MethodGet, "/events", nil, func(ev streamEvent) error {
		events = append(events, ev)
		return nil
	}); err != nil {
		t.Fatalf("streamEvents: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2: %+v", len(events), events)
	}
	if got := events[0].Data["content"]; got != "  spaced  " {
		t.Fatalf("SSE content = %q, want %q", got, "  spaced  ")
	}
	if events[1].Type != "complete" || events[1].Sequence != 2 {
		t.Fatalf("no-space data: event = %+v", events[1])
	}
}
