package safepath_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/safepath"
)

func setup(t *testing.T) (root, outside string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "root")
	outside = filepath.Join(base, "outside")
	for _, d := range []string{root, filepath.Join(root, "sub"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p string) {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "a.txt"))
	write(filepath.Join(root, "sub", "b.txt"))
	write(filepath.Join(root, ".hidden"))
	write(filepath.Join(outside, "secret.txt"))
	r, err := safepath.ResolveRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	o, err := safepath.ResolveRoot(outside)
	if err != nil {
		t.Fatal(err)
	}
	return r, o
}

func TestResolveAllowsNormalFiles(t *testing.T) {
	root, _ := setup(t)
	for _, rel := range []string{"a.txt", "sub/b.txt"} {
		if _, err := safepath.Resolve(root, rel); err != nil {
			t.Errorf("Resolve(%q) = %v, want nil", rel, err)
		}
	}
}

func TestResolveRejectsBadPaths(t *testing.T) {
	root, _ := setup(t)
	bad := []string{"", "../outside/secret.txt", "sub/../../outside/secret.txt", ".hidden", "sub//b.txt", "sub/", "a\\b", "a\x00b", "/etc/passwd"}
	for _, rel := range bad {
		if _, err := safepath.Resolve(root, rel); err == nil {
			t.Errorf("Resolve(%q) succeeded, want error", rel)
		}
	}
}

func TestResolveRejectsSymlinkEscape(t *testing.T) {
	root, outside := setup(t)
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "file-link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, rel := range []string{"link/secret.txt", "file-link"} {
		_, err := safepath.Resolve(root, rel)
		if !errors.Is(err, safepath.ErrEscape) {
			t.Errorf("Resolve(%q) err = %v, want ErrEscape", rel, err)
		}
	}
}

func TestWithin(t *testing.T) {
	if !safepath.Within("/a/b", "/a/b/c") || !safepath.Within("/a/b", "/a/b") {
		t.Error("expected inside")
	}
	if safepath.Within("/a/b", "/a/bc") || safepath.Within("/a/b", "/a") {
		t.Error("expected outside")
	}
}
