// Package vecutil holds the pgvector text encoding shared by every adapter that
// writes or queries a halfvec column.
package vecutil

import (
	"math"
	"strconv"
	"strings"
)

// Literal renders a vector as the text form pgvector accepts. Non-finite
// components (NaN, ±Inf) are replaced with 0 so PostgreSQL never receives
// invalid vector/halfvec syntax.
func Literal(values []float32) string {
	if len(values) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.Grow(2 + len(values)*12)
	b.WriteByte('[')
	var numBuf [32]byte
	for i, value := range values {
		if i > 0 {
			b.WriteByte(',')
		}
		f := float64(value)
		if math.IsNaN(f) || math.IsInf(f, 0) || f == 0 {
			b.WriteByte('0')
			continue
		}
		b.Write(strconv.AppendFloat(numBuf[:0], f, 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}
