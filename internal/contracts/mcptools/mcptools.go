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
	ListFolders        = "list_folders"
	ListTags           = "list_tags"
	GetDocument        = "get_document"
	GetDocumentContent = "get_document_content"
	GetDocumentStatus  = "get_document_status"
	Search             = "search"
	SearchFederated    = "search_federated"
	GetCitation        = "get_citation"
	ListTables         = "list_tables"
	TableSchema        = "table_schema"
	TableQuery         = "table_query"
	Ask                = "ask"

	// Controlled write tools (B22-C). Disabled unless MCP_WRITE_TOOLS_ENABLED=true
	// AND the caller credential explicitly holds the mcp:write + business
	// capabilities (and allowlist membership when configured).
	UploadDocument = "upload_document"
	CreateFolder   = "create_folder"
	MoveDocuments  = "move_documents"
	CreateTag      = "create_tag"
	TagDocuments   = "tag_documents"
	UntagDocuments = "untag_documents"
	SetFolderACL   = "set_folder_acl"

	CapabilityWrite = "mcp:write"

	TelemetryResourcesList         = "resources:list"
	TelemetryResourceKnowledgeBase = "resource:knowledge_base"
	TelemetryResourceDocument      = "resource:document"
	TelemetryResourceContent       = "resource:content"
	TelemetryPromptGroundedAnswer  = "prompt:grounded_answer"
	TelemetryPromptEvidenceReview  = "prompt:evidence_review"
)

var readTools = []string{
	ListKnowledgeBases,
	ListDocuments,
	ListFolders,
	ListTags,
	GetDocument,
	GetDocumentContent,
	GetDocumentStatus,
	Search,
	SearchFederated,
	GetCitation,
	ListTables,
	TableSchema,
	TableQuery,
	Ask,
}

var writeTools = []string{
	UploadDocument,
	CreateFolder,
	MoveDocuments,
	CreateTag,
	TagDocuments,
	UntagDocuments,
	SetFolderACL,
}

var allTools = []string{
	ListKnowledgeBases,
	ListDocuments,
	ListFolders,
	ListTags,
	GetDocument,
	GetDocumentContent,
	GetDocumentStatus,
	Search,
	SearchFederated,
	GetCitation,
	ListTables,
	TableSchema,
	TableQuery,
	Ask,
	UploadDocument,
	CreateFolder,
	MoveDocuments,
	CreateTag,
	TagDocuments,
	UntagDocuments,
	SetFolderACL,
}

var knownToolSet = map[string]bool{
	ListKnowledgeBases: true,
	ListDocuments:      true,
	ListFolders:        true,
	ListTags:           true,
	GetDocument:        true,
	GetDocumentContent: true,
	GetDocumentStatus:  true,
	Search:             true,
	SearchFederated:    true,
	GetCitation:        true,
	ListTables:         true,
	TableSchema:        true,
	TableQuery:         true,
	Ask:                true,
	UploadDocument:     true,
	CreateFolder:       true,
	MoveDocuments:      true,
	CreateTag:          true,
	TagDocuments:       true,
	UntagDocuments:     true,
	SetFolderACL:       true,
}

var writeToolSet = map[string]bool{
	UploadDocument: true,
	CreateFolder:   true,
	MoveDocuments:  true,
	CreateTag:      true,
	TagDocuments:   true,
	UntagDocuments: true,
	SetFolderACL:   true,
}

var knownTelemetryLabels = map[string]bool{
	ListKnowledgeBases:             true,
	ListDocuments:                  true,
	ListFolders:                    true,
	ListTags:                       true,
	GetDocument:                    true,
	GetDocumentContent:             true,
	GetDocumentStatus:              true,
	Search:                         true,
	SearchFederated:                true,
	GetCitation:                    true,
	ListTables:                     true,
	TableSchema:                    true,
	TableQuery:                     true,
	Ask:                            true,
	UploadDocument:                 true,
	CreateFolder:                   true,
	MoveDocuments:                  true,
	CreateTag:                      true,
	TagDocuments:                   true,
	UntagDocuments:                 true,
	SetFolderACL:                   true,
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

// ReadTools returns all non-mutating MCP tool names (including ask).
func ReadTools() []string {
	out := make([]string, len(readTools))
	copy(out, readTools)
	return out
}

// WriteTools returns all controlled mutating MCP tool names.
func WriteTools() []string {
	out := make([]string, len(writeTools))
	copy(out, writeTools)
	return out
}

// IsKnownTool reports whether name is one of the first-party MCP tools eligible
// for API-key allowlist restriction.
func IsKnownTool(name string) bool {
	return knownToolSet[strings.TrimSpace(name)]
}

// IsWriteTool reports whether name mutates workspace or ACL state.
func IsWriteTool(name string) bool {
	return writeToolSet[strings.TrimSpace(name)]
}

// RequiredCapability returns the underlying platform capability needed in
// addition to mcp:write (for write tools) to execute tool.
func RequiredCapability(tool string) string {
	switch strings.TrimSpace(tool) {
	case Ask:
		return "chat"
	case SetFolderACL:
		return "knowledge_base:manage_members"
	case UploadDocument, CreateFolder, MoveDocuments, CreateTag, TagDocuments, UntagDocuments:
		return "knowledge_base:write"
	default:
		return "knowledge_base:read"
	}
}

// AllowsWriteTool enforces the fail-closed write gate: deployment switch,
// explicit mcp:write capability (for API keys; session credentials require the
// business capability), required business capability, and API-key allowlist.
func AllowsWriteTool(allowlist, capabilities []string, credentialType string, serverWriteEnabled bool, tool string) bool {
	target := strings.TrimSpace(tool)
	if !IsWriteTool(target) || !serverWriteEnabled {
		return false
	}
	if !AllowsTool(allowlist, target) {
		return false
	}
	requiredBiz := RequiredCapability(target)
	if !hasString(capabilities, requiredBiz) {
		return false
	}
	if credentialType == "api_key" && !hasString(capabilities, CapabilityWrite) {
		return false
	}
	return true
}

func hasString(values []string, target string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == target {
			return true
		}
	}
	return false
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
