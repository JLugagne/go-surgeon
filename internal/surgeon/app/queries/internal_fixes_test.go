package queries

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
	"github.com/stretchr/testify/assert"
)

// TestParseTestRunOutput_LongLineNotDropped guards against Scanner's 1 MiB
// token limit silently stopping parsing (and reporting false success).
func TestParseTestRunOutput_LongLineNotDropped(t *testing.T) {
	longOutput := strings.Repeat("x", 2*1024*1024)
	stream := strings.Join([]string{
		`{"Action":"run","Package":"p","Test":"TestLong"}`,
		`{"Action":"output","Package":"p","Test":"TestLong","Output":"` + longOutput + `\n"}`,
		`{"Action":"fail","Package":"p","Test":"TestLong"}`,
		`{"Action":"fail","Package":"p"}`,
	}, "\n")

	res := parseTestRunOutput([]byte(stream))
	assert.False(t, res.Success)
	assert.Contains(t, res.Summary, "1 failed")
}

// TestParseTestRunOutput_PkgFailNotCountedForFailingTest asserts a normal
// failing-test package-level fail event is not reported as a separate
// build/run failure.
func TestParseTestRunOutput_PkgFailNotCountedForFailingTest(t *testing.T) {
	stream := strings.Join([]string{
		`{"Action":"run","Package":"p","Test":"TestBad"}`,
		`{"Action":"fail","Package":"p","Test":"TestBad","Elapsed":0.1}`,
		`{"Action":"fail","Package":"p","Elapsed":0.1}`,
	}, "\n")

	res := parseTestRunOutput([]byte(stream))
	assert.False(t, res.Success)
	assert.Contains(t, res.Summary, "1 failed")
	assert.NotContains(t, res.Summary, "failed to build or run")
}

// TestParseTestRunOutput_DedupesBuildAndPackageFail asserts build-fail and a
// package fail for the same package count once.
func TestParseTestRunOutput_DedupesBuildAndPackageFail(t *testing.T) {
	stream := strings.Join([]string{
		`{"Action":"build-fail","Package":"p"}`,
		`{"Action":"fail","Package":"p"}`,
	}, "\n")

	res := parseTestRunOutput([]byte(stream))
	assert.False(t, res.Success)
	assert.Contains(t, res.Summary, "1 package(s) failed to build or run")
}

// TestBoundedRawOutput_TruncatesRuneSafelyWithinLimit asserts raw capture
// stays within the limit even with multi-byte runes and truncation marker.
func TestBoundedRawOutput_TruncatesRuneSafelyWithinLimit(t *testing.T) {
	stdout := []byte(strings.Repeat("a", 30) + strings.Repeat("€", 100))
	stderr := []byte("some stderr")
	out := boundedRawOutput(stdout, stderr, 60)
	assert.LessOrEqual(t, len(out), 60)
	assert.True(t, utf8.ValidString(out), "truncated output must be valid UTF-8")
	assert.Contains(t, out, "truncated")
}

// TestTruncateToTokenBudget_MarkerAccounted asserts truncation keeps the
// marker within the budget when the budget can accommodate it, using
// incremental package removal.
func TestTruncateToTokenBudget_MarkerAccounted(t *testing.T) {
	packages := make([]domain.GraphPackage, 0, 10)
	for range 10 {
		packages = append(packages, domain.GraphPackage{Path: strings.Repeat("a", 100)})
	}
	budget := 100
	got := truncateToTokenBudget(packages, budget)
	assert.LessOrEqual(t, estimateTokens(got), budget)
	assert.Less(t, len(got), 10, "some packages should have been omitted")
	assert.Contains(t, got[len(got)-1].Path, "truncated")
}

// TestLineTextAtOffset_HandlesMultipleLinesAndCRLF verifies the line-offset
// lookup used by reference materialization.
func TestLineTextAtOffset_HandlesMultipleLinesAndCRLF(t *testing.T) {
	src := []byte("first\r\nsecond line\nthird")
	starts := buildLineStarts(src)
	assert.Equal(t, "first", lineTextAtOffset(src, starts, 0))
	assert.Equal(t, "second line", lineTextAtOffset(src, starts, 9))
	assert.Equal(t, "third", lineTextAtOffset(src, starts, len(src)-3))
	assert.Equal(t, "", lineTextAtOffset(src, nil, 0))
}
