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

// TestWriteFile_InvalidatesModuleIndex asserts creating a new package through
// WriteFile makes it resolvable for subsequent writes in the same process.
func TestWriteFile_InvalidatesModuleIndex(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("MCP_WORKTREE_ROOT", "")
	t.Setenv("GO_SURGEON_ROOT", tmpDir)

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "go.mod"),
		[]byte("module example.com/inv\n\ngo 1.26\n"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "internal", "app"), 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "internal", "newpkg"), 0755))

	fs := filesystem.NewFileSystem()

	// This write primes the module index; internal/newpkg does not exist yet.
	_, err := fs.WriteFile(context.Background(), "internal/newpkg/newpkg.go",
		[]byte("package newpkg\n\nfunc Ready() bool { return true }\n"))
	require.NoError(t, err)

	// The next write must see the newly created package in a fresh index.
	_, err = fs.WriteFile(context.Background(), "internal/app/app.go",
		[]byte("package app\n\nfunc F() bool { return newpkg.Ready() }\n"))
	require.NoError(t, err)

	written, err := os.ReadFile(filepath.Join(tmpDir, "internal", "app", "app.go"))
	require.NoError(t, err)
	assert.Contains(t, string(written), "example.com/inv/internal/newpkg")
}

// TestWriteFile_DoesNotImportPackageForSiblingVar asserts a package-level
// declaration in a sibling file (here a var named like a local package) is not
// mistaken for an unresolved package qualifier.
func TestWriteFile_DoesNotImportPackageForSiblingVar(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("MCP_WORKTREE_ROOT", "")
	t.Setenv("GO_SURGEON_ROOT", tmpDir)

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "go.mod"),
		[]byte("module example.com/sibling\n\ngo 1.26\n"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "internal", "store"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "internal", "store", "store.go"),
		[]byte("package store\n\nfunc Get() string { return \"\" }\n"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "internal", "app"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "internal", "app", "types.go"),
		[]byte("package app\n\ntype helper struct{}\n\nfunc (helper) Get() string { return \"\" }\n\nvar store = helper{}\n"), 0644))

	fs := filesystem.NewFileSystem()
	added, err := fs.WriteFile(context.Background(), "internal/app/app.go",
		[]byte("package app\n\nfunc F() string { return store.Get() }\n"))
	require.NoError(t, err)

	written, err := os.ReadFile(filepath.Join(tmpDir, "internal", "app", "app.go"))
	require.NoError(t, err)
	assert.NotContains(t, string(written), "example.com/sibling/internal/store",
		"sibling package-level var must not trigger a local import")
	assert.NotContains(t, added, "example.com/sibling/internal/store")
	assert.Contains(t, string(written), "store.Get()")
}

// TestBuildModuleIndex_SkipsBuildTaggedFiles asserts files like
// `//go:build ignore` do not contribute packages or exports to the index.
func TestBuildModuleIndex_SkipsBuildTaggedFiles(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("MCP_WORKTREE_ROOT", "")
	t.Setenv("GO_SURGEON_ROOT", tmpDir)

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "go.mod"),
		[]byte("module example.com/tags\n\ngo 1.26\n"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "internal", "ignored"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "internal", "ignored", "ignored.go"),
		[]byte("//go:build ignore\n\npackage ignored\n\nfunc Get() string { return \"\" }\n"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "internal", "app"), 0755))

	fs := filesystem.NewFileSystem()
	added, err := fs.WriteFile(context.Background(), "internal/app/app.go",
		[]byte("package app\n\nfunc F() string { return ignored.Get() }\n"))
	require.NoError(t, err)

	written, err := os.ReadFile(filepath.Join(tmpDir, "internal", "app", "app.go"))
	require.NoError(t, err)
	assert.NotContains(t, string(written), "example.com/tags/internal/ignored")
	assert.NotContains(t, added, "example.com/tags/internal/ignored")
}
