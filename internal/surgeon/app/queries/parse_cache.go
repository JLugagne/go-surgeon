package queries

import (
	"container/list"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	defaultFileParseCacheEntries = 1024
	// defaultFileParseCacheBytes bounds the estimated retained memory of
	// cached parses (source bytes plus an AST node estimate) so a long-lived
	// MCP server cannot keep hundreds of parsed files alive.
	defaultFileParseCacheBytes int64 = 16 << 20
	// estimatedBytesPerASTNode is a conservative accounting weight for one
	// AST node (struct fields, interfaces, identifiers, strings).
	estimatedBytesPerASTNode int64 = 128
	fileParseEntryOverhead   int64 = 512
)

// parsedFile is the source + AST pair shared by FindSymbols and Graph. The
// contents are immutable once published to the cache; callers only read them.
type parsedFile struct {
	src  []byte
	fset *token.FileSet
	file *ast.File
}

// parseSourceError distinguishes a syntax/parse failure from a read failure so
// callers can keep their existing error wording.
type parseSourceError struct {
	err error
}

func (e *parseSourceError) Error() string { return e.err.Error() }
func (e *parseSourceError) Unwrap() error { return e.err }

type fileParseEntry struct {
	key    string
	mtime  time.Time
	size   int64
	parsed *parsedFile
	weight int64
}

// fileParseCache is a bounded, concurrency-safe LRU keyed by absolute path.
// Entries are validated against the file's mtime+size on every lookup.
// Eviction is bounded both by entry count and by estimated retained bytes
// (source + AST), so one huge file cannot pin the cache over budget.
type fileParseCache struct {
	mu       sync.Mutex
	entries  map[string]*list.Element
	lru      *list.List
	max      int
	maxBytes int64
	bytes    int64
	hits     int64
	misses   int64
}

func (c *fileParseCache) ensureInitLocked() {
	if c.entries == nil {
		c.entries = make(map[string]*list.Element)
	}
	if c.lru == nil {
		c.lru = list.New()
	}
	if c.max <= 0 {
		c.max = defaultFileParseCacheEntries
	}
	if c.maxBytes <= 0 {
		c.maxBytes = defaultFileParseCacheBytes
	}
}

func (c *fileParseCache) lookup(key string, mtime time.Time, size int64) (*parsedFile, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()
	if el, ok := c.entries[key]; ok {
		entry := el.Value.(*fileParseEntry)
		if entry.mtime.Equal(mtime) && entry.size == size {
			c.lru.MoveToFront(el)
			c.hits++
			return entry.parsed, true
		}
		c.lru.Remove(el)
		delete(c.entries, key)
		c.bytes -= entry.weight
	}
	c.misses++
	return nil, false
}

func (c *fileParseCache) store(key string, mtime time.Time, size int64, parsed *parsedFile) {
	weight := estimateParsedCacheWeight(parsed)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()
	if el, ok := c.entries[key]; ok {
		entry := el.Value.(*fileParseEntry)
		c.bytes += weight - entry.weight
		entry.mtime = mtime
		entry.size = size
		entry.parsed = parsed
		entry.weight = weight
		c.lru.MoveToFront(el)
		c.evictLocked()
		return
	}
	entry := &fileParseEntry{key: key, mtime: mtime, size: size, parsed: parsed, weight: weight}
	c.entries[key] = c.lru.PushFront(entry)
	c.bytes += weight
	c.evictLocked()
}

// evictLocked drops least-recently-used entries until both the entry cap and
// the estimated byte budget are satisfied. It must be called with c.mu held.
func (c *fileParseCache) evictLocked() {
	for c.lru.Len() > c.max || (c.bytes > c.maxBytes && c.lru.Len() > 0) {
		back := c.lru.Back()
		if back == nil {
			break
		}
		old := back.Value.(*fileParseEntry)
		delete(c.entries, old.key)
		c.lru.Remove(back)
		c.bytes -= old.weight
	}
}

// estimateParsedCacheWeight approximates the retained heap of one cached
// parse. It intentionally over-counts rather than under-counts.
func estimateParsedCacheWeight(parsed *parsedFile) int64 {
	if parsed == nil {
		return fileParseEntryOverhead
	}
	weight := int64(len(parsed.src)) + fileParseEntryOverhead
	if parsed.file != nil {
		nodes := int64(0)
		ast.Inspect(parsed.file, func(n ast.Node) bool {
			if n != nil {
				nodes++
			}
			return true
		})
		weight += nodes * estimatedBytesPerASTNode
	}
	return weight
}

func (c *fileParseCache) stats() (hits, misses int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses
}

func (c *fileParseCache) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lru == nil {
		return 0
	}
	return c.lru.Len()
}

// bytesUsed returns the current estimated retained-bytes total.
func (c *fileParseCache) bytesUsed() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes
}

// parseFileCached reads and parses path through the handler's filesystem,
// reusing a cached parse when the file's mtime and size are unchanged. Paths
// that cannot be stat'd (in-memory test files, missing files) skip the cache
// and are read/parsed directly. The path is normalized through anchorPath so
// cache keys and reads refer to the same root-anchored location.
func (h *SurgeonQueriesHandler) parseFileCached(ctx context.Context, path string) (*parsedFile, error) {
	readPath := h.anchorPath(path)
	absPath, err := filepath.Abs(readPath)
	if err == nil {
		if st, statErr := os.Stat(absPath); statErr == nil && !st.IsDir() {
			if parsed, ok := h.parseCache.lookup(absPath, st.ModTime(), st.Size()); ok {
				return parsed, nil
			}
			parsed, perr := h.readAndParse(ctx, readPath)
			if perr != nil {
				return nil, perr
			}
			h.parseCache.store(absPath, st.ModTime(), st.Size(), parsed)
			return parsed, nil
		}
	}
	return h.readAndParse(ctx, readPath)
}

func (h *SurgeonQueriesHandler) readAndParse(ctx context.Context, readPath string) (*parsedFile, error) {
	src, err := h.fs.ReadFile(ctx, readPath)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, readPath, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, &parseSourceError{err: err}
	}
	return &parsedFile{src: src, fset: fset, file: f}, nil
}

type parsedFileLookup func(path string) (*parsedFile, error)

// newParsedFileMemo returns a per-call lookup that keeps each file's parse
// result once even if several Graph options (summary, deps, symbols) need it.
func newParsedFileMemo(h *SurgeonQueriesHandler, ctx context.Context) parsedFileLookup {
	parsed := make(map[string]*parsedFile)
	errs := make(map[string]error)
	return func(path string) (*parsedFile, error) {
		if p, ok := parsed[path]; ok {
			return p, nil
		}
		if err, ok := errs[path]; ok {
			return nil, err
		}
		p, err := h.parseFileCached(ctx, path)
		if err != nil {
			errs[path] = err
			return nil, err
		}
		parsed[path] = p
		return p, nil
	}
}
