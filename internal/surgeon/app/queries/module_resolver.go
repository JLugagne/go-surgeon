package queries

import (
	"context"
	"fmt"
	"sync"
	"time"

	"golang.org/x/tools/go/packages"
)

const (
	// moduleResolverTTL bounds how long a resolved module stays cached.
	moduleResolverTTL = 5 * time.Minute
	// maxModuleResolverEntries bounds the number of cached path/module
	// aliases so a long-running process cannot grow the map without bound.
	maxModuleResolverEntries = 64
)

// ModuleInfo describes a resolved Go module.
type ModuleInfo struct {
	Path    string // e.g. "github.com/spf13/cobra"
	Version string // e.g. "v1.10.2"
	Dir     string // absolute path to module root on disk
}

type moduleCacheEntry struct {
	info     *ModuleInfo
	lastUsed time.Time
}

type moduleResolveCall struct {
	done chan struct{}
	info *ModuleInfo
	err  error
	gen  uint64
}

// moduleResolver caches import path → ModuleInfo lookups with a bounded
// TTL cache that is cleared whenever the project's go.mod changes.
type moduleResolver struct {
	mu        sync.Mutex
	cache     map[string]*moduleCacheEntry
	inflight  map[string]*moduleResolveCall
	gen       uint64
	dir       string // base directory for `go list`; "" means "."
	goModPath string
	goModTime time.Time
}

func newModuleResolverIn(dir string) *moduleResolver {
	return &moduleResolver{
		cache:    make(map[string]*moduleCacheEntry),
		inflight: make(map[string]*moduleResolveCall),
		dir:      dir,
	}
}

func (r *moduleResolver) baseDir() string {
	if r.dir == "" {
		return "."
	}
	return r.dir
}

func (r *moduleResolver) ensureInitLocked() {
	if r.cache == nil {
		r.cache = make(map[string]*moduleCacheEntry)
	}
	if r.inflight == nil {
		r.inflight = make(map[string]*moduleResolveCall)
	}
}

func (r *moduleResolver) sweepLocked(now time.Time) {
	for key, entry := range r.cache {
		if now.Sub(entry.lastUsed) > moduleResolverTTL {
			delete(r.cache, key)
		}
	}
}

func (r *moduleResolver) putLocked(key string, info *ModuleInfo, now time.Time) {
	r.cache[key] = &moduleCacheEntry{info: info, lastUsed: now}
	if info.Path != "" && info.Path != key {
		r.cache[info.Path] = &moduleCacheEntry{info: info, lastUsed: now}
	}
	for len(r.cache) > maxModuleResolverEntries {
		var oldestKey string
		var oldest time.Time
		for k, e := range r.cache {
			if oldestKey == "" || e.lastUsed.Before(oldest) {
				oldestKey, oldest = k, e.lastUsed
			}
		}
		if oldestKey == "" {
			break
		}
		delete(r.cache, oldestKey)
	}
}

// Resolve looks up a module by import path and returns its root directory on
// disk. The lookup is performed from the project root (anchored on the
// captured filesystem root when set), so the project's go.mod determines
// which version is selected (handles replace directives and vendoring).
func (r *moduleResolver) Resolve(ctx context.Context, importPath string) (*ModuleInfo, error) {
	baseDir := r.baseDir()
	goModPath, goModTime := goModStamp(baseDir)
	now := time.Now()

	r.mu.Lock()
	r.ensureInitLocked()
	if r.goModPath != goModPath || !r.goModTime.Equal(goModTime) {
		r.gen++
		r.cache = make(map[string]*moduleCacheEntry)
		r.goModPath = goModPath
		r.goModTime = goModTime
	}
	r.sweepLocked(now)
	if entry, ok := r.cache[importPath]; ok {
		entry.lastUsed = now
		info := entry.info
		r.mu.Unlock()
		return info, nil
	}
	gen := r.gen
	if call, ok := r.inflight[importPath]; ok && call.gen == gen {
		r.mu.Unlock()
		select {
		case <-call.done:
			return call.info, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &moduleResolveCall{done: make(chan struct{}), gen: gen}
	r.inflight[importPath] = call
	r.mu.Unlock()

	info, err := resolveModuleViaPackages(ctx, baseDir, importPath)

	r.mu.Lock()
	if current, ok := r.inflight[importPath]; ok && current == call {
		delete(r.inflight, importPath)
	}
	if err == nil && r.gen == gen {
		r.putLocked(importPath, info, time.Now())
	}
	call.info = info
	call.err = err
	close(call.done)
	r.mu.Unlock()

	return info, err
}

func resolveModuleViaPackages(ctx context.Context, baseDir, importPath string) (*ModuleInfo, error) {
	cfg := &packages.Config{
		Mode:    packages.NeedModule | packages.NeedName,
		Context: ctx,
		Dir:     baseDir,
	}
	pkgs, err := packages.Load(cfg, importPath)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve module %q: %w", importPath, err)
	}
	if len(pkgs) == 0 || pkgs[0].Module == nil {
		return nil, fmt.Errorf("module %q is not a dependency of this project; check go.mod or run 'go list -m all' to see available modules", importPath)
	}

	mod := pkgs[0].Module
	if mod.Dir == "" {
		return nil, fmt.Errorf("could not determine source directory for module %q; try running 'go mod download'", importPath)
	}

	return &ModuleInfo{
		Path:    mod.Path,
		Version: mod.Version,
		Dir:     mod.Dir,
	}, nil
}
