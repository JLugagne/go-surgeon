package queries

import (
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"strconv"
	"strings"

	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
)

// ReadFile returns the text of a Go source file with line numbers, or a
// numbered line range. Scaffold implementation.
func (h *SurgeonQueriesHandler) ReadFile(ctx context.Context, req domain.ReadFileRequest) (domain.ReadFileResult, error) {
	if req.FilePath == "" {
		return domain.ReadFileResult{}, &domain.Error{Code: "INVALID_ARGUMENT", Message: "read: file path is required"}
	}
	if !strings.HasSuffix(req.FilePath, ".go") {
		return domain.ReadFileResult{}, &domain.Error{Code: "INVALID_ARGUMENT", Message: fmt.Sprintf("read only operates on .go files, got %q", req.FilePath)}
	}
	if req.FromLine < 0 || req.ToLine < 0 {
		return domain.ReadFileResult{}, &domain.Error{Code: "INVALID_ARGUMENT", Message: "read: from/to must be non-negative line numbers"}
	}
	if req.FromLine > 0 && req.ToLine > 0 && req.FromLine > req.ToLine {
		return domain.ReadFileResult{}, &domain.Error{Code: "INVALID_ARGUMENT", Message: fmt.Sprintf("read: from (%d) must not exceed to (%d)", req.FromLine, req.ToLine)}
	}

	src, err := h.fs.ReadFile(ctx, req.FilePath)
	if err != nil {
		return domain.ReadFileResult{}, &domain.Error{Code: "READ_ERROR", Message: fmt.Sprintf("cannot read %s: %v", req.FilePath, err), Err: err}
	}

	text := string(src)
	total := countSourceLines(text)

	from := req.FromLine
	if from <= 0 {
		from = 1
	}
	to := req.ToLine
	if to <= 0 || to > total {
		to = total
	}

	res := domain.ReadFileResult{File: req.FilePath, TotalLines: total}
	if from > total {
		res.LineStart = from
		res.LineEnd = from - 1
		res.Notice = fmt.Sprintf("requested range starts after end of file (%d lines)", total)
		return res, nil
	}
	res.LineStart = from

	// defaultReadMaxBytes caps a single read; larger files are truncated
	// with a notice so the caller knows to narrow the range.
	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 256 * 1024
	}

	// Stream lines through strings.SplitSeq instead of materializing a
	// []string of the whole file: large files often only need a narrow
	// from/to window.
	var buf []byte
	lastReturned := from - 1
	lineNo := 0
	for line := range strings.SplitSeq(text, "\n") {
		lineNo++
		if lineNo < from {
			continue
		}
		if lineNo > to {
			break
		}
		prefix := strconv.Itoa(lineNo) + ": "
		if len(buf)+len(prefix)+len(line)+1 > maxBytes {
			res.Truncated = true
			break
		}
		buf = append(buf, prefix...)
		buf = append(buf, line...)
		buf = append(buf, '\n')
		lastReturned = lineNo
	}
	res.LineEnd = lastReturned
	res.Content = strings.TrimSuffix(string(buf), "\n")
	if res.Truncated {
		res.Notice = fmt.Sprintf("output truncated at %d bytes; returned lines %d-%d of %d — re-run with from/to to read the rest", maxBytes, res.LineStart, res.LineEnd, total)
	}

	// One parse yields both the package clause and imports; fall back to
	// PackageClauseOnly only when the imports section is malformed.
	if f, perr := parser.ParseFile(token.NewFileSet(), req.FilePath, src, parser.ImportsOnly); perr == nil {
		if f.Name != nil {
			res.Package = f.Name.Name
		}
		for _, imp := range f.Imports {
			res.Imports = append(res.Imports, strings.Trim(imp.Path.Value, `"`))
		}
	} else if f, perr := parser.ParseFile(token.NewFileSet(), req.FilePath, src, parser.PackageClauseOnly); perr == nil && f.Name != nil {
		res.Package = f.Name.Name
	}
	return res, nil
}

// countSourceLines counts lines without treating a single trailing newline
// as an extra empty line, matching symbol body=true numbering.
func countSourceLines(src string) int {
	if src == "" {
		return 0
	}
	n := strings.Count(src, "\n")
	if strings.HasSuffix(src, "\n") {
		return n
	}
	return n + 1
}
