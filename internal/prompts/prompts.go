// Package prompts loads external prompt templates and validates template id
// references. Prompt wording is configuration, not code: changing it is a
// config release, not an image rebuild, and Go code must not carry prompt
// literals.
package prompts

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	SystemPrompt      = "system_prompt"
	ContextTemplate   = "context_template"
	Fallback          = "fallback"
	ConversationTitle = "conversation_title"
	// QueryRewrite turns a follow-up question into a standalone retrieval query.
	QueryRewrite = "query_rewrite"
	// QueryRewriteSystem is the system instruction for the rewriter.
	QueryRewriteSystem = "query_rewrite_system"
	// WikiGeneration drives Pipeline B page generation. It is a separate
	// template from the answer prompt so page wording and citation rules do not
	// constrain online generation.
	WikiGeneration = "wiki_generation"
	// RelationExtraction drives Relation Projection. Its output is the
	// RelationProjectionPackageV1 JSON object, never free-form prose.
	RelationExtraction = "relation_extraction"
	// TableQueryPlan turns a natural-language table question into the
	// structured plan the server compiles into a read-only SELECT over the
	// columnar copy. The model never emits SQL directly.
	TableQueryPlan = "table_query_plan"
	// MCPGroundedAnswer guides external MCP clients to search, cite and refuse
	// strictly from retrieved evidence.
	MCPGroundedAnswer = "mcp_grounded_answer"
	// MCPEvidenceReview audits whether a candidate answer is supported by its citations.
	MCPEvidenceReview = "mcp_evidence_review"
)

// Required lists the template ids that must exist at startup. A missing or
// duplicated id fails startup rather than silently degrading a prompt to one
// written in code.
var Required = []string{
	SystemPrompt,
	ContextTemplate,
	Fallback,
	ConversationTitle,
	QueryRewrite,
	QueryRewriteSystem,
	WikiGeneration,
	RelationExtraction,
	TableQueryPlan,
	MCPGroundedAnswer,
	MCPEvidenceReview,
}

type template struct {
	ID       string `yaml:"id"`
	Template string `yaml:"template"`
}

// Registry holds validated templates by id.
type Registry struct {
	templates map[string]string
}

// Load reads every *.yaml file in dir, validates that ids are present, unique
// and complete, and returns the registry.
func Load(dir string) (*Registry, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("prompt template directory is required")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read prompt template directory %s: %w", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		names = append(names, entry.Name())
	}
	return loadEntries(names, func(name string) ([]byte, error) {
		return os.ReadFile(filepath.Join(dir, name))
	})
}

// LoadFS reads every *.yaml file at the root of fsys, validates that ids are
// present, unique and complete, and returns the registry.
func LoadFS(fsys fs.FS) (*Registry, error) {
	if fsys == nil {
		return nil, fmt.Errorf("prompt template filesystem is required")
	}
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("read prompt template filesystem: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		names = append(names, entry.Name())
	}
	return loadEntries(names, func(name string) ([]byte, error) {
		return fs.ReadFile(fsys, name)
	})
}

func loadEntries(names []string, read func(string) ([]byte, error)) (*Registry, error) {
	sort.Strings(names)
	registry := &Registry{templates: map[string]string{}}
	for _, name := range names {
		raw, err := read(name)
		if err != nil {
			return nil, fmt.Errorf("read prompt template %s: %w", name, err)
		}
		var parsed template
		if err := yaml.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("parse prompt template %s: %w", name, err)
		}
		id := strings.TrimSpace(parsed.ID)
		if id == "" {
			return nil, fmt.Errorf("prompt template %s is missing an id", name)
		}
		if strings.TrimSpace(parsed.Template) == "" {
			return nil, fmt.Errorf("prompt template %s has an empty template", name)
		}
		if _, exists := registry.templates[id]; exists {
			return nil, fmt.Errorf("duplicate prompt template id %q", id)
		}
		registry.templates[id] = parsed.Template
	}
	for _, id := range Required {
		if _, exists := registry.templates[id]; !exists {
			return nil, fmt.Errorf("missing required prompt template %q", id)
		}
	}
	return registry, nil
}

// IDs returns the loaded template ids in sorted order.
func (r *Registry) IDs() []string {
	if r == nil {
		return nil
	}
	ids := make([]string, 0, len(r.templates))
	for id := range r.templates {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Render substitutes {{name}} placeholders with the supplied values in a single
// pass so replacement values containing "{{other}}" never undergo secondary
// substitution. Unknown placeholders are left untouched so a template can
// reference a variable that only some call sites provide.
func (r *Registry) Render(id string, values map[string]string) (string, error) {
	raw, ok := r.templates[id]
	if !ok {
		return "", fmt.Errorf("unknown prompt template %q", id)
	}
	if len(values) == 0 {
		return strings.TrimRight(raw, "\n"), nil
	}
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	// Sort so replacement order is deterministic when several placeholders exist.
	sort.Strings(names)
	pairs := make([]string, 0, len(names)*2)
	for _, name := range names {
		pairs = append(pairs, "{{"+name+"}}", values[name])
	}
	rendered := strings.NewReplacer(pairs...).Replace(raw)
	return strings.TrimRight(rendered, "\n"), nil
}

// Raw returns the template body without substitution.
func (r *Registry) Raw(id string) (string, bool) {
	raw, ok := r.templates[id]
	return raw, ok
}
