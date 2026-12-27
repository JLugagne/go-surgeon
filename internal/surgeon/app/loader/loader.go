package loader

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/tools/go/packages"
)

// loadPackages is a package-level indirection over packages.Load so tests
// can observe and coordinate concurrent loads without reaching into the
// go toolchain.
var loadPackages = packages.Load

// DefaultMode is the packages.Load mode shared by FindReferences,
// FindDefinition and Rename. Keeping it in one place means cache hits
// are guaranteed to satisfy every caller — if you add a bit here, you
// invalidate the cache semantics for all callers equally.
//
// NeedDeps is deliberately omitted: with NeedImports, go/packages still
// type-checks the root packages against export data for their
// dependencies, without parsing or type-checking the dependency graph
// from source. The root package payloads are pruned after loading as
// well (see pruneRootPayloads).
const DefaultMode = packages.NeedName |
	packages.NeedFiles |
	packages.NeedCompiledGoFiles |
	packages.NeedImports |
	packages.NeedTypes |
	packages.NeedSyntax |
	packages.NeedTypesInfo |
	packages.NeedModule

// GraphMode is the lightweight packages.Load mode used for structural
// dependency walks (the affected-packages closure behind build_check and
// test_run). Omitting NeedSyntax, NeedTypes, NeedTypesInfo and NeedDeps
// keeps Go from parsing or type-checking source: measured on this
// repository, a full load retains ~550 MB of live heap while a graph
// load retains ~1 MB.
const GraphMode = packages.NeedName |
	packages.NeedFiles |
	packages.NeedCompiledGoFiles |
	packages.NeedImports |
	packages.NeedModule

// maxGraphEntries bounds the lightweight structural loads produced by
// LoadGraph. A graph entry keeps names, files, imports and module paths
// only — orders of magnitude smaller than a full entry — so a larger
// cap is cheap and avoids re-running `go list` during reverse-
// dependency walks.
const maxGraphEntries = 8

// ttl bounds how long a cache entry stays fresh after its last use.
// The cache tracks go.mod mtime for correctness; the TTL is a belt-and-
// suspenders measure to prevent a long-running MCP server from holding
// stale types.Info forever in pathological cases (files edited in-place
// without bumping go.mod).
//
// maxEntries bounds how many (absDir, tests) results the cache retains.
// Each entry holds a full type-checked package graph, which can reach
// hundreds of megabytes on a large module. Without a bound, a long-
// running MCP server that queries many distinct directories would keep
// every graph alive forever, so the least-recently-used entry is dropped
// once the cap is reached.
const (
	ttl        = 5 * time.Minute
	maxEntries = 2
)

// LoadedPackages bundles the output of packages.Load with its shared
// token.FileSet so callers can translate token.Pos values back to
// file:line:column without re-parsing.
type LoadedPackages struct {
	Fset *token.FileSet
	Pkgs []*packages.Package
}

// Loader wraps packages.Load with a bounded in-memory cache keyed on
// (absDir, tests, mode, tags). Entries are invalidated when go.mod,
// go.sum, go.work or any root package Go file changes on disk, or after
// 5 minutes of inactivity. Concurrent cold loads for the same key share
// one packages.Load, and Invalidate advances a generation so in-flight
// loads started before it cannot repopulate the cache with stale data.
// Stale entries are swept on every load, and each mode evicts its own
// least-recently-used entry once its cap is reached (maxEntries for full
// graphs, maxGraphEntries for structural ones), so a long-running process
// cannot accumulate package graphs without bound.
type Loader struct {
	mu            sync.Mutex
	cache         map[cacheKey]*cacheEntry
	inflight      map[cacheKey]*inflightLoad
	gen           uint64
	fullCapacity  int
	graphCapacity int

	// hits and misses are exposed for tests (and future telemetry)
	// that want to verify cache behaviour without timing assertions.
	hits   atomic.Int64
	misses atomic.Int64
}

type cacheKey struct {
	absDir string
	tests  bool
	mode   LoadMode
	tags   string
}

type fileStamp struct {
	path  string
	mtime time.Time
	size  int64
}

type cacheEntry struct {
	loaded   *LoadedPackages
	watched  []fileStamp
	lastUsed time.Time
}

// inflightLoad coordinates concurrent cold loads for the same cache key so
// they share a single packages.Load invocation.
type inflightLoad struct {
	done   chan struct{}
	loaded *LoadedPackages
	err    error
	gen    uint64
}

// New returns a fresh Loader with an empty cache.
func New() *Loader {
	return newWithCaps(maxEntries, maxGraphEntries)
}

// Hits returns the cumulative number of cache hits. For tests/telemetry.
func (l *Loader) Hits() int64 { return l.hits.Load() }

// Misses returns the cumulative number of cache misses. For tests/telemetry.
func (l *Loader) Misses() int64 { return l.misses.Load() }

// isFresh reports whether the cached entry still reflects every watched
// file: go.mod/go.sum/go.work and the root packages' Go files. Comparing
// mtime and size catches both in-place edits and rewrites; any stat error
// (for example a watched go.mod or source file vanishing) invalidates.
func isFresh(entry *cacheEntry) (bool, error) {
	for _, w := range entry.watched {
		st, err := os.Stat(w.path)
		if err != nil {
			return false, err
		}
		if !st.ModTime().Equal(w.mtime) || st.Size() != w.size {
			return false, nil
		}
	}
	return true, nil
}

// goModInfo walks up from absDir looking for the nearest go.mod and
// returns its path + mtime. Returns ("", zero time) when none is found;
// the caller then falls back to the TTL for invalidation.
func goModInfo(absDir string) (string, time.Time) {
	dir := absDir
	for {
		candidate := filepath.Join(dir, "go.mod")
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate, st.ModTime()
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", time.Time{}
		}
		dir = parent
	}
}

// findGoWork walks up from absDir looking for a go.work file. Returns ""
// when none is found.
func findGoWork(absDir string) string {
	dir := absDir
	for {
		candidate := filepath.Join(dir, "go.work")
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// collectWatchedFiles records the files whose changes must invalidate the
// cached package graph: the module's go.mod/go.sum, any enclosing go.work,
// and the root packages' Go source files.
func collectWatchedFiles(loaded *LoadedPackages, absDir string) []fileStamp {
	seen := make(map[string]struct{})
	var watched []fileStamp
	add := func(path string) {
		if path == "" {
			return
		}
		if !filepath.IsAbs(path) {
			abs, err := filepath.Abs(path)
			if err != nil {
				return
			}
			path = abs
		}
		if _, ok := seen[path]; ok {
			return
		}
		seen[path] = struct{}{}
		st, err := os.Stat(path)
		if err != nil || st.IsDir() {
			return
		}
		watched = append(watched, fileStamp{
			path:  path,
			mtime: st.ModTime(),
			size:  st.Size(),
		})
	}

	if goMod, _ := goModInfo(absDir); goMod != "" {
		add(goMod)
		add(filepath.Join(filepath.Dir(goMod), "go.sum"))
	}
	if work := findGoWork(absDir); work != "" {
		add(work)
	}
	if loaded != nil {
		for _, p := range loaded.Pkgs {
			if p == nil {
				continue
			}
			for _, f := range p.GoFiles {
				add(f)
			}
			for _, f := range p.CompiledGoFiles {
				add(f)
			}
		}
	}
	return watched
}

// Invalidate drops every cached entry and advances the generation so a
// load already in flight cannot insert a pre-edit graph when it finishes.
// The write side calls this after files change so queries never serve
// pre-edit type information.
func (l *Loader) Invalidate() {
	l.mu.Lock()
	l.ensureInitLocked()
	l.gen++
	l.cache = make(map[cacheKey]*cacheEntry)
	l.mu.Unlock()
}

// ensureInitLocked makes a zero-value Loader usable. It must be called
// with l.mu held.
func (l *Loader) ensureInitLocked() {
	if l.cache == nil {
		l.cache = make(map[cacheKey]*cacheEntry)
	}
	if l.inflight == nil {
		l.inflight = make(map[cacheKey]*inflightLoad)
	}
}

// sweepLocked drops every entry idle for longer than ttl. It must be
// called with l.mu held. Sweeping on each Load — instead of only when
// the requested key is revisited — is what stops the cache from
// retaining package graphs for directories the session moved away from.
func (l *Loader) sweepLocked(now time.Time) {
	for k, e := range l.cache {
		if now.Sub(e.lastUsed) > ttl {
			delete(l.cache, k)
		}
	}
}

// evictLRULocked drops the least-recently-used entry of the given mode to
// make room for a new one. Scoping eviction to a mode keeps a cheap graph
// load from displacing an expensive full graph. It must be called with
// l.mu held.
func (l *Loader) evictLRULocked(mode LoadMode) {
	var oldestKey cacheKey
	var oldest *cacheEntry
	for k, e := range l.cache {
		if k.mode != mode {
			continue
		}
		if oldest == nil || e.lastUsed.Before(oldest.lastUsed) {
			oldestKey, oldest = k, e
		}
	}
	if oldest != nil {
		delete(l.cache, oldestKey)
	}
}

// Load returns packages rooted at absDir with full syntax and type
// information, reusing a cached result when possible. The returned
// LoadedPackages is shared — callers must not mutate it.
//
// After loading, the root packages retain only the type-info maps
// callers use (Defs and Uses): their ASTs, Syntax and the unused
// TypesInfo maps are released before the graph is cached, as are any
// dependency payloads.
//
// Correctness notes:
//   - absDir is the key component, so callers MUST pass an absolute,
//     cleaned path. Passing "." twice from different working dirs
//     would mask a genuine cache miss.
//   - Hard loader errors are not cached; transient problems (e.g. a
//     half-written go.mod during an editor save) should get a fresh
//     attempt on the next call.
//   - Per-package type errors are surfaced to the caller but the
//     result IS cached. The semantics match what the callers had
//     before — they decide whether to elevate the error — and caching
//     avoids a re-load storm during a compile-broken window.
func (l *Loader) Load(ctx context.Context, absDir string, tests bool) (*LoadedPackages, error) {
	return l.load(ctx, cacheKey{absDir: absDir, tests: tests, mode: ModeFull})
}

// LoadMode identifies which packages.Load bit set a cache entry was
// produced with. It is part of the cache key: a structural graph entry
// must never satisfy a caller that needs types and syntax, and the two
// kinds are bounded independently so a cheap graph load cannot evict an
// expensive full graph.
type LoadMode int

const (
	// ModeFull retains syntax and type information (DefaultMode).
	ModeFull LoadMode = iota
	// ModeGraph retains only package structure (GraphMode).
	ModeGraph
)

// newWithCaps returns a Loader whose cache holds at most fullCapacity
// full graphs and graphCapacity structural graphs. Non-positive
// capacities fall back to the defaults so the bounds can never be
// disabled by accident.
func newWithCaps(fullCapacity, graphCapacity int) *Loader {
	if fullCapacity <= 0 {
		fullCapacity = maxEntries
	}
	if graphCapacity <= 0 {
		graphCapacity = maxGraphEntries
	}
	return &Loader{
		cache:         make(map[cacheKey]*cacheEntry),
		inflight:      make(map[cacheKey]*inflightLoad),
		fullCapacity:  fullCapacity,
		graphCapacity: graphCapacity,
	}
}

// LoadGraph is the structural counterpart of Load: it resolves package
// names, files, imports and module paths without parsing or type-checking
// source. Use it for dependency walks such as the affected-packages
// closure; graph entries are tiny compared to full entries and are
// cached under a separate, larger cap.
func (l *Loader) LoadGraph(ctx context.Context, absDir string, tests bool) (*LoadedPackages, error) {
	return l.load(ctx, cacheKey{absDir: absDir, tests: tests, mode: ModeGraph})
}

// LoadGraphWithTags is LoadGraph with build tags applied to the package
// load. The tags are part of the cache key so different tag sets never
// share a cached graph.
func (l *Loader) LoadGraphWithTags(ctx context.Context, absDir string, tests bool, tags string) (*LoadedPackages, error) {
	return l.load(ctx, cacheKey{absDir: absDir, tests: tests, mode: ModeGraph, tags: tags})
}

// load implements Load and LoadGraph: cache lookup, freshness check,
// per-key single-flight load and insertion with per-mode eviction.
func (l *Loader) load(ctx context.Context, key cacheKey) (*LoadedPackages, error) {
	now := time.Now()

	l.mu.Lock()
	l.ensureInitLocked()
	l.sweepLocked(now)
	entry, ok := l.cache[key]
	gen := l.gen
	l.mu.Unlock()

	if ok {
		// mtime check happens outside the lock: stat is cheap but not
		// free, and holding the mutex across it would serialize every
		// cached lookup.
		fresh, ferr := isFresh(entry)
		if ferr == nil && fresh {
			// lastUsed is read under the mutex by the sweep above —
			// update it under the same lock to keep -race clean. Verify
			// the entry is still current so an Invalidate racing with
			// this lookup cannot return a stale graph.
			l.mu.Lock()
			_, stillPresent := l.cache[key]
			if stillPresent && l.cache[key] == entry && l.gen == gen {
				entry.lastUsed = now
				l.mu.Unlock()
				l.hits.Add(1)
				return entry.loaded, nil
			}
			l.mu.Unlock()
			return l.load(ctx, key)
		}
		// Stale: drop and fall through to a fresh load.
		l.mu.Lock()
		if current, stillPresent := l.cache[key]; stillPresent && current == entry {
			delete(l.cache, key)
		}
		l.mu.Unlock()
	}

	l.mu.Lock()
	l.ensureInitLocked()
	gen = l.gen
	if call, exists := l.inflight[key]; exists && call.gen == gen {
		l.mu.Unlock()
		select {
		case <-call.done:
			return call.loaded, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	l.misses.Add(1)
	call := &inflightLoad{done: make(chan struct{}), gen: gen}
	l.inflight[key] = call
	l.mu.Unlock()

	loaded, err := l.performLoad(ctx, key)

	var newEntry *cacheEntry
	if err == nil {
		newEntry = &cacheEntry{
			loaded:   loaded,
			watched:  collectWatchedFiles(loaded, key.absDir),
			lastUsed: time.Now(),
		}
	}

	l.mu.Lock()
	if current, exists := l.inflight[key]; exists && current == call {
		delete(l.inflight, key)
	}
	if err == nil && l.gen == gen {
		now = time.Now()
		l.sweepLocked(now)
		delete(l.cache, key)
		capacity := l.capacityFor(key.mode)
		for l.modeCountLocked(key.mode) >= capacity {
			l.evictLRULocked(key.mode)
		}
		l.cache[key] = newEntry
	}
	call.loaded = loaded
	call.err = err
	close(call.done)
	l.mu.Unlock()

	return loaded, err
}

// performLoad runs the actual packages.Load invocation for key.
func (l *Loader) performLoad(ctx context.Context, key cacheKey) (*LoadedPackages, error) {
	fset := token.NewFileSet()
	cfg := &packages.Config{
		Mode:      key.mode.packagesMode(),
		Context:   ctx,
		Dir:       key.absDir,
		Fset:      fset,
		Tests:     key.tests,
		ParseFile: parseWithoutObjectResolution,
	}
	if key.tags != "" {
		cfg.BuildFlags = []string{"-tags", key.tags}
	}
	pkgs, err := loadPackages(cfg, "./...")
	if err != nil {
		return nil, fmt.Errorf("load packages from %q: %w", key.absDir, err)
	}

	if key.mode == ModeFull {
		releaseDependencyPayloads(pkgs)
		pruneRootPayloads(pkgs)
	}

	return &LoadedPackages{Fset: fset, Pkgs: pkgs}, nil
}

// capacityFor returns the cache capacity for a mode, falling back to
// the defaults for zero-value Loaders built by struct literal. A
// capacity of zero would otherwise make the eviction loop spin without
// ever making room.
func (l *Loader) capacityFor(mode LoadMode) int {
	if mode == ModeGraph {
		if l.graphCapacity > 0 {
			return l.graphCapacity
		}
		return maxGraphEntries
	}
	if l.fullCapacity > 0 {
		return l.fullCapacity
	}
	return maxEntries
}

// modeCountLocked returns how many cached entries use the given mode.
// It must be called with l.mu held.
func (l *Loader) modeCountLocked(mode LoadMode) int {
	n := 0
	for k := range l.cache {
		if k.mode == mode {
			n++
		}
	}
	return n
}

// packagesMode maps a cache LoadMode to the packages.Load bit set.
func (m LoadMode) packagesMode() packages.LoadMode {
	if m == ModeGraph {
		return GraphMode
	}
	return DefaultMode
}

// parseWithoutObjectResolution parses with the same flags go/packages
// uses (AllErrors|ParseComments) plus SkipObjectResolution. go/packages
// keeps deprecated ast.Object resolution for compatibility, but every
// go-surgeon caller resolves identity through go/types.Info, so the
// object graph and its scopes are pure dead weight in the cache.
func parseWithoutObjectResolution(fset *token.FileSet, filename string, src []byte) (*ast.File, error) {
	return parser.ParseFile(fset, filename, src, parser.AllErrors|parser.ParseComments|parser.SkipObjectResolution)
}

// releaseDependencyPayloads frees the syntax trees and types.Info tables
// of every transitive dependency package reachable through Imports. Root
// packages are skipped (they are handled by pruneRootPayloads) and the
// walk is safe even when the graph carries no dependency payloads at all.
func releaseDependencyPayloads(roots []*packages.Package) {
	rootSet := make(map[*packages.Package]struct{}, len(roots))
	for _, p := range roots {
		rootSet[p] = struct{}{}
	}
	seen := make(map[*packages.Package]struct{}, len(roots)*4)
	var walk func(p *packages.Package)
	walk = func(p *packages.Package) {
		if p == nil {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		for _, imp := range p.Imports {
			walk(imp)
		}
		if _, isRoot := rootSet[p]; isRoot {
			return
		}
		p.Syntax = nil
		p.TypesInfo = nil
	}
	for _, p := range roots {
		walk(p)
	}
}

// pruneRootPayloads drops the root packages' syntax trees and the
// TypesInfo maps no consumer reads. Loader consumers only consult
// TypesInfo.Defs and TypesInfo.Uses for identifier attribution; the ASTs
// (Syntax) and the remaining type-info tables (Types, Selections,
// Implicits, Scopes, Instances) are dead weight once go/packages has
// type-checked the roots.
func pruneRootPayloads(roots []*packages.Package) {
	for _, p := range roots {
		if p == nil {
			continue
		}
		p.Syntax = nil
		if p.TypesInfo == nil {
			continue
		}
		p.TypesInfo.Types = nil
		p.TypesInfo.Selections = nil
		p.TypesInfo.Implicits = nil
		p.TypesInfo.Scopes = nil
		p.TypesInfo.Instances = nil
	}
}
