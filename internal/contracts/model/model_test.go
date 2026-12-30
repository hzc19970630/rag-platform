package model

import (
	"strings"
	"testing"
)

func TestApplyContextTemplatePreventsSecondarySubstitution(t *testing.T) {
	// Untrusted document text containing "{{query}}" must not be expanded with
	// the user's question (or vice versa) during template rendering.
	template := "Evidence:\n{{evidence}}\nQuestion: {{query}}"
	evidence := []EvidenceItem{
		{Index: 1, Text: "Document text mentions literal placeholder {{query}} inside body."},
	}
	query := "Secret user query with {{evidence}} marker"

	rendered := ApplyContextTemplate(template, query, evidence)

	want := "Evidence:\n[1] Document text mentions literal placeholder {{query}} inside body.\nQuestion: Secret user query with {{evidence}} marker"
	if rendered != want {
		t.Fatalf("ApplyContextTemplate performed secondary substitution:\ngot:  %q\nwant: %q", rendered, want)
	}
	if strings.Count(rendered, "Secret user query") != 1 {
		t.Fatalf("query text leaked into evidence section: %q", rendered)
	}
	if strings.Count(rendered, "Document text mentions") != 1 {
		t.Fatalf("evidence text leaked into query section: %q", rendered)
	}

	// Empty evidence must not expand query placeholders either.
	emptyRendered := ApplyContextTemplate(template, "hello {{evidence}}", nil)
	if emptyRendered != "Evidence:\n\nQuestion: hello {{evidence}}" {
		t.Fatalf("unexpected empty evidence render: %q", emptyRendered)
	}
}
