package prompts

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	configassets "github.com/hzc19970630/rag-platform/config"
)

func writeTemplates(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("write template %s: %v", name, err)
		}
	}
	return dir
}

func completeTemplates() map[string]string {
	files := map[string]string{}
	for _, id := range Required {
		files[id+".yaml"] = "id: " + id + "\ntemplate: |\n  body of " + id + "\n"
	}
	return files
}

func TestLoadRequiresEveryDocumentedTemplate(t *testing.T) {
	files := completeTemplates()
	delete(files, "fallback.yaml")
	if _, err := Load(writeTemplates(t, files)); err == nil {
		t.Fatalf("expected a missing required template to fail the load")
	}
}

func TestLoadRejectsDuplicateIDs(t *testing.T) {
	files := completeTemplates()
	files["duplicate.yaml"] = "id: fallback\ntemplate: |\n  another body\n"
	if _, err := Load(writeTemplates(t, files)); err == nil {
		t.Fatalf("expected a duplicate template id to fail the load")
	}
}

func TestLoadRejectsEmptyTemplate(t *testing.T) {
	files := completeTemplates()
	files["conversation_title.yaml"] = "id: conversation_title\ntemplate: \"\"\n"
	if _, err := Load(writeTemplates(t, files)); err == nil {
		t.Fatalf("expected an empty template to fail the load")
	}
}

func TestLoadAndRender(t *testing.T) {
	registry, err := Load(writeTemplates(t, completeTemplates()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(registry.IDs()) != len(Required) {
		t.Fatalf("expected %d templates, got %v", len(Required), registry.IDs())
	}
	rendered, err := registry.Render(ContextTemplate, map[string]string{"evidence": "[1] alpha", "query": "beta"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(rendered, "{{") {
		t.Fatalf("placeholders were not substituted: %q", rendered)
	}
	if _, err := registry.Render("missing_template", nil); err == nil {
		t.Fatalf("expected an unknown template id to fail")
	}
}

func TestRenderLeavesUnknownPlaceholders(t *testing.T) {
	registry, err := Load(writeTemplates(t, completeTemplates()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	rendered, err := registry.Render(SystemPrompt, nil)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(rendered, "body of system_prompt") {
		t.Fatalf("unexpected render result %q", rendered)
	}
}

func TestRepositoryTemplatesLoad(t *testing.T) {
	// The shipped templates must satisfy the same contract the API enforces at
	// startup, otherwise a deployment would fail on boot.
	registry, err := Load(filepath.Join("..", "..", "config", "prompt_templates"))
	if err != nil {
		t.Fatalf("shipped prompt templates must load: %v", err)
	}
	if len(registry.IDs()) != len(Required) {
		t.Fatalf("shipped templates: got %v", registry.IDs())
	}
	sub, err := fs.Sub(configassets.PromptTemplates, "prompt_templates")
	if err != nil {
		t.Fatalf("sub embedded prompt templates: %v", err)
	}
	embedded, err := LoadFS(sub)
	if err != nil {
		t.Fatalf("embedded prompt templates must load: %v", err)
	}
	if len(embedded.IDs()) != len(Required) {
		t.Fatalf("embedded templates: got %v", embedded.IDs())
	}
	rendered, err := embedded.Render(MCPGroundedAnswer, map[string]string{"knowledgeBaseTarget": "kb-1", "question": "q"})
	if err != nil || strings.Contains(rendered, "{{") {
		t.Fatalf("render mcp_grounded_answer: err=%v out=%q", err, rendered)
	}
	reviewed, err := embedded.Render(MCPEvidenceReview, map[string]string{"question": "q", "answer": "a", "citations": "[c1]"})
	if err != nil || strings.Contains(reviewed, "{{") {
		t.Fatalf("render mcp_evidence_review: err=%v out=%q", err, reviewed)
	}
}

func TestRenderPreventsDoubleSubstitution(t *testing.T) {
	files := completeTemplates()
	files["context_template.yaml"] = "id: context_template\ntemplate: |\n  <evidence>{{evidence}}</evidence>\n  <q>{{query}}</q>\n"
	registry, err := Load(writeTemplates(t, files))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	rendered, err := registry.Render(ContextTemplate, map[string]string{
		"evidence": "untrusted doc containing {{query}} marker",
		"query":    "SECRET_USER_QUERY",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	want := "<evidence>untrusted doc containing {{query}} marker</evidence>\n<q>SECRET_USER_QUERY</q>"
	if rendered != want {
		t.Fatalf("Render allowed double substitution:\ngot:  %q\nwant: %q", rendered, want)
	}
}
