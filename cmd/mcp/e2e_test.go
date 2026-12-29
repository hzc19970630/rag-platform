//go:build e2e

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func toolErrorText(result *mcp.CallToolResult) string {
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			return text.Text
		}
	}
	return ""
}

func callToolE2E(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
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

// TestQuickstartE2E runs the MCP client against a live quickstart stack. It is
// opt-in because it needs the platform, a seeded knowledge base and an API key.
func TestQuickstartE2E(t *testing.T) {
	if os.Getenv("RAG_E2E") != "1" {
		t.Skip("set RAG_E2E=1 and RAG_API_KEY to run the live MCP test")
	}
	apiURL := os.Getenv("RAG_API_URL")
	apiKey := os.Getenv("RAG_API_KEY")
	knowledgeBaseID := os.Getenv("RAG_KNOWLEDGE_BASE_ID")
	forbiddenKB := os.Getenv("RAG_FORBIDDEN_KB")
	if apiURL == "" || apiKey == "" || knowledgeBaseID == "" || forbiddenKB == "" {
		t.Fatal("RAG_API_URL, RAG_API_KEY, RAG_KNOWLEDGE_BASE_ID and RAG_FORBIDDEN_KB are required")
	}
	session := connectTestClient(t, newAPIClient(apiURL, apiKey, 240*time.Second))

	result, output := callToolE2E(t, session, "list_knowledge_bases", map[string]any{})
	if result.IsError {
		t.Fatalf("list_knowledge_bases failed: %s", toolErrorText(result))
	}
	if output["knowledgeBases"] == nil {
		t.Fatalf("list_knowledge_bases returned no payload")
	}

	result, output = callToolE2E(t, session, "list_documents", map[string]any{"knowledgeBaseId": knowledgeBaseID})
	if result.IsError {
		t.Fatalf("list_documents failed")
	}
	page, _ := output["documentPage"].(map[string]any)
	documentItems, _ := page["items"].([]any)
	if len(documentItems) == 0 {
		t.Fatalf("list_documents returned no documents; upload examples/demo/retrieval-handbook.md to %s and rerun", knowledgeBaseID)
	}
	firstDocument, _ := documentItems[0].(map[string]any)
	documentSummary, _ := firstDocument["document"].(map[string]any)
	documentID, _ := documentSummary["id"].(string)
	if documentID == "" {
		t.Fatalf("list_documents returned no document id: %v", firstDocument)
	}

	result, output = callToolE2E(t, session, "get_document", map[string]any{"documentId": documentID})
	if result.IsError {
		t.Fatalf("get_document failed")
	}
	detail, _ := output["document"].(map[string]any)
	document, _ := detail["document"].(map[string]any)
	if document["filename"] == "" {
		t.Fatalf("get_document returned no filename: %v", detail)
	}

	result, output = callToolE2E(t, session, "get_document_content", map[string]any{"documentId": documentID})
	if result.IsError {
		t.Fatalf("get_document_content failed")
	}
	content, _ := output["content"].(map[string]any)
	blocks, _ := content["blocks"].([]any)
	if len(blocks) == 0 {
		t.Fatalf("get_document_content returned no parsed blocks: %v", content)
	}

	result, output = callToolE2E(t, session, "search", map[string]any{
		"query":           "hybrid recall",
		"knowledgeBaseId": knowledgeBaseID,
	})
	if result.IsError {
		t.Fatalf("search failed")
	}
	evidence, _ := output["evidence"].(map[string]any)
	items, _ := evidence["items"].([]any)
	if len(items) == 0 {
		t.Fatalf("search returned no evidence; upload examples/demo/retrieval-handbook.md to %s and rerun", knowledgeBaseID)
	}

	result, output = callToolE2E(t, session, "ask", map[string]any{
		"knowledgeBaseId": knowledgeBaseID,
		"question":        "What is hybrid recall?",
	})
	if result.IsError {
		t.Fatalf("ask failed")
	}
	if output["content"] == "" {
		t.Fatalf("ask returned empty content: %v", output)
	}
	citations, _ := output["citations"].([]any)
	if len(citations) == 0 {
		t.Fatalf("ask returned no citations (status=%v)", output["status"])
	}
	first, _ := citations[0].(map[string]any)
	chunkID, _ := first["chunkId"].(string)
	if chunkID == "" {
		t.Fatalf("first citation has no chunkId: %v", first)
	}

	result, output = callToolE2E(t, session, "get_citation", map[string]any{"chunkId": chunkID})
	if result.IsError {
		t.Fatalf("get_citation failed")
	}
	chunk, _ := output["chunk"].(map[string]any)
	if chunk["content"] == "" {
		t.Fatalf("citation chunk has no content: %v", chunk)
	}

	// Table tools share the agenttools registry with chat: one docx table fixture
	// must be visible, schema-readable and queryable through MCP.
	result, output = callToolE2E(t, session, "list_tables", map[string]any{"knowledgeBaseId": knowledgeBaseID})
	if result.IsError {
		t.Fatalf("list_tables failed")
	}
	tables, _ := output["tables"].([]any)
	if len(tables) == 0 {
		t.Fatalf("list_tables returned no assets; upload a docx/pptx table fixture to %s and rerun", knowledgeBaseID)
	}
	table, _ := tables[0].(map[string]any)
	assetID, _ := table["id"].(string)
	if assetID == "" {
		t.Fatalf("table asset has no id: %v", table)
	}

	result, output = callToolE2E(t, session, "table_schema", map[string]any{
		"knowledgeBaseId": knowledgeBaseID, "assetId": assetID,
	})
	if result.IsError || output["table"] == nil {
		t.Fatalf("table_schema failed: %v", output)
	}

	result, output = callToolE2E(t, session, "table_query", map[string]any{
		"knowledgeBaseId": knowledgeBaseID, "assetId": assetID, "question": "该表的金额总和是多少",
	})
	if result.IsError {
		t.Fatalf("table_query failed")
	}
	tableQuery, _ := output["tableQuery"].(map[string]any)
	tableResult, _ := tableQuery["result"].(map[string]any)
	if fmt.Sprint(tableResult["value"]) != "300" {
		t.Fatalf("table_query value = %v, want 300 (%v)", tableResult["value"], tableQuery)
	}

	result, _ = callToolE2E(t, session, "list_tables", map[string]any{"knowledgeBaseId": forbiddenKB})
	if !result.IsError {
		t.Fatalf("out-of-scope list_tables must be a tool error")
	}

	result, _ = callToolE2E(t, session, "search", map[string]any{
		"query":           "hybrid recall",
		"knowledgeBaseId": forbiddenKB,
	})
	if !result.IsError {
		t.Fatalf("out-of-scope search must be a tool error")
	}

	result, _ = callToolE2E(t, session, "list_documents", map[string]any{
		"knowledgeBaseId": forbiddenKB,
	})
	if !result.IsError {
		t.Fatalf("out-of-scope list_documents must be a tool error")
	}

	// B22-B: single-KB search omits knowledgeBaseId and forwards topK/contextTokenLimit.
	topK := 3
	ctxTokens := 1200
	result, output = callToolE2E(t, session, "search", map[string]any{
		"query":             "hybrid recall",
		"topK":              topK,
		"contextTokenLimit": ctxTokens,
	})
	if result.IsError {
		t.Fatalf("single-KB search omitting knowledgeBaseId failed")
	}
	evidence, _ = output["evidence"].(map[string]any)
	items, _ = evidence["items"].([]any)
	if len(items) == 0 || len(items) > topK {
		t.Fatalf("search topK=%d returned %d items", topK, len(items))
	}

	// B22-B: MCP Resources (list + read + out-of-scope denial).
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	listedResources, err := session.ListResources(ctx, nil)
	if err != nil || len(listedResources.Resources) == 0 {
		t.Fatalf("ListResources failed: res=%+v err=%v", listedResources, err)
	}
	for _, uri := range []string{
		fmt.Sprintf("rag://knowledge-bases/%s", knowledgeBaseID),
		fmt.Sprintf("rag://knowledge-bases/%s/documents/%s", knowledgeBaseID, documentID),
		fmt.Sprintf("rag://documents/%s/content", documentID),
	} {
		readRes, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil || len(readRes.Contents) == 0 || readRes.Contents[0].Text == "" {
			t.Fatalf("ReadResource(%q) failed: res=%+v err=%v", uri, readRes, err)
		}
	}
	if _, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: fmt.Sprintf("rag://knowledge-bases/%s", forbiddenKB)}); err == nil {
		t.Fatalf("out-of-scope ReadResource(%q) must fail", forbiddenKB)
	}

	// B22-B: MCP Prompts (list + get).
	listedPrompts, err := session.ListPrompts(ctx, nil)
	if err != nil || len(listedPrompts.Prompts) < 2 {
		t.Fatalf("ListPrompts failed: res=%+v err=%v", listedPrompts, err)
	}
	if gotPrompt, err := session.GetPrompt(ctx, &mcp.GetPromptParams{
		Name:      "grounded_answer",
		Arguments: map[string]string{"question": "What is hybrid recall?"},
	}); err != nil || len(gotPrompt.Messages) != 1 {
		t.Fatalf("GetPrompt(grounded_answer) failed: res=%+v err=%v", gotPrompt, err)
	}
	if gotPrompt, err := session.GetPrompt(ctx, &mcp.GetPromptParams{
		Name:      "evidence_review",
		Arguments: map[string]string{"question": "What is hybrid recall?", "answer": "Combines keyword and vector search.", "citations": chunkID},
	}); err != nil || len(gotPrompt.Messages) != 1 {
		t.Fatalf("GetPrompt(evidence_review) failed: res=%+v err=%v", gotPrompt, err)
	}
}

// TestRestrictedMCPAllowlistE2E validates B43 against a live stack using a
// restricted API key (RAG_E2E_RESTRICTED_API_KEY) allowing search,
// list_documents and get_citation while denying ask/table_query/list_knowledge_bases.
func TestRestrictedMCPAllowlistE2E(t *testing.T) {
	if os.Getenv("RAG_E2E") != "1" || os.Getenv("RAG_E2E_RESTRICTED_API_KEY") == "" {
		t.Skip("set RAG_E2E=1 and RAG_E2E_RESTRICTED_API_KEY to run the B43 allowlist E2E")
	}
	apiURL := os.Getenv("RAG_API_URL")
	restrictedKey := os.Getenv("RAG_E2E_RESTRICTED_API_KEY")
	knowledgeBaseID := os.Getenv("RAG_KNOWLEDGE_BASE_ID")
	if apiURL == "" || knowledgeBaseID == "" {
		t.Fatal("RAG_API_URL and RAG_KNOWLEDGE_BASE_ID are required")
	}
	session := connectTestClient(t, newAPIClient(apiURL, restrictedKey, 60*time.Second))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	gotNames := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		gotNames = append(gotNames, tool.Name)
	}
	sort.Strings(gotNames)
	wantNames := []string{"get_citation", "list_documents", "search"}
	if len(gotNames) != len(wantNames) || strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("filtered ListTools = %v, want %v", gotNames, wantNames)
	}
	resList, err := session.ListResources(ctx, nil)
	if err != nil || len(resList.Resources) != 0 {
		t.Fatalf("restricted ListResources = (%+v, %v), want empty nil err", resList, err)
	}

	// Single-KB search omits knowledgeBaseId and works without list_knowledge_bases.
	searchRes, searchOut := callToolE2E(t, session, "search", map[string]any{"query": "hybrid recall"})
	if searchRes.IsError {
		t.Fatalf("restricted search failed: %s", toolErrorText(searchRes))
	}
	evidence, _ := searchOut["evidence"].(map[string]any)
	items, _ := evidence["items"].([]any)
	if len(items) == 0 {
		t.Fatalf("restricted search returned no evidence: %v", searchOut)
	}
	firstItem, _ := items[0].(map[string]any)
	chunkID, _ := firstItem["chunkId"].(string)
	if chunkID == "" {
		t.Fatalf("restricted search missing chunkId: %v", firstItem)
	}

	if listRes, _ := callToolE2E(t, session, "list_documents", map[string]any{}); listRes.IsError {
		t.Fatalf("restricted list_documents failed: %s", toolErrorText(listRes))
	}
	if citeRes, _ := callToolE2E(t, session, "get_citation", map[string]any{"chunkId": chunkID}); citeRes.IsError {
		t.Fatalf("restricted get_citation failed: %s", toolErrorText(citeRes))
	}

	for _, disallowed := range []struct {
		name string
		args map[string]any
	}{
		{name: "ask", args: map[string]any{"knowledgeBaseId": knowledgeBaseID, "question": "What is hybrid recall?"}},
		{name: "table_query", args: map[string]any{"knowledgeBaseId": knowledgeBaseID, "question": "total"}},
		{name: "list_knowledge_bases", args: map[string]any{}},
	} {
		res, _ := callToolE2E(t, session, disallowed.name, disallowed.args)
		if !res.IsError || !strings.Contains(strings.ToLower(toolErrorText(res)), "not allowed") {
			t.Fatalf("disallowed %s = (isError=%v, text=%q), want not-allowed error", disallowed.name, res.IsError, toolErrorText(res))
		}
	}
}
