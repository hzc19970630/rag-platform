package formats

import (
	"reflect"
	"testing"
)

func TestNamesMatchThePublishedFormatList(t *testing.T) {
	want := []string{"pdf-text", "docx", "xlsx", "csv", "pptx", "wps", "et", "dps", "html", "markdown", "txt", "image-png", "image-jpeg", "image-webp", "image-bmp"}
	if got := Names(); !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected format order: %v", got)
	}
}

func TestCanonicalizeKeepsTheUploadPolicy(t *testing.T) {
	registry := Default()
	cases := []struct {
		filename string
		mime     string
		want     string
		ok       bool
	}{
		{"a.pdf", "", "application/pdf", true},
		{"a.pdf", "image/png", "", false},
		{"a.webp", "image/webp", "image/webp", true},
		{"a.bmp", "image/bmp", "image/bmp", true},
		{"a.htm", "text/plain", "text/html", true},
		{"a.md", "text/x-markdown", "text/markdown", true},
		{"a.xlsx", "application/octet-stream", "", false},
		{"policy.wps", "", "application/kswps", true},
		{"policy.wps", "application/octet-stream", "application/kswps", true},
		{"policy.wps", "image/png", "", false},
		{"budget.et", "application/kset", "application/kset", true},
		{"budget.et", "application/vnd.ms-excel", "application/kset", true},
		{"slides.dps", "application/ksdps", "application/ksdps", true},
		{"slides.dps", "application/zip", "application/ksdps", true},
		{"a", "", "", false},
	}
	for _, tc := range cases {
		got, ok := registry.Canonicalize(tc.filename, tc.mime)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("Canonicalize(%q, %q) = %q/%v, want %q/%v", tc.filename, tc.mime, got, ok, tc.want, tc.ok)
		}
	}
}

func TestMIMEForFilenameDefaultsToText(t *testing.T) {
	registry := Default()
	if got := registry.MIMEForFilename("a.PPTX"); got != "application/vnd.openxmlformats-officedocument.presentationml.presentation" {
		t.Fatalf("unexpected pptx mime %q", got)
	}
	if got := registry.MIMEForFilename("report.WPS"); got != "application/kswps" {
		t.Fatalf("unexpected wps mime %q", got)
	}
	if got := registry.MIMEForFilename("sheet.ET"); got != "application/kset" {
		t.Fatalf("unexpected et mime %q", got)
	}
	if got := registry.MIMEForFilename("deck.DPS"); got != "application/ksdps" {
		t.Fatalf("unexpected dps mime %q", got)
	}
	if got := registry.MIMEForFilename("unknown.bin"); got != "text/plain" {
		t.Fatalf("unknown extension must fall back to text/plain, got %q", got)
	}
}
