package queries_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JLugagne/go-surgeon/internal/surgeon/app/queries"
	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
	"github.com/JLugagne/go-surgeon/internal/surgeon/outbound/filesystem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindSymbols_MissingDirReturnsError(t *testing.T) {
	h := queries.NewSurgeonQueriesHandler(&mockFS{files: map[string][]byte{}})
	_, err := h.FindSymbols(context.Background(), domain.SymbolQuery{Name: "X"}, filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no such file")
}

func TestFindSymbols_CanceledContextReturnsError(t *testing.T) {
	h := queries.NewSurgeonQueriesHandler(&mockFS{files: map[string][]byte{}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := h.FindSymbols(ctx, domain.SymbolQuery{Name: "X"}, t.TempDir())
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestGraph_MissingDirReturnsError(t *testing.T) {
	h := queries.NewSurgeonQueriesHandler(&mockFS{files: map[string][]byte{}})
	_, err := h.Graph(context.Background(), domain.GraphOptions{Dir: filepath.Join(t.TempDir(), "missing")})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no such file")
}

func TestGraph_CanceledContextReturnsError(t *testing.T) {
	h := queries.NewSurgeonQueriesHandler(&mockFS{files: map[string][]byte{}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := h.Graph(ctx, domain.GraphOptions{Dir: t.TempDir()})
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

// TestFindDefinition_SurfacesListError asserts a go/packages ListError is
// reported instead of being hidden as symbol-not-found.
func TestFindDefinition_SurfacesListError(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"),
		[]byte("package main\n\nfunc main() {}\n"), 0644))

	h := queries.NewSurgeonQueriesHandler(nil)
	_, err := h.FindDefinition(context.Background(), domain.ReferencesQuery{
		Symbol: domain.SymbolRef{Name: "main"},
		Dir:    dir,
	})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "not found in loaded packages")
	assert.Contains(t, err.Error(), "pattern")
}

// TestBuildCheck_AffectedByWorksOutsideModuleRoot asserts affected_by loads
// packages from the module root discovered from the file itself rather than
// assuming cwd is the module root, and runs go build there.
func TestBuildCheck_AffectedByWorksOutsideModuleRoot(t *testing.T) {
	dir := t.TempDir()
	writeGoModule(t, dir, map[string]string{
		"leaf/leaf.go":   "package leaf\n\nfunc Zero() int { return 0 }\n",
		"other/other.go": "package other\n\nfunc One() int { return 1 }\n",
	})
	target := filepath.Join(dir, "leaf", "leaf.go")

	// Deliberately stay in the repository cwd, not dir.
	h := newBuildCheckHandler()
	res, err := h.BuildCheck(context.Background(), domain.BuildCheckRequest{AffectedBy: target})
	require.NoError(t, err)
	assert.True(t, res.Success, "raw=%s", res.RawOutput)
	require.Len(t, res.Packages, 1)
	assert.Contains(t, res.Packages[0], "leaf")
}

// TestComputeAffectedPackages_HonorsBuildTags asserts build tags reach the
// package loader used for the reverse-dependency closure.
func TestComputeAffectedPackages_HonorsBuildTags(t *testing.T) {
	dir := t.TempDir()
	writeGoModule(t, dir, map[string]string{
		"shared/s.go": "package shared\n\nfunc V() int { return 1 }\n",
		"tagged/t.go": "//go:build custom\n\npackage tagged\n\nimport \"example.com/buildcheck/shared\"\n\nfunc T() int { return shared.V() }\n",
	})
	target := filepath.Join(dir, "shared", "s.go")

	runInDir(t, dir, func() {
		h := newBuildCheckHandler()
		without, err := h.ComputeAffectedPackages(context.Background(), target, false)
		require.NoError(t, err)
		assert.NotContains(t, strings.Join(without, " "), "tagged")

		with, err := h.ComputeAffectedPackages(context.Background(), target, false, "custom")
		require.NoError(t, err)
		joined := strings.Join(with, " ")
		assert.Contains(t, joined, "shared")
		assert.Contains(t, joined, "tagged")
	})
}

func TestBuildCheck_CanceledParentContextReturnsCtxErr(t *testing.T) {
	dir := t.TempDir()
	writeGoModule(t, dir, map[string]string{
		"pkg/ok.go": "package pkg\n\nfunc F() int { return 1 }\n",
	})
	runInDir(t, dir, func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		h := newBuildCheckHandler()
		_, err := h.BuildCheck(ctx, domain.BuildCheckRequest{Dir: "./pkg"})
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestTestRun_CanceledParentContextReturnsCtxErr(t *testing.T) {
	setupTestModule(t, "package testmod\n\nimport \"testing\"\n\nfunc TestTrivial(t *testing.T) {}\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := newHandler(t)
	_, err := h.TestRun(ctx, domain.TestRunRequest{})
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

// TestQueries_AnchorPathsOnCapturedRoot asserts walkers, package loading and
// go commands resolve relative paths against GO_SURGEON_ROOT when cwd differs.
func TestQueries_AnchorPathsOnCapturedRoot(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	elsewhere := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"),
		[]byte("module example.com/rootmod\n\ngo 1.25\n"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "pkg"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "pkg", "foo.go"),
		[]byte("package pkg\n\nfunc Foo() int { return 1 }\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "pkg", "foo_test.go"),
		[]byte("package pkg\n\nimport \"testing\"\n\nfunc TestFoo(t *testing.T) { if Foo() != 1 { t.Fatal(\"bad\") } }\n"), 0644))

	t.Setenv("MCP_WORKTREE_ROOT", "")
	t.Setenv("GO_SURGEON_ROOT", root)
	t.Chdir(elsewhere)

	fs := filesystem.NewFileSystem()
	h := queries.NewSurgeonQueriesHandler(fs)

	results, err := h.FindSymbols(ctx, domain.SymbolQuery{Name: "Foo"}, ".")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.True(t, strings.HasPrefix(filepath.Clean(results[0].File), filepath.Clean(root)),
		"symbol file should resolve under captured root, got %q", results[0].File)

	pkgs, err := h.Graph(ctx, domain.GraphOptions{Dir: ".", Symbols: true})
	require.NoError(t, err)
	require.NotEmpty(t, pkgs)
	foundPkg := false
	for _, p := range pkgs {
		if p.Path == filepath.Join(root, "pkg") {
			foundPkg = true
		}
	}
	assert.True(t, foundPkg, "graph should discover packages under root, got %+v", pkgs)

	def, err := h.FindDefinition(ctx, domain.ReferencesQuery{
		Symbol: domain.SymbolRef{Name: "Foo"},
		Dir:    ".",
	})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(filepath.Clean(def.Definition.File), filepath.Clean(root)),
		"definition should live under captured root, got %q", def.Definition.File)

	build, err := h.BuildCheck(ctx, domain.BuildCheckRequest{Dir: "./pkg"})
	require.NoError(t, err)
	assert.True(t, build.Success, "raw=%s", build.RawOutput)

	testRes, err := h.TestRun(ctx, domain.TestRunRequest{Dir: "./pkg"})
	require.NoError(t, err)
	assert.True(t, testRes.Success, "raw=%s summary=%s", testRes.RawOutput, testRes.Summary)
}
