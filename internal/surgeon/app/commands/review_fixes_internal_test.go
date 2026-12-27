package commands

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReview_ResolveBodyLineRangeRejectsPastEnd(t *testing.T) {
	origBody := "\n\ta := 1\n\tb := 2\n"
	// Body starts on line 3; line 6 is the closing brace line, line 7 is
	// past the body and must be rejected rather than clamped to the end.
	_, _, ok := resolveBodyLineRange(origBody, 3, 4, 7)
	assert.False(t, ok, "to_line past the real last body line must be rejected")

	start, end, ok := resolveBodyLineRange(origBody, 3, 4, 5)
	require.True(t, ok)
	assert.Contains(t, origBody[start:end], "a := 1")
	assert.Contains(t, origBody[start:end], "b := 2")

	// Single-line bodies have no newline, but the body's own line is valid.
	oneLine := " x := 1 "
	start, end, ok = resolveBodyLineRange(oneLine, 10, 10, 10)
	require.True(t, ok)
	assert.Equal(t, oneLine, oneLine[start:end])
}

func TestReview_MapNormBodyToOrigMultiSpace(t *testing.T) {
	orig := "\n\ta   b\nc"
	norm := normalizeWS(orig)
	require.Equal(t, "a b c", norm)
	start, end := mapNormBodyToOrig(orig, norm, 0, len("a b"))
	require.GreaterOrEqual(t, start, 0, "multi-space run must map back to original")
	assert.Equal(t, "a b", normalizeWS(orig[start:end]))
	assert.Equal(t, "a   b", orig[start:end])
}

func TestReview_MergeImportsPropagatesParseError(t *testing.T) {
	_, err := mergeImports([]byte("package p\n\nfunc {{{"), "x.go", map[string]string{"fmt": "fmt"})
	assert.Error(t, err, "mergeImports must not swallow parse errors")
}

func TestReview_CheckDirectivesIntactGroupedEmbed(t *testing.T) {
	src := []byte("package p\n\nimport \"embed\"\n\nvar (\n\t//go:embed *.sql\n\tmigrationsFS embed.FS\n)\n")
	require.NoError(t, checkDirectivesIntact(src, "x.go"))

	separated := []byte("package p\n\nimport \"embed\"\n\nvar (\n\t//go:embed *.sql\n\n\tmigrationsFS embed.FS\n)\n")
	assert.Error(t, checkDirectivesIntact(separated, "x.go"))
}

func TestReview_AutoTagHelperMergeUsesTagStructValues(t *testing.T) {
	// Sanity check the auto-tag value helpers reused by the shared struct
	// patch path.
	assert.Equal(t, `json:"id"`, autoTagValue("ID", "json"))
	assert.Equal(t, `bson:"created_at"`, autoTagValue("CreatedAt", "bson"))
	assert.True(t, strings.Contains(mergeTags("", autoTagValue("Name", "json")), `json:"name"`))
}
