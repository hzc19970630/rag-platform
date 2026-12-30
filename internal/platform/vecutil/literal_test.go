package vecutil

import (
	"math"
	"testing"
)

func TestLiteralIsAPgvectorTextLiteral(t *testing.T) {
	if got := Literal([]float32{0.5, -1}); got != "[0.5,-1]" {
		t.Fatalf("unexpected vector literal %q", got)
	}
	if got := Literal(nil); got != "[]" {
		t.Fatalf("empty vector literal = %q, want []", got)
	}
	// Preserves small float32 precision instead of truncating to 0.000000.
	if got := Literal([]float32{1e-7}); got != "[1e-07]" {
		t.Fatalf("small float32 literal = %q, want [1e-07]", got)
	}
	// Non-finite values (NaN, ±Inf) and -0 are sanitized to 0.
	negZero := float32(math.Copysign(0, -1))
	got := Literal([]float32{float32(math.NaN()), float32(math.Inf(1)), float32(math.Inf(-1)), negZero, 0.25})
	if got != "[0,0,0,0,0.25]" {
		t.Fatalf("sanitized vector literal = %q, want [0,0,0,0,0.25]", got)
	}
}
