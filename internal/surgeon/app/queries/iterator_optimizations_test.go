package queries

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFindSymbols_MaxResultsStopsWalking proves the iter.Seq-based walk stops
// as soon as MaxResults matches are collected instead of parsing every file.
func TestFindSymbols_MaxResultsStopsWalking(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		src := "package p\n\nfunc Match" + strings.ToUpper(name) + "() {}\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, name+".go"), []byte(src), 0644))
	}
	fs := newCountingFS()
	h := NewSurgeonQueriesHandler(fs)

	results, err := h.FindSymbols(context.Background(), domain.SymbolQuery{Pattern: "^Match", MaxResults: 2}, dir)
	require.NoError(t, err)
	require.Len(t, results, 2)

	totalReads := 0
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		totalReads += fs.readCount(filepath.Join(dir, name+".go"))
	}
	assert.Equal(t, 2, totalReads, "walk should stop after MaxResults files are parsed")
}

// TestReadFile_NoTrailingNewlineAndRange keeps streaming line numbering
// identical for files with and without a trailing newline.
func TestReadFile_NoTrailingNewlineAndRange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stream.go")
	src := "package p\n\nfunc A() {}"
	require.NoError(t, os.WriteFile(path, []byte(src), 0644))
	fs := newCountingFS()
	h := NewSurgeonQueriesHandler(fs)

	res, err := h.ReadFile(context.Background(), domain.ReadFileRequest{FilePath: path, FromLine: 2, ToLine: 3})
	require.NoError(t, err)
	assert.Equal(t, 3, res.TotalLines)
	assert.Equal(t, "2: \n3: func A() {}", res.Content)
	assert.Equal(t, "p", res.Package)
}

// TestTestRunParser_StreamingChunksMatchBuffer feeds the streaming parser
// arbitrary chunk boundaries and proves it matches the whole-buffer wrapper,
// including long lines and the per-test output line cap.
func TestTestRunParser_StreamingChunksMatchBuffer(t *testing.T) {
	longOutput := strings.Repeat("x", 2*1024*1024)
	var lines []string
	lines = append(lines,
		`{"Action":"run","Package":"p","Test":"TestLong"}`,
		`{"Action":"output","Package":"p","Test":"TestLong","Output":"`+longOutput+`\n"}`,
		`{"Action":"fail","Package":"p","Test":"TestLong"}`,
		`{"Action":"fail","Package":"p"}`,
	)
	for i := 0; i < testRunMaxOutputLinesPerTest+25; i++ {
		lines = append(lines,
			`{"Action":"run","Package":"p","Test":"TestChatty"}`,
			`{"Action":"output","Package":"p","Test":"TestChatty","Output":"line\n"}`,
			`{"Action":"fail","Package":"p","Test":"TestChatty"}`,
		)
	}
	stream := []byte(strings.Join(lines, "\n"))

	expected := parseTestRunOutput(stream)
	require.False(t, expected.Success)
	require.Len(t, expected.Tests, 2)
	for _, tc := range expected.Tests {
		assert.LessOrEqual(t, len(tc.OutputLines), testRunMaxOutputLinesPerTest,
			"output lines should be capped while parsing (%s)", tc.Name)
		if tc.Name == "TestChatty" {
			assert.Len(t, tc.OutputLines, testRunMaxOutputLinesPerTest)
		}
	}

	// Feed in deliberately awkward chunk sizes that split JSON tokens and
	// long lines across writes.
	p := newTestRunParser()
	for start := 0; start < len(stream); {
		end := start + 37
		if end > len(stream) {
			end = len(stream)
		}
		_, err := p.Write(stream[start:end])
		require.NoError(t, err)
		start = end
	}
	got := p.finish()
	assert.Equal(t, expected.Success, got.Success)
	assert.Equal(t, expected.Summary, got.Summary)
	assert.Equal(t, expected.Tests, got.Tests)
}
