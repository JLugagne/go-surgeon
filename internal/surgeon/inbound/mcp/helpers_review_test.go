package mcp

import (
	"testing"

	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
	"github.com/stretchr/testify/assert"
)

// TestFormatSymbolResults_FileOutlineWithoutBody verifies that context=file
// outlines are rendered even when body=true is not requested. Agents rely
// on context=file to see sibling declarations without paying for the body.
func TestFormatSymbolResults_FileOutlineWithoutBody(t *testing.T) {
	results := []domain.SymbolResult{{
		Name:      "Foo",
		File:      "book.go",
		LineStart: 3,
		LineEnd:   5,
		Signature: "func Foo() {}",
		Code:      "func Foo() {}",
		FileOutline: []domain.OutlineEntry{
			{Kind: "func", Name: "Foo", Signature: "func Foo()", LineStart: 3, LineEnd: 5},
			{Kind: "func", Name: "Bar", Signature: "func Bar()", LineStart: 7, LineEnd: 9},
		},
	}}

	out := formatSymbolResults(results, false, "Foo")

	assert.Contains(t, out, "File outline:")
	assert.Contains(t, out, "L3-5 (func) Foo: func Foo()")
	assert.Contains(t, out, "L7-9 (func) Bar: func Bar()")
	assert.NotContains(t, out, "Code (line numbers")
}

// TestFormatSymbolResults_EmptyDoesNotPanic guards against results[0] being
// indexed without a length check.
func TestFormatSymbolResults_EmptyDoesNotPanic(t *testing.T) {
	assert.NotPanics(t, func() {
		out := formatSymbolResults(nil, false, "Missing")
		assert.Contains(t, out, "Missing")
	})
}
