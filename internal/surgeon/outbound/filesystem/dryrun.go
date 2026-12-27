package filesystem

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/JLugagne/go-surgeon/internal/surgeon/domain/repositories/filesystem"
	"github.com/pmezard/go-difflib/difflib"
)

// DryRunFileSystem accumulates file changes in memory and prints unified diffs on Close.
type DryRunFileSystem struct {
	mu      sync.RWMutex
	real    filesystem.FileSystem
	files   map[string][]byte
	deleted map[string]bool
	dirs    map[string]bool
}

func NewDryRunFileSystem(real filesystem.FileSystem) *DryRunFileSystem {
	return &DryRunFileSystem{
		real:    real,
		files:   make(map[string][]byte),
		deleted: make(map[string]bool),
		dirs:    make(map[string]bool),
	}
}

func filesystemRoot(fs filesystem.FileSystem) string {
	if fs == nil {
		return ""
	}
	switch r := fs.(type) {
	case *FileSystem:
		return r.Root()
	case *ProxyFileSystem:
		return r.Root()
	case *DryRunFileSystem:
		return r.Root()
	}
	if rp, ok := fs.(interface{ Root() string }); ok {
		return rp.Root()
	}
	return ""
}

// Root returns the captured worktree root of the wrapped real filesystem.
func (f *DryRunFileSystem) Root() string {
	if f == nil {
		return ""
	}
	return filesystemRoot(f.real)
}

// normalize resolves path through the same worktree-root normalization the
// real FileSystem uses, so dry-run pending entries are keyed identically and
// applyGoImports sees an absolute, root-anchored path.
func (f *DryRunFileSystem) normalize(path string) (string, error) {
	resolved, warning, err := normalizePath(filesystemRoot(f.real), path)
	if err != nil {
		return "", err
	}
	if warning != "" {
		fmt.Fprintln(os.Stderr, "go-surgeon: "+warning)
	}
	return resolved, nil
}

func (f *DryRunFileSystem) markDirChainLocked(dir string) {
	if f.dirs == nil {
		f.dirs = make(map[string]bool)
	}
	for {
		f.dirs[dir] = true
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		dir = parent
	}
}

func isChildPath(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == "." || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (f *DryRunFileSystem) ReadFile(ctx context.Context, path string) ([]byte, error) {
	resolved, err := f.normalize(path)
	if err != nil {
		return nil, err
	}
	f.mu.RLock()
	if f.deleted[resolved] {
		f.mu.RUnlock()
		return nil, os.ErrNotExist
	}
	if data, ok := f.files[resolved]; ok {
		out := make([]byte, len(data))
		copy(out, data)
		f.mu.RUnlock()
		return out, nil
	}
	f.mu.RUnlock()
	return f.real.ReadFile(ctx, resolved)
}

// WriteFile records the formatted content in memory. A write resurrects a
// previously-deleted path (mirrors delete-then-recreate plans).
func (f *DryRunFileSystem) WriteFile(ctx context.Context, path string, content []byte) ([]string, error) {
	resolved, err := f.normalize(path)
	if err != nil {
		return nil, err
	}
	content, addedImports := applyGoImports(resolved, content)
	f.mu.Lock()
	if f.files == nil {
		f.files = make(map[string][]byte)
	}
	if f.deleted == nil {
		f.deleted = make(map[string]bool)
	}
	f.files[resolved] = content
	delete(f.deleted, resolved)
	f.markDirChainLocked(filepath.Dir(resolved))
	f.mu.Unlock()
	return addedImports, nil
}

// ReadDir overlays pending writes, deletions and created directories on top
// of the real directory listing.
func (f *DryRunFileSystem) ReadDir(ctx context.Context, path string) ([]string, error) {
	resolved, err := f.normalize(path)
	if err != nil {
		return nil, err
	}
	f.mu.RLock()
	pending := make(map[string]struct{})
	deletedNames := make(map[string]struct{})
	for p := range f.files {
		if filepath.Dir(p) == resolved {
			pending[filepath.Base(p)] = struct{}{}
		}
	}
	for p := range f.deleted {
		if filepath.Dir(p) == resolved {
			deletedNames[filepath.Base(p)] = struct{}{}
		}
	}
	for d := range f.dirs {
		if d != resolved && filepath.Dir(d) == resolved {
			pending[filepath.Base(d)] = struct{}{}
		}
	}
	dirPending := f.dirs[resolved] || len(pending) > 0
	f.mu.RUnlock()

	realEntries, realErr := f.real.ReadDir(ctx, resolved)
	if realErr != nil && !dirPending {
		return nil, realErr
	}
	names := make(map[string]struct{}, len(realEntries)+len(pending))
	if realErr == nil {
		for _, name := range realEntries {
			names[name] = struct{}{}
		}
	}
	for name := range pending {
		names[name] = struct{}{}
	}
	for name := range deletedNames {
		delete(names, name)
	}
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// IsDir reports pending directories as existing even when they have not been
// created on disk, and reports directories containing pending writes as
// existing.
func (f *DryRunFileSystem) IsDir(ctx context.Context, path string) (bool, error) {
	resolved, err := f.normalize(path)
	if err != nil {
		return false, err
	}
	f.mu.RLock()
	pendingDir := f.dirs[resolved]
	if !pendingDir {
		for p := range f.files {
			if isChildPath(resolved, p) {
				pendingDir = true
				break
			}
		}
	}
	if !pendingDir {
		for d := range f.dirs {
			if isChildPath(resolved, d) {
				pendingDir = true
				break
			}
		}
	}
	f.mu.RUnlock()
	if pendingDir {
		return true, nil
	}
	return f.real.IsDir(ctx, resolved)
}

// MkdirAll records the directory (and its ancestors) as pending in memory so
// later IsDir/ReadDir calls observe the would-be directory without touching
// disk.
func (f *DryRunFileSystem) MkdirAll(ctx context.Context, path string) error {
	resolved, err := f.normalize(path)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.markDirChainLocked(resolved)
	f.mu.Unlock()
	return nil
}

// DeleteFile records the deletion so reads see the file as gone and
// CollectDiffs renders the removal.
func (f *DryRunFileSystem) DeleteFile(ctx context.Context, path string) error {
	resolved, err := f.normalize(path)
	if err != nil {
		return err
	}
	f.mu.Lock()
	if f.deleted == nil {
		f.deleted = make(map[string]bool)
	}
	f.deleted[resolved] = true
	delete(f.files, resolved)
	f.mu.Unlock()
	return nil
}

// PrintDiffs prints all accumulated diffs to stdout.
func (f *DryRunFileSystem) PrintDiffs(ctx context.Context) error {
	text, err := f.CollectDiffs(ctx)
	if err != nil {
		return err
	}
	if text != "" {
		fmt.Print(text)
	}
	return nil
}

// CollectDiffs returns a unified diff of every pending write and deletion
// accumulated on this filesystem. Deterministic output: files are sorted by
// path so the same sequence of edits always produces the same diff string
// (handy for tests and MCP preview responses).
func (f *DryRunFileSystem) CollectDiffs(ctx context.Context) (string, error) {
	type pendingDiff struct {
		path    string
		updated []byte
		deleted bool
	}

	f.mu.RLock()
	paths := make([]string, 0, len(f.files)+len(f.deleted))
	for p := range f.files {
		paths = append(paths, p)
	}
	for p := range f.deleted {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	entries := make([]pendingDiff, 0, len(paths))
	for _, p := range paths {
		if f.deleted[p] {
			entries = append(entries, pendingDiff{path: p, deleted: true})
			continue
		}
		data := f.files[p]
		copied := make([]byte, len(data))
		copy(copied, data)
		entries = append(entries, pendingDiff{path: p, updated: copied})
	}
	f.mu.RUnlock()

	var out strings.Builder
	for _, entry := range entries {
		var original string
		origBytes, err := f.real.ReadFile(ctx, entry.path)
		if err == nil {
			original = string(origBytes)
		}
		var updated string
		if !entry.deleted {
			updated = string(entry.updated)
		}
		diff := difflib.UnifiedDiff{
			A:        difflib.SplitLines(original),
			B:        difflib.SplitLines(updated),
			FromFile: entry.path,
			ToFile:   entry.path,
			Context:  3,
		}
		text, err := difflib.GetUnifiedDiffString(diff)
		if err != nil {
			return "", err
		}
		out.WriteString(text)
	}
	return out.String(), nil
}

// WrittenFiles returns every path that would change on a real run — writes
// and deletions — sorted for deterministic ordering.
func (f *DryRunFileSystem) WrittenFiles() []string {
	f.mu.RLock()
	paths := make([]string, 0, len(f.files)+len(f.deleted))
	for p := range f.files {
		paths = append(paths, p)
	}
	for p := range f.deleted {
		paths = append(paths, p)
	}
	f.mu.RUnlock()
	sort.Strings(paths)
	return paths
}
