// Package mcptools defines the closed set of first-party MCP tool names and
// telemetry labels shared across API key validation, HTTP enforcement, ops
// telemetry, and cmd/mcp so the list never drifts across packages.
package mcptools

import (
	"fmt"
	"strings"
)

const (
	ListKnowledgeBases = "list_knowledge_bases"
	ListDocuments      = "list_documents"
	GetDocument        = "get_document"
	GetDocumentContent = "get_document_content"
	GetDocumentStatus  = "get_document_status"
	Search             = "search"
	GetCitation        = "get_citation"
	ListTables         = "list_tables"
	TableSchema        = "table_schema"
	TableQuery         = "table_query"
	Ask                = "ask"

	TelemetryResourcesList         = "resources:list"
	TelemetryResourceKnowledgeBase = "resource:knowledge_base"
	TelemetryResourceDocument      = "resource:document"
	TelemetryResourceContent       = "resource:content"
	TelemetryPromptGroundedAnswer  = "prompt:grounded_answer"
	TelemetryPromptEvidenceReview  = "prompt:evidence_review"
)

var allTools = []string{
	ListKnowledgeBases,
	ListDocuments,
	GetDocument,
	GetDocumentContent,
	GetDocumentStatus,
	Search,
	GetCitation,
	ListTables,
	TableSchema,
	TableQuery,
	Ask,
}

var knownToolSet = map[string]bool{
	ListKnowledgeBases: true,
	ListDocuments:      true,
	GetDocument:        true,
	GetDocumentContent: true,
	GetDocumentStatus:  true,
	Search:             true,
	GetCitation:        true,
	ListTables:         true,
	TableSchema:        true,
	TableQuery:         true,
	Ask:                true,
}

var knownTelemetryLabels = map[string]bool{
	ListKnowledgeBases:             true,
	ListDocuments:                  true,
	GetDocument:                    true,
	GetDocumentContent:             true,
	GetDocumentStatus:              true,
	Search:                         true,
	GetCitation:                    true,
	ListTables:                     true,
	TableSchema:                    true,
	TableQuery:                     true,
	Ask:                            true,
	TelemetryResourcesList:         true,
	TelemetryResourceKnowledgeBase: true,
	TelemetryResourceDocument:      true,
	TelemetryResourceContent:       true,
	TelemetryPromptGroundedAnswer:  true,
	TelemetryPromptEvidenceReview:  true,
}

// AllTools returns a copy of all supported first-party MCP tool names in
// canonical display order.
func AllTools() []string {
	out := make([]string, len(allTools))
	copy(out, allTools)
	return out
}

// IsKnownTool reports whether name is one of the first-party MCP tools eligible
// for API-key allowlist restriction.
func IsKnownTool(name string) bool {
	return knownToolSet[strings.TrimSpace(name)]
}

// IsKnownTelemetryLabel reports whether label is a known tool, resource, or
// prompt telemetry name suitable as a bounded Prometheus label.
func IsKnownTelemetryLabel(label string) bool {
	return knownTelemetryLabels[strings.TrimSpace(label)]
}

// NormalizeAllowlist validates and deduplicates requested MCP tool names while
// preserving order. Empty input returns an empty slice, keeping unrestricted
// backward-compatible behavior.
func NormalizeAllowlist(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]bool, len(raw))
	normalized := make([]string, 0, len(raw))
	for _, entry := range raw {
		trimmed := strings.TrimSpace(entry)
		if !knownToolSet[trimmed] {
			return nil, fmt.Errorf("unsupported mcp tool %q", entry)
		}
		if seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		normalized = append(normalized, trimmed)
	}
	return normalized, nil
}

// AllowsTool reports whether tool is permitted under allowlist. Empty allowlist
// allows every tool for backward compatibility with legacy and unrestricted keys.
func AllowsTool(allowlist []string, tool string) bool {
	if len(allowlist) == 0 {
		return true
	}
	target := strings.TrimSpace(tool)
	for _, entry := range allowlist {
		if strings.TrimSpace(entry) == target && target != "" {
			return true
		}
	}
	return false
}
