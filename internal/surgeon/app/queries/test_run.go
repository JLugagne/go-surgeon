package queries

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
)

// TestRun executes `go test -json` scoped to a package/file and returns a
// compact, agent-friendly report. It is read-only (no mutation of the
// repository) which is why it lives behind SurgeonQueries.
//
// Safety:
//   - dir must stay inside the project root (absolute paths and paths
//     escaping via `..` are rejected).
//   - tags are restricted to [a-z_][a-z0-9_,.]* to prevent injecting extra
//     go-test flags through the build-tags argument.
//   - timeout is clamped to [1, 600] seconds.
//   - captured stdout/stderr is capped at 2 MiB and raw output at 128 KiB.

const (
	testRunDefaultTimeoutSeconds = 120
	testRunMaxTimeoutSeconds     = 600
	testRunMaxCaptureBytes       = 2 * 1024 * 1024
	testRunMaxOutputBytes        = 128 * 1024
	testRunMaxOutputLinesPerTest = 50
)

var testRunTagsRegex = regexp.MustCompile(`^[a-z_][a-z0-9_,.]*$`)

// testFailureLineRegex captures the stdlib testing "file.go:line:" prefix
// emitted by t.Errorf / t.Fatalf. The testing package writes those with
// leading whitespace (typically a single tab).
var testFailureLineRegex = regexp.MustCompile(`^\s+(\S+\.go):(\d+):\s?(.*)$`)

// testEvent mirrors the shape of `go test -json` records (src/cmd/test2json).
type testEvent struct {
	Time    string  `json:"Time"`
	Action  string  `json:"Action"`
	Package string  `json:"Package"`
	Test    string  `json:"Test"`
	Elapsed float64 `json:"Elapsed"`
	Output  string  `json:"Output"`
}

// TestRun implements service.SurgeonQueries.TestRun.
func (h *SurgeonQueriesHandler) TestRun(ctx context.Context, req domain.TestRunRequest) (domain.TestRunResult, error) {
	dir := strings.TrimSpace(req.Dir)
	affectedBy := strings.TrimSpace(req.AffectedBy)
	if dir != "" && affectedBy != "" {
		return domain.TestRunResult{}, fmt.Errorf("dir and affected_by are mutually exclusive")
	}
	if len(req.Symbols) > 0 && (dir != "" || affectedBy != "") {
		return domain.TestRunResult{}, fmt.Errorf("symbols is mutually exclusive with dir and affected_by")
	}

	if req.Tags != "" && !testRunTagsRegex.MatchString(req.Tags) {
		return domain.TestRunResult{}, fmt.Errorf("invalid build tags %q: must match [a-z_][a-z0-9_,.]*", req.Tags)
	}

	var targets []string
	var affectedPkgs []string
	cmdDir := h.rootDir()
	if affectedBy != "" {
		// Use tests=false for the closure: _test.go files can only be
		// imported from inside the same package, so they never create
		// new reverse-dep edges. Passing tests=true here just drags in
		// synthetic testmain pseudo-packages that pollute the Packages
		// result. `go test` on each affected package will still compile
		// and run that package's own tests.
		pkgs, moduleRoot, err := h.computeAffectedPackages(ctx, affectedBy, false, req.Tags)
		if err != nil {
			return domain.TestRunResult{}, err
		}
		targets = pkgs
		affectedPkgs = pkgs
		if moduleRoot != "" {
			cmdDir = moduleRoot
		}
	} else if len(req.Symbols) > 0 {
		resolvedTargets, runFilter, err := h.resolveSymbolTargets(ctx, req.Symbols)
		if err != nil {
			return domain.TestRunResult{}, err
		}
		targets = resolvedTargets
		if req.Run == "" {
			req.Run = runFilter
		}
	} else {
		target, err := resolveTestTarget(dir)
		if err != nil {
			return domain.TestRunResult{}, err
		}
		targets = []string{target}
	}

	timeout := req.TimeoutSeconds
	if timeout <= 0 {
		timeout = testRunDefaultTimeoutSeconds
	}
	if timeout > testRunMaxTimeoutSeconds {
		timeout = testRunMaxTimeoutSeconds
	}

	count := req.Count
	if count <= 0 {
		count = 1
	}

	args := []string{"test", "-json", fmt.Sprintf("-count=%d", count)}
	if req.Race {
		args = append(args, "-race")
	}
	if req.Tags != "" {
		args = append(args, "-tags", req.Tags)
	}
	if req.Run != "" {
		args = append(args, "-run", req.Run)
	}
	// Give `go test` its own timeout slightly below ours so it has a chance
	// to flush a final "fail" event before we kill it.
	goTestTimeout := timeout - 5
	if goTestTimeout < 1 {
		goTestTimeout = timeout
	}
	args = append(args, fmt.Sprintf("-timeout=%ds", goTestTimeout))
	args = append(args, targets...)

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	start := time.Now()
	cmd := exec.CommandContext(runCtx, "go", args...)
	cmd.Dir = cmdDir
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr limitedBuffer
	stdout.limit = testRunMaxCaptureBytes
	stderr.limit = testRunMaxCaptureBytes
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	duration := time.Since(start)

	result := parseTestRunOutput(stdout.Bytes())
	result.DurationMS = int(duration.Milliseconds())
	result.TimedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
	result.Packages = affectedPkgs
	result.RawOutput = boundedRawOutput(stdout.Bytes(), stderr.Bytes(), testRunMaxOutputBytes)

	if ctx.Err() != nil {
		result.Success = false
		return result, ctx.Err()
	}

	timedOut := result.TimedOut
	parsedSuccess := result.Success
	exitCode := 0
	if runErr != nil {
		if ee, ok := errors.AsType[*exec.ExitError](runErr); ok {
			exitCode = ee.ExitCode()
		} else if !timedOut {
			result.Success = false
			return result, fmt.Errorf("go test failed to start: %w", runErr)
		} else {
			exitCode = -1
		}
	}

	result.Success = parsedSuccess && runErr == nil && exitCode == 0 && !timedOut

	if timedOut {
		if result.Summary == "" {
			result.Summary = fmt.Sprintf("timed out after %ds", timeout)
		} else {
			result.Summary += " (timed out)"
		}
		return result, nil
	}
	if parsedSuccess && !result.Success && exitCode != 0 {
		result.Summary += fmt.Sprintf(" — go test exited with code %d", exitCode)
	}

	// go test exits non-zero for any failure — we already captured the
	// structured outcome, so we don't propagate ExitError here. Anything
	// else (binary missing, permission error) is a real error.
	return result, nil
}

// boundedRawOutput merges stdout and stderr into a single raw-output string
// capped at limit bytes, truncating on a rune boundary and keeping the
// truncation marker within the limit.
func boundedRawOutput(stdout, stderr []byte, limit int) string {
	var buf limitedBuffer
	buf.limit = limit
	_, _ = buf.Write(stdout)
	if len(stderr) > 0 {
		if len(stdout) > 0 {
			_, _ = buf.Write([]byte("\n"))
		}
		_, _ = buf.Write([]byte("STDERR:\n"))
		_, _ = buf.Write(stderr)
	}
	if buf.truncated {
		const marker = "\n... (truncated)"
		max := limit - len(marker)
		if max < 0 {
			max = 0
		}
		if len(buf.buf) > max {
			cut := max
			if cut > len(buf.buf) {
				cut = len(buf.buf)
			}
			for cut > 0 && cut < len(buf.buf) && !utf8.RuneStart(buf.buf[cut]) {
				cut--
			}
			buf.buf = buf.buf[:cut]
		}
		buf.buf = append(buf.buf, marker...)
	}
	return string(buf.buf)
}

// resolveTestTarget converts the requested dir into a `go test` target while
// rejecting paths that escape the project root.
func resolveTestTarget(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" || dir == "./..." {
		return "./...", nil
	}

	if filepath.IsAbs(dir) {
		return "", fmt.Errorf("dir must be a relative path, got %q", dir)
	}

	cleaned := filepath.Clean(dir)
	// Reject any traversal that reaches or climbs above the project root.
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("dir %q escapes the project root", dir)
	}

	// Use ./<dir> so `go test` interprets it as a relative package path
	// rather than an import path. If the caller already asked for a
	// recursive target with "/...", preserve it.
	if strings.HasSuffix(dir, "/...") {
		return "./" + cleaned, nil
	}
	return "./" + cleaned, nil
}

// parseTestRunOutput consumes `go test -json` stdout line-by-line and builds
// the per-test summary. Using bufio.Reader avoids Scanner's fixed token limit,
// which silently stopped parsing long output lines.
func parseTestRunOutput(stdout []byte) domain.TestRunResult {
	type caseKey struct {
		pkg, name string
	}
	cases := make(map[caseKey]*domain.TestCaseResult)
	order := make([]caseKey, 0)
	packageSet := make(map[string]struct{})
	pkgFailure := make(map[string]bool)
	testFailedPkg := make(map[string]bool)

	reader := bufio.NewReader(bytes.NewReader(stdout))
	for {
		line, err := reader.ReadBytes('\n')
		line = bytes.TrimSuffix(line, []byte{'\n'})
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if len(line) > 0 && line[0] == '{' {
			var ev testEvent
			if jerr := json.Unmarshal(line, &ev); jerr == nil {
				if ev.Package != "" {
					packageSet[ev.Package] = struct{}{}
				}
				if ev.Test == "" {
					// package-level events: record per package so a failing
					// test's package-level fail is not misreported as a
					// separate build/run failure, and build-fail + fail for
					// the same package count once.
					if ev.Action == "fail" || ev.Action == "build-fail" {
						pkgFailure[ev.Package] = true
					}
				} else {
					key := caseKey{pkg: ev.Package, name: ev.Test}
					tc, ok := cases[key]
					if !ok {
						tc = &domain.TestCaseResult{Package: ev.Package, Name: ev.Test}
						cases[key] = tc
						order = append(order, key)
					}
					switch ev.Action {
					case "output":
						out := strings.TrimRight(ev.Output, "\n")
						if tc.FailureFile == "" {
							if m := testFailureLineRegex.FindStringSubmatch(out); m != nil {
								tc.FailureFile = m[1]
								if ln, aerr := strconv.Atoi(m[2]); aerr == nil {
									tc.FailureLine = ln
								}
								tc.FailureMessage = strings.TrimSpace(m[3])
							}
						}
						tc.OutputLines = append(tc.OutputLines, out)
					case "pass":
						tc.Status = "pass"
						tc.ElapsedMS = int(ev.Elapsed * 1000)
					case "fail":
						tc.Status = "fail"
						tc.ElapsedMS = int(ev.Elapsed * 1000)
						testFailedPkg[ev.Package] = true
					case "skip":
						tc.Status = "skip"
						tc.ElapsedMS = int(ev.Elapsed * 1000)
					}
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				// bytes.Reader only yields io.EOF, but never report success
				// if a future source surfaces a read error.
				pkgFailure[""] = true
			}
			break
		}
	}

	tests := make([]domain.TestCaseResult, 0, len(order))
	passed, failed, skipped := 0, 0, 0
	for _, key := range order {
		tc := cases[key]
		// Tests left without a terminal action are treated as failed
		// (the most common cause is a timeout killing the run mid-test).
		if tc.Status == "" {
			tc.Status = "fail"
		}
		switch tc.Status {
		case "pass":
			passed++
			tc.OutputLines = nil
		case "skip":
			skipped++
			tc.OutputLines = nil
		case "fail":
			failed++
			testFailedPkg[tc.Package] = true
			if len(tc.OutputLines) > testRunMaxOutputLinesPerTest {
				tc.OutputLines = tc.OutputLines[:testRunMaxOutputLinesPerTest]
			}
		}
		tests = append(tests, *tc)
	}

	pkgFailed := 0
	for pkg := range pkgFailure {
		if !testFailedPkg[pkg] {
			pkgFailed++
		}
	}

	// Sum only top-level tests: a parent test's Elapsed already includes every
	// subtest's time, so counting subtests too would double-count.
	totalSeconds := 0.0
	for _, t := range tests {
		if strings.Contains(t.Name, "/") {
			continue
		}
		totalSeconds += float64(t.ElapsedMS) / 1000.0
	}

	pkgNoun := "package"
	if len(packageSet) != 1 {
		pkgNoun = "packages"
	}
	summary := fmt.Sprintf("%d passed, %d failed in %d %s (%.1fs)", passed, failed, len(packageSet), pkgNoun, totalSeconds)
	if skipped > 0 {
		summary = fmt.Sprintf("%d passed, %d failed, %d skipped in %d %s (%.1fs)", passed, failed, skipped, len(packageSet), pkgNoun, totalSeconds)
	}
	if pkgFailed > 0 {
		summary += fmt.Sprintf(" — %d package(s) failed to build or run", pkgFailed)
	}

	return domain.TestRunResult{
		Success: failed == 0 && pkgFailed == 0,
		Tests:   tests,
		Summary: summary,
	}
}

// resolveSymbolTargets maps a list of "pkg.FuncName" (or bare "FuncName")
// symbols to their owning package directories and builds a combined -run
// regexp that matches all derived test function names (^TestFuncName).
func (h *SurgeonQueriesHandler) resolveSymbolTargets(ctx context.Context, symbols []string) (targets []string, runFilter string, err error) {
	dirSet := make(map[string]struct{})
	var runParts []string
	baseDir := h.rootDir()
	if baseDir == "" {
		baseDir = "."
	}

	for _, sym := range symbols {
		pkgName, funcName := parseSymbolRef(sym)
		if funcName == "" {
			return nil, "", fmt.Errorf("invalid symbol %q: expected 'FuncName' or 'pkg.FuncName'", sym)
		}

		results, findErr := h.FindSymbols(ctx, domain.SymbolQuery{
			PackageName: pkgName,
			Name:        funcName,
		}, ".")
		if findErr != nil {
			return nil, "", findErr
		}
		if len(results) == 0 {
			return nil, "", fmt.Errorf("symbol %q not found in project", sym)
		}

		for _, r := range results {
			dir := filepath.Dir(r.File)
			if filepath.IsAbs(dir) {
				rel, relErr := filepath.Rel(baseDir, dir)
				if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					continue
				}
				dir = rel
			}
			key := dir
			if _, seen := dirSet[key]; !seen {
				dirSet[key] = struct{}{}
				if dir == "." || dir == "" {
					targets = append(targets, ".")
				} else {
					targets = append(targets, "./"+filepath.ToSlash(dir))
				}
			}
		}

		runParts = append(runParts, "^Test"+regexp.QuoteMeta(funcName))
	}

	if len(dirSet) == 0 {
		return nil, "", fmt.Errorf("no packages found for symbols %v", symbols)
	}

	runFilter = strings.Join(runParts, "|")
	return targets, runFilter, nil
}

// parseSymbolRef splits "pkg.FuncName" into ("pkg", "FuncName").
// A bare "FuncName" with no dot returns ("", "FuncName").
func parseSymbolRef(sym string) (pkg, name string) {
	sym = strings.TrimSpace(sym)
	if i := strings.LastIndex(sym, "."); i >= 0 {
		return sym[:i], sym[i+1:]
	}
	return "", sym
}
