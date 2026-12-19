package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// ResolvePath converts path to an absolute path and resolves all symbolic
// links in filesystem traversal order (without lexically collapsing ".."
// before following symlinks). Empty paths are rejected rather than resolved to
// the working directory.
func ResolvePath(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty path")
	}
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = wd + string(filepath.Separator) + path
	}
	return filepath.EvalSymlinks(path)
}

// RelWithin reports whether path is root or inside root (both non-empty
// absolute paths) and returns the relative path from root to path.
func RelWithin(root, path string) (string, bool) {
	if root == "" || path == "" || !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return "", false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// ContainsPath reports whether path is root or inside root (both non-empty
// absolute paths, typically already resolved through symbolic links).
func ContainsPath(root, path string) bool {
	_, ok := RelWithin(root, path)
	return ok
}

// StrictlyWithin reports whether path lies strictly below root (both non-empty
// absolute paths; equal paths return false).
func StrictlyWithin(root, path string) bool {
	rel, ok := RelWithin(root, path)
	return ok && rel != "."
}

// SameOrWithin reports whether path is root or below it after resolving
// path's symbolic links; root must already be a resolved absolute path.
// Empty or unresolvable paths return false.
func SameOrWithin(path, root string) bool {
	if path == "" || root == "" || !filepath.IsAbs(root) {
		return false
	}
	real, err := ResolvePath(path)
	if err != nil {
		return false
	}
	return ContainsPath(root, real)
}

// DirWithin reports whether dir is base or inside it, resolving symbolic links
// on both paths; empty or unresolvable paths return false.
func DirWithin(dir, base string) bool {
	if dir == "" || base == "" {
		return false
	}
	d, err := ResolvePath(dir)
	if err != nil {
		return false
	}
	b, err := ResolvePath(base)
	if err != nil {
		return false
	}
	return ContainsPath(b, d)
}
