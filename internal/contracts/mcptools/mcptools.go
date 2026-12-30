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

const defaultToolCapability = "knowledge_base:read"

type toolSpec struct {
	name       string
	write      bool
	capability string
}

// toolSpecs is the single declarative source of truth for all first-party MCP
// tools in canonical display order. Derived slices and lookup maps are built
// once in init() so read/write classification, capabilities, allowlist checks,
// and telemetry labels can never drift apart.
var toolSpecs = []toolSpec{
	{name: ListKnowledgeBases, capability: defaultToolCapability},
	{name: ListDocuments, capability: defaultToolCapability},
	{name: ListFolders, capability: defaultToolCapability},
	{name: ListTags, capability: defaultToolCapability},
	{name: GetDocument, capability: defaultToolCapability},
	{name: GetDocumentContent, capability: defaultToolCapability},
	{name: GetDocumentStatus, capability: defaultToolCapability},
	{name: Search, capability: defaultToolCapability},
	{name: SearchFederated, capability: defaultToolCapability},
	{name: GetCitation, capability: defaultToolCapability},
	{name: ListTables, capability: defaultToolCapability},
	{name: TableSchema, capability: defaultToolCapability},
	{name: TableQuery, capability: defaultToolCapability},
	{name: Ask, capability: "chat"},
	{name: UploadDocument, write: true, capability: "knowledge_base:write"},
	{name: CreateFolder, write: true, capability: "knowledge_base:write"},
	{name: MoveDocuments, write: true, capability: "knowledge_base:write"},
	{name: CreateTag, write: true, capability: "knowledge_base:write"},
	{name: TagDocuments, write: true, capability: "knowledge_base:write"},
	{name: UntagDocuments, write: true, capability: "knowledge_base:write"},
	{name: SetFolderACL, write: true, capability: "knowledge_base:manage_members"},
}

var nonToolTelemetryLabels = []string{
	TelemetryResourcesList,
	TelemetryResourceKnowledgeBase,
	TelemetryResourceDocument,
	TelemetryResourceContent,
	TelemetryPromptGroundedAnswer,
	TelemetryPromptEvidenceReview,
}

var (
	allTools             []string
	readTools            []string
	writeTools           []string
	toolByName           map[string]toolSpec
	knownTelemetryLabels map[string]bool
)

func init() {
	allTools = make([]string, 0, len(toolSpecs))
	readTools = make([]string, 0, len(toolSpecs))
	writeTools = make([]string, 0, len(toolSpecs))
	toolByName = make(map[string]toolSpec, len(toolSpecs))
	knownTelemetryLabels = make(map[string]bool, len(toolSpecs)+len(nonToolTelemetryLabels))

	for _, spec := range toolSpecs {
		allTools = append(allTools, spec.name)
		if spec.write {
			writeTools = append(writeTools, spec.name)
		} else {
			readTools = append(readTools, spec.name)
		}
		toolByName[spec.name] = spec
		knownTelemetryLabels[spec.name] = true
	}
	for _, label := range nonToolTelemetryLabels {
		knownTelemetryLabels[label] = true
	}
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
	_, ok := toolByName[strings.TrimSpace(name)]
	return ok
}

// IsWriteTool reports whether name mutates workspace or ACL state.
func IsWriteTool(name string) bool {
	spec, ok := toolByName[strings.TrimSpace(name)]
	return ok && spec.write
}

// RequiredCapability returns the underlying platform capability needed in
// addition to mcp:write (for write tools) to execute tool.
func RequiredCapability(tool string) string {
	if spec, ok := toolByName[strings.TrimSpace(tool)]; ok && spec.capability != "" {
		return spec.capability
	}
	return defaultToolCapability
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
		if !IsKnownTool(trimmed) {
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
