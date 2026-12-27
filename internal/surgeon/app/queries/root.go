package queries

import (
	"os"
	"path/filepath"
	"time"
)

// rootProvider is implemented by filesystems that pin relative paths to a
// captured worktree root (GO_SURGEON_ROOT / MCP_WORKTREE_ROOT).
type rootProvider interface {
	Root() string
}

// rootOf returns the captured filesystem root, or "" when the filesystem
// does not expose one (for example in-memory test doubles).
func rootOf(fs any) string {
	if fs == nil {
		return ""
	}
	if rp, ok := fs.(rootProvider); ok {
		return rp.Root()
	}
	return ""
}

// rootDir returns the filesystem's captured worktree root.
func (h *SurgeonQueriesHandler) rootDir() string {
	if h == nil {
		return ""
	}
	return rootOf(h.fs)
}

// anchorPath resolves path against the captured filesystem root when one is
// configured. Absolute paths and rootless filesystems pass through unchanged
// (aside from cleaning), preserving cwd-relative behavior for tests and
// non-worktree layouts.
func (h *SurgeonQueriesHandler) anchorPath(path string) string {
	if path == "" {
		path = "."
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	if root := h.rootDir(); root != "" {
		return filepath.Join(root, path)
	}
	return path
}

// anchorAbs is anchorPath followed by filepath.Abs, used before os calls and
// package loads that require an absolute directory.
func (h *SurgeonQueriesHandler) anchorAbs(path string) (string, error) {
	abs, err := filepath.Abs(h.anchorPath(path))
	if err != nil {
		return "", err
	}
	return abs, nil
}

// goModStamp walks up from startDir looking for the nearest go.mod and
// returns its path and mtime. It returns ("", zero) when none is found.
func goModStamp(startDir string) (string, time.Time) {
	dir := startDir
	if dir == "" {
		dir = "."
	}
	if !filepath.IsAbs(dir) {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
	}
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

// findModuleRootDir walks up from startDir looking for the nearest go.mod
// and returns its directory. Returns "" when none is found.
func findModuleRootDir(startDir string) string {
	path, _ := goModStamp(startDir)
	if path == "" {
		return ""
	}
	return filepath.Dir(path)
}
