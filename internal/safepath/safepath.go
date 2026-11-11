// Package safepath resolves untrusted relative paths against a trusted root
// directory without allowing escapes through "..", hidden files or symlinks.
//
// Known limitation: there is a small time-of-check/time-of-use window between
// resolving a path and opening it. Milestone 4 replaces this with os.Root
// (Go 1.24+), which closes the race.
package safepath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var (
	// ErrEscape means the resolved path left the root directory.
	ErrEscape = errors.New("path escapes root")
	// ErrInvalid means the relative path was malformed or names a hidden file.
	ErrInvalid = errors.New("invalid path")
)

// ResolveRoot returns the absolute, symlink-free form of dir.
func ResolveRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	return resolved, nil
}

// Within reports whether p is root itself or lies inside root.
// Both arguments must already be absolute and symlink-resolved.
func Within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return !filepath.IsAbs(rel)
}

// Resolve maps a slash-separated relative path onto root and returns the
// symlink-resolved absolute path. It rejects empty segments, segments that
// start with "." (hidden files and ".."), backslashes and NUL bytes, and any
// result that ends up outside root. root must come from ResolveRoot.
func Resolve(root, rel string) (string, error) {
	if rel == "" {
		return "", ErrInvalid
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.ContainsAny(seg, "\\\x00") {
			return "", ErrInvalid
		}
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		return "", err
	}
	if !Within(root, resolved) {
		return "", ErrEscape
	}
	return resolved, nil
}
