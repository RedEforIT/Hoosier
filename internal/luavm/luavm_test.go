package luavm_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/luavm"
	"git.initstack.org/initstack/Hoosier/internal/safepath"
)

func newRoot(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := safepath.ResolveRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func newState(t *testing.T, root string) *lua.LState {
	t.Helper()
	L := luavm.New(root)
	t.Cleanup(L.Close)
	return L
}

func TestDangerousGlobalsAreAbsent(t *testing.T) {
	L := newState(t, newRoot(t, nil))
	for _, name := range []string{
		"os", "io", "debug", "package", "channel", "dofile", "loadfile", "load",
		"loadstring", "getfenv", "setfenv", "print", "collectgarbage", "newproxy", "module",
	} {
		if err := L.DoString("return " + name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if L.Get(-1) != lua.LNil {
			t.Errorf("global %q should not exist in the sandbox", name)
		}
		L.Pop(1)
	}
}

func TestSafeLibrariesPresent(t *testing.T) {
	L := newState(t, newRoot(t, nil))
	err := L.DoString(`
		assert(string.upper("a") == "A")
		assert(math.floor(1.5) == 1)
		assert(#table.concat({"a","b"}, ",") == 3)
		assert(type(coroutine.create) == "function")
		assert(type(pcall) == "function")
	`)
	if err != nil {
		t.Fatal(err)
	}
}

func TestStringRepIsCapped(t *testing.T) {
	L := newState(t, newRoot(t, nil))
	if err := L.DoString(`return string.rep("x", 1e10)`); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("want 'too large' error, got %v", err)
	}
	if err := L.DoString(`assert(string.rep("ab", 3) == "ababab")`); err != nil {
		t.Fatal(err)
	}
}

func TestRequireLoadsModules(t *testing.T) {
	root := newRoot(t, map[string]string{
		"mod.lua":       `return { v = 7 }`,
		"sub/inner.lua": `return "inner"`,
		"noreturn.lua":  `x = nil`,
	})
	L := newState(t, root)
	err := L.DoString(`
		assert(require("mod").v == 7)
		assert(require("mod") == require("mod"))
		assert(require("sub.inner") == "inner")
		assert(require("noreturn") == true)
	`)
	if err != nil {
		t.Fatal(err)
	}
}

func TestRequireRejectsEscapes(t *testing.T) {
	root := newRoot(t, map[string]string{"mod.lua": `return 1`})
	L := newState(t, root)
	for _, name := range []string{"../x", "a/b", "mod.", ".mod", "mod..x", "/etc/passwd", ""} {
		code := `return require("` + name + `")`
		if err := L.DoString(code); err == nil {
			t.Errorf("require(%q) succeeded, want error", name)
		}
	}
}

func TestRequireRejectsSymlinkEscape(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "outside.lua"), []byte(`return "pwned"`), 0o644); err != nil {
		t.Fatal(err)
	}
	root := newRoot(t, nil)
	if err := os.Symlink(filepath.Join(outside, "outside.lua"), filepath.Join(root, "link.lua")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	L := newState(t, root)
	if err := L.DoString(`return require("link")`); err == nil {
		t.Fatal("require followed a symlink out of the application directory")
	}
}

func TestRequireDetectsCycles(t *testing.T) {
	root := newRoot(t, map[string]string{
		"a.lua": `return require("b")`,
		"b.lua": `return require("a")`,
	})
	L := newState(t, root)
	err := L.DoString(`return require("a")`)
	if err == nil || !strings.Contains(err.Error(), "circular") {
		t.Fatalf("want circular dependency error, got %v", err)
	}
}

func TestRunFileIsConfined(t *testing.T) {
	root := newRoot(t, map[string]string{"app.lua": `ran = true`})
	L := newState(t, root)
	if err := luavm.RunFile(L, root, "app.lua"); err != nil {
		t.Fatal(err)
	}
	if err := luavm.RunFile(L, root, "../app.lua"); err == nil {
		t.Error("RunFile accepted a path outside the root")
	}
	if err := luavm.RunFile(L, root, "missing.lua"); err == nil {
		t.Error("RunFile should fail for a missing file")
	}
}

func TestContextDeadlineStopsInfiniteLoop(t *testing.T) {
	L := newState(t, newRoot(t, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	L.SetContext(ctx)
	start := time.Now()
	err := L.DoString(`while true do end`)
	if err == nil {
		t.Fatal("infinite loop returned without error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("deadline took %v to take effect", elapsed)
	}
}

func TestFreezeBlocksNewGlobals(t *testing.T) {
	L := newState(t, newRoot(t, nil))
	if err := L.DoString(`early = 1`); err != nil {
		t.Fatal(err)
	}
	luavm.Freeze(L)
	if err := L.DoString(`late = 1`); err == nil {
		t.Error("creating a global after Freeze should fail")
	}
	if err := L.DoString(`local ok = 1; return ok + early`); err != nil {
		t.Errorf("locals and reads must still work: %v", err)
	}
}
