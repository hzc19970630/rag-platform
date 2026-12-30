package main

import (
	"path/filepath"
	"testing"
)

func TestPresetTargetPathValidatesAndRejectsPathTraversal(t *testing.T) {
	dir := t.TempDir()

	target, err := presetTargetPath(dir, "general-enterprise", "1.0.0-rc.1")
	if err != nil {
		t.Fatalf("valid preset path rejected: %v", err)
	}
	want := filepath.Join(dir, "general-enterprise-1.0.0-rc.1.json")
	if target != want {
		t.Fatalf("target = %q, want %q", target, want)
	}

	badCases := [][2]string{
		{"../evil", "1.0.0"},
		{"a/b", "1.0.0"},
		{`a\b`, "1.0.0"},
		{"foo", "../1.0.0"},
		{"foo", "1.0/../../etc"},
		{"foo", `1.0\evil`},
		{"..", "1.0.0"},
		{".", "1.0.0"},
		{"", "1.0.0"},
		{"foo", ""},
		{" foo", "1.0.0"},
		{"C:evil", "1.0.0"},
		{"foo\x00bar", "1.0.0"},
	}
	for _, tc := range badCases {
		if got, err := presetTargetPath(dir, tc[0], tc[1]); err == nil {
			t.Fatalf("expected error for name=%q version=%q, got path %q", tc[0], tc[1], got)
		}
	}
}
