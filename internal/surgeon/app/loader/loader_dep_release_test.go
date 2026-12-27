package loader_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/JLugagne/go-surgeon/internal/surgeon/app/loader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// TestLoader_ReleasesDependencySyntaxAndTypeInfo pins the heap contract:
// after Load, neither root nor dependency packages retain syntax trees,
// and root TypesInfo keeps only the Defs and Uses maps consumed by
// find_references, find_definition and rename. NeedDeps is omitted from
// DefaultMode so dependencies are not parsed from source in the first
// place, but any payloads attached to reachable imports are still pruned.
func TestLoader_ReleasesDependencySyntaxAndTypeInfo(t *testing.T) {
	depDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(depDir, "go.mod"), []byte("module example.com/dep\n\ngo 1.25\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(depDir, "dep.go"), []byte("package dep\n\nfunc Value() int { return 1 }\n"), 0644))

	mainDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(mainDir, "go.mod"), []byte(
		"module example.com/main\n\ngo 1.25\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => "+depDir+"\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(mainDir, "main.go"), []byte(
		"package main\n\nimport \"example.com/dep\"\n\nfunc main() { _ = dep.Value() }\n"), 0644))

	l := loader.New()
	loaded, err := l.Load(context.Background(), mainDir, false)
	require.NoError(t, err)

	var root *packages.Package
	for _, p := range loaded.Pkgs {
		if p.PkgPath == "example.com/main" {
			root = p
		}
	}
	require.NotNil(t, root, "root package must be returned by Load")
	assert.Nil(t, root.Syntax, "root syntax must be released before caching")
	require.NotNil(t, root.TypesInfo, "root type info must be retained")
	assert.Nil(t, root.TypesInfo.Types, "unused root Types map must be released")
	assert.Nil(t, root.TypesInfo.Selections, "unused root Selections map must be released")
	assert.Nil(t, root.TypesInfo.Implicits, "unused root Implicits map must be released")
	assert.Nil(t, root.TypesInfo.Scopes, "unused root Scopes map must be released")
	assert.Nil(t, root.TypesInfo.Instances, "unused root Instances map must be released")
	assert.NotNil(t, root.TypesInfo.Defs, "root Defs must be retained")
	assert.NotNil(t, root.TypesInfo.Uses, "root Uses must be retained")

	dep := root.Imports["example.com/dep"]
	require.NotNil(t, dep, "dependency must be reachable through Imports")
	assert.Nil(t, dep.Syntax, "dependency syntax must be released before caching")
	assert.Nil(t, dep.TypesInfo, "dependency type info must be released before caching")
	assert.NotNil(t, dep.Types, "dependency types must stay reachable through the roots")
}
