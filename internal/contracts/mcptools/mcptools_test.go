package mcptools

import (
	"reflect"
	"testing"
)

func TestNormalizeAllowlistAndAllowsTool(t *testing.T) {
	got, err := NormalizeAllowlist(nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("nil allowlist = (%v, %v), want empty nil error", got, err)
	}
	if !AllowsTool(nil, Ask) {
		t.Fatal("empty allowlist must allow all tools")
	}

	got, err = NormalizeAllowlist([]string{" search ", GetCitation, Search, ListDocuments})
	if err != nil {
		t.Fatalf("NormalizeAllowlist valid: %v", err)
	}
	want := []string{Search, GetCitation, ListDocuments}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeAllowlist = %v, want %v", got, want)
	}
	if !AllowsTool(got, Search) || !AllowsTool(got, GetCitation) || AllowsTool(got, Ask) || AllowsTool(got, TableQuery) {
		t.Fatalf("AllowsTool mismatch on %v", got)
	}

	for _, bad := range [][]string{{""}, {"forged_tool"}, {"SEARCH"}} {
		if _, err := NormalizeAllowlist(bad); err == nil {
			t.Fatalf("NormalizeAllowlist(%v) expected error", bad)
		}
	}
	if len(AllTools()) != 21 {
		t.Fatalf("AllTools count = %d, want 21", len(AllTools()))
	}
	if len(ReadTools()) != 14 || len(WriteTools()) != 7 {
		t.Fatalf("ReadTools=%d WriteTools=%d, want 14/7", len(ReadTools()), len(WriteTools()))
	}
	if !IsWriteTool(UploadDocument) || !IsWriteTool(SetFolderACL) || IsWriteTool(SearchFederated) {
		t.Fatal("IsWriteTool classification mismatch")
	}
	if RequiredCapability(SetFolderACL) != "knowledge_base:manage_members" || RequiredCapability(MoveDocuments) != "knowledge_base:write" {
		t.Fatal("RequiredCapability mismatch")
	}
	if AllowsWriteTool(nil, []string{"knowledge_base:write", CapabilityWrite}, "api_key", false, UploadDocument) {
		t.Fatal("write tool must be denied when server write switch is off")
	}
	if AllowsWriteTool(nil, []string{"knowledge_base:write"}, "api_key", true, UploadDocument) {
		t.Fatal("api_key without mcp:write must be denied")
	}
	if AllowsWriteTool([]string{Search}, []string{"knowledge_base:write", CapabilityWrite}, "api_key", true, UploadDocument) {
		t.Fatal("write tool missing from allowlist must be denied")
	}
	if !AllowsWriteTool(nil, []string{"knowledge_base:write", CapabilityWrite}, "api_key", true, UploadDocument) {
		t.Fatal("api_key with mcp:write and knowledge_base:write should be allowed when enabled")
	}
	if AllowsWriteTool(nil, []string{"knowledge_base:write", CapabilityWrite}, "api_key", true, SetFolderACL) {
		t.Fatal("set_folder_acl must require knowledge_base:manage_members")
	}
	if !AllowsWriteTool(nil, []string{"knowledge_base:manage_members", CapabilityWrite}, "api_key", true, SetFolderACL) {
		t.Fatal("set_folder_acl should be allowed with manage_members + mcp:write")
	}
	if !IsKnownTelemetryLabel(TelemetryResourceContent) || !IsKnownTelemetryLabel(SearchFederated) || !IsKnownTelemetryLabel(UploadDocument) || IsKnownTelemetryLabel("other_spoof") {
		t.Fatal("IsKnownTelemetryLabel mismatch")
	}
	if !IsKnownTool(Ask) || !IsKnownTool(" "+SetFolderACL+" ") || IsKnownTool("unknown_tool") {
		t.Fatal("IsKnownTool mismatch")
	}
	if RequiredCapability(Ask) != "chat" || RequiredCapability(Search) != "knowledge_base:read" || RequiredCapability("unknown_tool") != "knowledge_base:read" {
		t.Fatal("RequiredCapability read/default mismatch")
	}
	if !AllowsWriteTool(nil, []string{"knowledge_base:write"}, "session", true, UploadDocument) {
		t.Fatal("session credential with business capability should be allowed without api_key mcp:write")
	}
	combined := append(ReadTools(), WriteTools()...)
	if !reflect.DeepEqual(AllTools(), combined) {
		t.Fatalf("AllTools = %v, want ReadTools+WriteTools = %v", AllTools(), combined)
	}
}
