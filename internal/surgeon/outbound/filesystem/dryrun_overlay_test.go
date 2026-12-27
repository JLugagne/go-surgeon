package filesystem_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/JLugagne/go-surgeon/internal/surgeon/outbound/filesystem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDryRun_NormalizesPathsAndOverlaysEntries asserts the dry-run filesystem
// keys pending writes/deletes/dirs by the same root-anchored path the real
// filesystem uses, and overlays them in ReadDir/IsDir.
func TestDryRun_NormalizesPathsAndOverlaysEntries(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	elsewhere := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "pkg"), 0755))
	t.Setenv("MCP_WORKTREE_ROOT", "")
	t.Setenv("GO_SURGEON_ROOT", root)
	t.Chdir(elsewhere)

	dry := filesystem.NewDryRunFileSystem(filesystem.NewFileSystem())

	_, err := dry.WriteFile(ctx, "pkg/a.txt", []byte("hello"))
	require.NoError(t, err)

	data, err := dry.ReadFile(ctx, "pkg/a.txt")
	require.NoError(t, err)
	assert.Equal(t, "hello", string(data))

	entries, err := dry.ReadDir(ctx, "pkg")
	require.NoError(t, err)
	assert.Contains(t, entries, "a.txt")

	require.NoError(t, dry.MkdirAll(ctx, "newdir/nested"))
	isDir, err := dry.IsDir(ctx, "newdir/nested")
	require.NoError(t, err)
	assert.True(t, isDir, "pending MkdirAll directory must report as a directory")
	isDir, err = dry.IsDir(ctx, "newdir")
	require.NoError(t, err)
	assert.True(t, isDir)

	require.NoError(t, dry.DeleteFile(ctx, "pkg/a.txt"))
	_, err = dry.ReadFile(ctx, "pkg/a.txt")
	assert.True(t, os.IsNotExist(err))
	entries, err = dry.ReadDir(ctx, "pkg")
	require.NoError(t, err)
	assert.NotContains(t, entries, "a.txt")

	// Nothing may have been written to disk.
	_, err = os.Stat(filepath.Join(root, "pkg", "a.txt"))
	assert.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(root, "newdir"))
	assert.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(elsewhere, "pkg"))
	assert.True(t, os.IsNotExist(err))
}

// TestDryRun_WriteFileAppliesGoImportsAnchoredOnRoot asserts applyGoImports in
// dry-run mode resolves local imports using the root-normalized path rather
// than interpreting a relative path against cwd.
func TestDryRun_WriteFileAppliesGoImportsAnchoredOnRoot(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	elsewhere := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"),
		[]byte("module example.com/drymod\n\ngo 1.26\n"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "internal", "store"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "internal", "store", "store.go"),
		[]byte("package store\n\nfunc Get() string { return \"\" }\n"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "internal", "app"), 0755))
	t.Setenv("MCP_WORKTREE_ROOT", "")
	t.Setenv("GO_SURGEON_ROOT", root)
	t.Chdir(elsewhere)

	dry := filesystem.NewDryRunFileSystem(filesystem.NewFileSystem())
	added, err := dry.WriteFile(ctx, "internal/app/app.go",
		[]byte("package app\n\nfunc F() string { return store.Get() }\n"))
	require.NoError(t, err)
	assert.Contains(t, added, "example.com/drymod/internal/store")

	content, err := dry.ReadFile(ctx, "internal/app/app.go")
	require.NoError(t, err)
	assert.Contains(t, string(content), "example.com/drymod/internal/store")
}
