package loader_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/JLugagne/go-surgeon/internal/surgeon/app/loader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoader_InvalidatesOnRootGoFileEdit asserts an edit to a root
// package's Go file invalidates the cache even when go.mod is untouched.
func TestLoader_InvalidatesOnRootGoFileEdit(t *testing.T) {
	dir := writeTinyModule(t)
	l := loader.New()
	ctx := context.Background()

	_, err := l.Load(ctx, dir, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), l.Misses())

	// Rewrite main.go with different content/size and bump its mtime.
	mainGo := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(mainGo, []byte("package main\n\nfunc main() { println(1) }\n"), 0644))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(mainGo, future, future))

	_, err = l.Load(ctx, dir, false)
	require.NoError(t, err)
	assert.Equal(t, int64(0), l.Hits(), "editing a root Go file must force a reload")
	assert.Equal(t, int64(2), l.Misses())
}

// TestLoader_InvalidatesOnGoSumChange asserts go.sum changes invalidate the
// cached graph alongside go.mod.
func TestLoader_InvalidatesOnGoSumChange(t *testing.T) {
	dir := writeTinyModule(t)
	goSum := filepath.Join(dir, "go.sum")
	require.NoError(t, os.WriteFile(goSum, []byte("example.com/foo v1.0.0 h1:abc=\n"), 0644))

	l := loader.New()
	ctx := context.Background()
	_, err := l.Load(ctx, dir, false)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(goSum, []byte("example.com/foo v1.0.1 h1:def=\n"), 0644))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(goSum, future, future))

	_, err = l.Load(ctx, dir, false)
	require.NoError(t, err)
	assert.Equal(t, int64(0), l.Hits(), "go.sum change must force a reload")
	assert.Equal(t, int64(2), l.Misses())
}

// TestLoader_ConcurrentColdLoadsShareOneLoad asserts per-key single-flight:
// concurrent cold Load calls for the same key run packages.Load once and
// all observe the same cached result.
func TestLoader_ConcurrentColdLoadsShareOneLoad(t *testing.T) {
	dir := writeTinyModule(t)
	l := loader.New()
	ctx := context.Background()

	const workers = 8
	results := make([]*loader.LoadedPackages, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			<-start
			results[i], errs[i] = l.Load(ctx, dir, false)
		})
	}
	close(start)
	wg.Wait()

	first := results[0]
	require.NoError(t, errs[0])
	require.NotNil(t, first)
	for i := 1; i < workers; i++ {
		require.NoError(t, errs[i])
		assert.Same(t, first, results[i], "concurrent cold loads must return the same graph")
	}
	assert.Equal(t, int64(1), l.Misses(), "concurrent cold loads must share one packages.Load")
}

// TestLoader_ZeroValueWorks asserts a Loader built as a zero value (not via
// New) can load, cache and invalidate without panicking.
func TestLoader_ZeroValueWorks(t *testing.T) {
	dir := writeTinyModule(t)
	var l loader.Loader
	ctx := context.Background()

	first, err := l.Load(ctx, dir, false)
	require.NoError(t, err)
	require.NotNil(t, first)

	second, err := l.Load(ctx, dir, false)
	require.NoError(t, err)
	assert.Same(t, first, second)
	assert.Equal(t, int64(1), l.Hits())

	l.Invalidate()
	third, err := l.Load(ctx, dir, false)
	require.NoError(t, err)
	assert.NotSame(t, first, third)
}
