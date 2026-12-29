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
	if len(AllTools()) != 11 {
		t.Fatalf("AllTools count = %d, want 11", len(AllTools()))
	}
	if !IsKnownTelemetryLabel(TelemetryResourceContent) || IsKnownTelemetryLabel("other_spoof") {
		t.Fatal("IsKnownTelemetryLabel mismatch")
	}
}
