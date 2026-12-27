package queries

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingFS is a real-filesystem-backed FileSystem that counts ReadFile calls
// so tests can prove cached queries do not re-read every source file.
type countingFS struct {
	mu    sync.Mutex
	reads map[string]int
}

func newCountingFS() *countingFS {
	return &countingFS{reads: make(map[string]int)}
}

func (c *countingFS) ReadFile(_ context.Context, path string) ([]byte, error) {
	c.mu.Lock()
	c.reads[path]++
	c.mu.Unlock()
	return os.ReadFile(path)
}

func (c *countingFS) WriteFile(_ context.Context, _ string, _ []byte) ([]string, error) {
	return nil, nil
}
func (c *countingFS) ReadDir(_ context.Context, _ string) ([]string, error) { return nil, nil }
func (c *countingFS) IsDir(_ context.Context, _ string) (bool, error)       { return false, nil }
func (c *countingFS) MkdirAll(_ context.Context, _ string) error            { return nil }
func (c *countingFS) DeleteFile(_ context.Context, _ string) error          { return nil }

func (c *countingFS) readCount(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads[path]
}

func TestParseFileCache_ReusedAcrossFindSymbolsAndGraph(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module example.com/cachemod\n\ngo 1.25\n"), 0644))
	pkgDir := filepath.Join(dir, "pkg")
	require.NoError(t, os.MkdirAll(pkgDir, 0755))
	srcPath := filepath.Join(pkgDir, "a.go")
	require.NoError(t, os.WriteFile(srcPath, []byte(`// Package pkg is cached.
package pkg

import "example.com/cachemod/internal/dep"

// Foo does foo.
func Foo() string { return dep.Value() }
`), 0644))

	fs := newCountingFS()
	h := NewSurgeonQueriesHandler(fs)
	ctx := context.Background()

	first, err := h.FindSymbols(ctx, domain.SymbolQuery{Name: "Foo", Context: "file"}, dir)
	require.NoError(t, err)
	require.Len(t, first, 1)
	assert.Equal(t, 1, fs.readCount(srcPath))
	hits1, misses1 := h.parseCache.stats()
	assert.Equal(t, int64(1), misses1)
	assert.Equal(t, int64(0), hits1)

	second, err := h.FindSymbols(ctx, domain.SymbolQuery{Name: "Foo", Context: "file"}, dir)
	require.NoError(t, err)
	require.Len(t, second, 1)
	assert.Equal(t, 1, fs.readCount(srcPath), "second FindSymbols must reuse the cached parse")
	hits2, misses2 := h.parseCache.stats()
	assert.Equal(t, misses1, misses2, "second FindSymbols must not miss")
	assert.Greater(t, hits2, hits1)

	pkgs, err := h.Graph(ctx, domain.GraphOptions{
		Dir:     dir,
		Symbols: true,
		Summary: true,
		Deps:    true,
	})
	require.NoError(t, err)
	require.Len(t, pkgs, 1)
	assert.Contains(t, pkgs[0].Summary, "is cached")
	assert.Contains(t, pkgs[0].Deps, "internal/dep")
	require.NotEmpty(t, pkgs[0].Files)
	assert.Contains(t, strings.Join(pkgs[0].Files[0].Symbols, "\n"), "func Foo() string")

	assert.Equal(t, 1, fs.readCount(srcPath), "Graph must reuse the cached parse")
	hits3, misses3 := h.parseCache.stats()
	assert.Equal(t, misses2, misses3, "Graph must hit the existing cache entry")
	assert.Greater(t, hits3, hits2)
}

func TestParseFileCache_InvalidatesOnEdit(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "a.go")
	require.NoError(t, os.WriteFile(srcPath, []byte("package p\n\nfunc Foo() {}\n"), 0644))

	fs := newCountingFS()
	h := NewSurgeonQueriesHandler(fs)
	ctx := context.Background()

	res, err := h.FindSymbols(ctx, domain.SymbolQuery{Name: "Foo"}, dir)
	require.NoError(t, err)
	require.Len(t, res, 1)
	_, missesBefore := h.parseCache.stats()
	assert.Equal(t, int64(1), missesBefore)

	// Same-size edit with a bumped mtime: key validation must still invalidate.
	require.NoError(t, os.WriteFile(srcPath, []byte("package p\n\nfunc Bar() {}\n"), 0644))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(srcPath, future, future))

	res, err = h.FindSymbols(ctx, domain.SymbolQuery{Name: "Bar"}, dir)
	require.NoError(t, err)
	require.Len(t, res, 1)
	assert.Equal(t, "Bar", res[0].Name)
	_, missesAfter := h.parseCache.stats()
	assert.Equal(t, missesBefore+1, missesAfter, "edited file must miss the cache")
	assert.Equal(t, 2, fs.readCount(srcPath), "edited file must be re-read")
}

func TestGraph_ParsesEachFileOncePerCall(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module example.com/graphcache\n\ngo 1.25\n"), 0644))
	pkgDir := filepath.Join(dir, "pkg")
	require.NoError(t, os.MkdirAll(pkgDir, 0755))
	docPath := filepath.Join(pkgDir, "doc.go")
	srcPath := filepath.Join(pkgDir, "a.go")
	require.NoError(t, os.WriteFile(docPath, []byte("// Package pkg docs.\npackage pkg\n"), 0644))
	require.NoError(t, os.WriteFile(srcPath, []byte(`package pkg

import "example.com/graphcache/internal/dep"

func Foo() string { return dep.Value() }
`), 0644))

	fs := newCountingFS()
	h := NewSurgeonQueriesHandler(fs)
	ctx := context.Background()

	_, err := h.Graph(ctx, domain.GraphOptions{
		Dir:     dir,
		Symbols: true,
		Summary: true,
		Deps:    true,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, fs.readCount(docPath), "doc.go should be read/parsed once per Graph call")
	assert.Equal(t, 1, fs.readCount(srcPath), "a.go should be read/parsed once per Graph call")
	_, misses := h.parseCache.stats()
	assert.Equal(t, int64(2), misses)

	_, err = h.Graph(ctx, domain.GraphOptions{
		Dir:     dir,
		Symbols: true,
		Summary: true,
		Deps:    true,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, fs.readCount(docPath))
	assert.Equal(t, 1, fs.readCount(srcPath))
	_, missesAgain := h.parseCache.stats()
	assert.Equal(t, misses, missesAgain)
}

func TestParseFileCache_BoundedLRU(t *testing.T) {
	dir := t.TempDir()
	paths := make([]string, 3)
	for i, name := range []string{"a.go", "b.go", "c.go"} {
		paths[i] = filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(paths[i], []byte("package p\n\nfunc "+string(rune('A'+i))+"() {}\n"), 0644))
	}
	h := NewSurgeonQueriesHandler(newCountingFS())
	h.parseCache.mu.Lock()
	h.parseCache.max = 2
	h.parseCache.mu.Unlock()

	ctx := context.Background()
	for _, path := range paths {
		_, err := h.parseFileCached(ctx, path)
		require.NoError(t, err)
	}
	assert.Equal(t, 2, h.parseCache.size(), "cache must not retain more than max entries")
}

func TestParseFileCache_ConcurrentQueries(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module example.com/concurrent\n\ngo 1.25\n"), 0644))
	pkgDir := filepath.Join(dir, "pkg")
	require.NoError(t, os.MkdirAll(pkgDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "a.go"),
		[]byte("// Package pkg docs.\npackage pkg\n\n// Foo is foo.\nfunc Foo() {}\n"), 0644))

	h := NewSurgeonQueriesHandler(newCountingFS())
	ctx := context.Background()
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for range workers {
		wg.Go(func() {
			for range 3 {
				if _, err := h.FindSymbols(ctx, domain.SymbolQuery{Name: "Foo", Context: "file"}, dir); err != nil {
					errs <- err
					return
				}
				if _, err := h.Graph(ctx, domain.GraphOptions{
					Dir: dir, Symbols: true, Summary: true, Deps: true,
				}); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	hits, misses := h.parseCache.stats()
	assert.Greater(t, hits, int64(0))
	assert.Greater(t, misses, int64(0))
}

type mapFS struct {
	files map[string][]byte
}

func (m *mapFS) ReadFile(_ context.Context, path string) ([]byte, error) {
	if data, ok := m.files[path]; ok {
		return data, nil
	}
	return nil, os.ErrNotExist
}
func (m *mapFS) WriteFile(_ context.Context, _ string, _ []byte) ([]string, error) {
	return nil, nil
}
func (m *mapFS) ReadDir(_ context.Context, _ string) ([]string, error) { return nil, nil }
func (m *mapFS) IsDir(_ context.Context, _ string) (bool, error)       { return false, nil }
func (m *mapFS) MkdirAll(_ context.Context, _ string) error            { return nil }
func (m *mapFS) DeleteFile(_ context.Context, _ string) error          { return nil }

func TestParseFileCache_StatFailureSkipsCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.go")
	code := "package p\n\nfunc Foo() {}\n"
	fs := &mapFS{files: map[string][]byte{path: []byte(code)}}
	h := NewSurgeonQueriesHandler(fs)
	ctx := context.Background()

	for range 2 {
		res, err := h.FindSymbols(ctx, domain.SymbolQuery{Name: "Foo", File: path, AtLine: 3}, "")
		require.NoError(t, err)
		require.Len(t, res, 1)
	}
	hits, misses := h.parseCache.stats()
	assert.Equal(t, int64(0), hits, "un-stattable files must not be cached")
	assert.Equal(t, int64(0), misses)
	assert.Equal(t, 0, h.parseCache.size())
}
