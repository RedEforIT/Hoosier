package safepath_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/safepath"
)

func TestResolveRootRefusesMissingAndNonDirectory(t *testing.T) {
	base := t.TempDir()
	if _, err := safepath.ResolveRoot(filepath.Join(base, "missing")); err == nil {
		t.Error("a missing directory was accepted as a root")
	}
	file := filepath.Join(base, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := safepath.ResolveRoot(file)
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("a file as root: err = %v, want 'not a directory'", err)
	}
}

func TestResolveRootFollowsSymlinksAndRelativePaths(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}

	got, err := safepath.ResolveRoot(real)
	if err != nil || got != want {
		t.Errorf("ResolveRoot(real) = %q, %v; want %q", got, err, want)
	}

	t.Chdir(base)
	got, err = safepath.ResolveRoot("real")
	if err != nil || got != want {
		t.Errorf("ResolveRoot(relative) = %q, %v; want %q", got, err, want)
	}

	if err := os.Symlink(real, filepath.Join(base, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	got, err = safepath.ResolveRoot("link")
	if err != nil || got != want {
		t.Errorf("ResolveRoot(symlink) = %q, %v; want the real directory %q", got, err, want)
	}
}

func TestResolveAllowsSymlinkInsideRoot(t *testing.T) {
	root, _ := setup(t)
	if err := os.Symlink(filepath.Join(root, "a.txt"), filepath.Join(root, "alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	got, err := safepath.Resolve(root, "alias")
	if err != nil || got != filepath.Join(root, "a.txt") {
		t.Errorf("Resolve(alias) = %q, %v; want the target inside the root", got, err)
	}
}

func TestResolveMissingFileAndSymlinkLoop(t *testing.T) {
	root, _ := setup(t)
	_, err := safepath.Resolve(root, "nope.txt")
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a missing file: err = %v, want ErrNotExist", err)
	}
	if err := os.Symlink("loop2", filepath.Join(root, "loop1")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink("loop1", filepath.Join(root, "loop2")); err != nil {
		t.Fatal(err)
	}
	if _, err := safepath.Resolve(root, "loop1"); err == nil {
		t.Error("a symlink loop was resolved")
	}
}

func TestResolveReturnsDirectories(t *testing.T) {
	root, _ := setup(t)
	got, err := safepath.Resolve(root, "sub")
	if err != nil || got != filepath.Join(root, "sub") {
		t.Errorf("Resolve(sub) = %q, %v", got, err)
	}
}

func TestWithinEdges(t *testing.T) {
	cases := []struct {
		root, p string
		want    bool
	}{
		{"/", "/x", true},
		{"/a/b", "/a/b/", true},
		{"/a/b", "/a/b/..x", true}, // a file whose name merely starts with two dots
		{"/a/b", "/a/b/..", false},
		{"/a/b", "/a/b/../c", false},
		{"/a/b", "/", false},
	}
	for _, c := range cases {
		if got := safepath.Within(c.root, c.p); got != c.want {
			t.Errorf("Within(%q, %q) = %v, want %v", c.root, c.p, got, c.want)
		}
	}
}
