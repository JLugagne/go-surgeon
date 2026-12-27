package loader

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// TestLoader_InvalidateDiscardsInflightResult asserts a load started before
// Invalidate must not insert its (now stale) graph into the cache.
func TestLoader_InvalidateDiscardsInflightResult(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module tmpmod\n\ngo 1.25\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lib.go"), []byte("package tmpmod\n\nfunc Lib() int { return 1 }\n"), 0644))

	orig := loadPackages
	defer func() { loadPackages = orig }()

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	loadPackages = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return orig(cfg, patterns...)
	}

	l := newWithCaps(2, 2)
	ctx := context.Background()
	done := make(chan error, 1)
	go func() {
		_, err := l.Load(ctx, dir, false)
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for packages.Load to start")
	}
	l.Invalidate()
	close(release)
	require.NoError(t, <-done)

	l.mu.Lock()
	_, cached := l.cache[cacheKey{absDir: dir, tests: false, mode: ModeFull}]
	l.mu.Unlock()
	assert.False(t, cached, "a result started before Invalidate must not be cached")

	// Restore the real loader and verify the next load misses and caches.
	loadPackages = orig
	_, err := l.Load(ctx, dir, false)
	require.NoError(t, err)
	assert.Equal(t, int64(2), l.Misses())
}

// TestLoader_ConcurrentColdLoadsSingleFlight asserts packages.Load is only
// invoked once for concurrent cold loads of the same key.
func TestLoader_ConcurrentColdLoadsSingleFlight(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module tmpmod\n\ngo 1.25\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lib.go"), []byte("package tmpmod\n\nfunc Lib() int { return 1 }\n"), 0644))

	orig := loadPackages
	defer func() { loadPackages = orig }()

	var calls atomic.Int32
	loadPackages = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		calls.Add(1)
		time.Sleep(50 * time.Millisecond)
		return orig(cfg, patterns...)
	}

	l := newWithCaps(2, 2)
	ctx := context.Background()
	const workers = 6
	done := make(chan struct{}, workers)
	for range workers {
		go func() {
			defer func() { done <- struct{}{} }()
			_, err := l.Load(ctx, dir, false)
			assert.NoError(t, err)
		}()
	}
	for range workers {
		<-done
	}
	assert.Equal(t, int32(1), calls.Load(), "single-flight must invoke packages.Load once")
	assert.Equal(t, int64(1), l.Misses())
}
