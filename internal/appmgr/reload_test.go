package appmgr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// writeLua replaces a file of the application atomically, so a state being
// built at that moment never sees a half-written file.
func writeLua(t *testing.T, a *App, name, src string) {
	t.Helper()
	path := filepath.Join(a.Root(), name)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func routeApp(version string) string {
	return fmt.Sprintf(`app.get("/", function() return %q end)`, version)
}

func body(a *App, path string) (int, string) {
	rec := serve(a, "GET", path)
	return rec.Code, rec.Body.String()
}

func TestReloadPicksUpNewCode(t *testing.T) {
	a := newApp(t, routeApp("v1"), Config{})
	if code, b := body(a, "/"); code != 200 || b != "v1" {
		t.Fatalf("before reload: %d %q", code, b)
	}

	writeLua(t, a, "app.lua", routeApp("v2")+`
app.get("/new", function() return "new" end)`)
	if err := a.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if code, b := body(a, "/"); code != 200 || b != "v2" {
		t.Errorf("/ after reload: %d %q", code, b)
	}
	if code, b := body(a, "/new"); code != 200 || b != "new" {
		t.Errorf("/new after reload: %d %q", code, b)
	}

	writeLua(t, a, "app.lua", routeApp("v3"))
	if err := a.Reload(); err != nil {
		t.Fatalf("second Reload: %v", err)
	}
	if code, _ := body(a, "/new"); code != 404 {
		t.Errorf("a removed route must be gone: status = %d", code)
	}
	if code, b := body(a, "/"); code != 200 || b != "v3" {
		t.Errorf("/ after second reload: %d %q", code, b)
	}
}

func TestReloadPicksUpRequiredModules(t *testing.T) {
	// Start without the module: app.lua is loaded by newApp before any other
	// file can be written, so a require here would fail at startup.
	a := newApp(t, routeApp("v0"), Config{})
	writeLua(t, a, "mod.lua", `return "module one"`)
	writeLua(t, a, "app.lua", `
local m = require("mod")
app.get("/", function() return m end)
`)
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, b := body(a, "/"); b != "module one" {
		t.Fatalf("got %q", b)
	}
	writeLua(t, a, "mod.lua", `return "module two"`)
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, b := body(a, "/"); b != "module two" {
		t.Errorf("a changed module must be reloaded, got %q", b)
	}
}

func TestFailedReloadKeepsServingOldVersion(t *testing.T) {
	a := newApp(t, routeApp("v1"), Config{})
	id := a.current().id

	broken := map[string]string{
		"syntax error":    `this is not lua`,
		"load-time error": `error("boom at load")`,
		"bad pattern":     `app.get("no-leading-slash", function() end)`,
		"missing entry":   ``, // replaced below by removing the file
	}
	for name, src := range broken {
		if name == "missing entry" {
			if err := os.Remove(filepath.Join(a.Root(), "app.lua")); err != nil {
				t.Fatal(err)
			}
		} else {
			writeLua(t, a, "app.lua", src)
		}
		if err := a.Reload(); err == nil {
			t.Errorf("%s: Reload should fail", name)
		}
		if code, b := body(a, "/"); code != 200 || b != "v1" {
			t.Errorf("%s: old version must keep serving, got %d %q", name, code, b)
		}
		if a.current().id != id {
			t.Errorf("%s: generation changed after a failed reload", name)
		}
	}

	writeLua(t, a, "app.lua", routeApp("v2"))
	if err := a.Reload(); err != nil {
		t.Fatalf("Reload after fixing: %v", err)
	}
	if _, b := body(a, "/"); b != "v2" {
		t.Errorf("after fix: %q", b)
	}
}

func TestReloadDrainsOldGeneration(t *testing.T) {
	a := newApp(t, routeApp("v1"), Config{PoolSize: 2})
	old := a.enter() // an in-flight request
	w, err := a.acquireFrom(old, context.Background())
	if err != nil {
		t.Fatal(err)
	}

	writeLua(t, a, "app.lua", routeApp("v2"))
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	if old.closed.Load() {
		t.Fatal("old generation closed while a request is still using it")
	}
	if _, b := body(a, "/"); b != "v2" {
		t.Errorf("new requests must use the new generation, got %q", b)
	}

	a.release(w, false) // the request finishes its work...
	if old.closed.Load() {
		t.Fatal("old generation closed before the request left it")
	}
	a.leave(old) // ...and leaves
	if !old.closed.Load() {
		t.Error("old generation must be closed after its last request leaves")
	}
	if len(old.idle) != 0 {
		t.Errorf("old generation still holds %d states", len(old.idle))
	}
}

func TestReloadClosesIdleGenerationImmediately(t *testing.T) {
	a := newApp(t, routeApp("v1"), Config{})
	old := a.current()
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	if !old.closed.Load() {
		t.Error("a generation with no requests must be closed at once")
	}
}

func TestRetiredGenerationDoesNotBuildStates(t *testing.T) {
	a := newApp(t, routeApp("v1"), Config{PoolSize: 4})
	old := a.enter()
	w, err := a.acquireFrom(old, context.Background()) // its only live state
	if err != nil {
		t.Fatal(err)
	}
	writeLua(t, a, "app.lua", routeApp("v2"))
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}

	// The pool has room, but building would read the new source from disk.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := a.acquireFrom(old, ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("retired generation should wait for a live state, got %v", err)
	}
	a.release(w, false)
	a.leave(old)
}

func TestReloadAfterCloseFails(t *testing.T) {
	a := newApp(t, routeApp("v1"), Config{})
	a.Close()
	if err := a.Reload(); !errors.Is(err, errClosed) {
		t.Errorf("got %v, want errClosed", err)
	}
}

func TestReloadUnderLoad(t *testing.T) {
	a := newApp(t, routeApp("v1"), Config{PoolSize: 3})
	valid := map[string]bool{"v1": true, "v2": true, "v3": true, "v4": true}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				code, b := body(a, "/")
				if code != 200 || !valid[b] {
					t.Errorf("during reloads: %d %q", code, b)
					return
				}
			}
		}()
	}

	for _, v := range []string{"v2", "v3", "v4"} {
		time.Sleep(20 * time.Millisecond)
		writeLua(t, a, "app.lua", routeApp(v))
		if err := a.Reload(); err != nil {
			t.Errorf("Reload to %s: %v", v, err)
		}
	}
	time.Sleep(20 * time.Millisecond)
	close(stop)
	wg.Wait()

	if _, b := body(a, "/"); b != "v4" {
		t.Errorf("final version = %q, want v4", b)
	}
}

func TestSourceSignatureWatchesLuaOutsideDocroot(t *testing.T) {
	a, dir := docApp(t, map[string]string{
		"app.lua":         ``,
		"mod.lua":         `return 1`,
		"public/page.lua": `return "a"`,
		"public/x.css":    `a{}`,
		"notes.txt":       `n`,
	}, nil)
	s0 := a.sourceSignature()

	write := func(rel, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("public/page.lua", `return "a longer handler body"`) // read per request: not watched
	write("public/x.css", `a{color:red}`)
	write("notes.txt", `changed notes`)
	if a.sourceSignature() != s0 {
		t.Error("document root files and non-Lua files must not change the signature")
	}
	write("mod.lua", `return "a longer module body"`)
	if a.sourceSignature() == s0 {
		t.Error("changing a module must change the signature")
	}
}

func TestWatchReloadsOnChange(t *testing.T) {
	a := newApp(t, routeApp("v1"), Config{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Watch(ctx, 20*time.Millisecond)
	time.Sleep(100 * time.Millisecond) // let the watcher take its baseline

	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, b := body(a, "/"); b == want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("watcher did not reload to %q", want)
	}

	writeLua(t, a, "app.lua", routeApp("version two"))
	waitFor("version two")

	// A broken file must not take the app down, and must not be retried in a loop.
	id := a.current().id
	writeLua(t, a, "app.lua", `this is not lua`)
	time.Sleep(300 * time.Millisecond)
	if _, b := body(a, "/"); b != "version two" {
		t.Errorf("after a broken save the old version must keep serving, got %q", b)
	}
	if a.current().id != id {
		t.Error("a failed reload must not change the generation")
	}

	writeLua(t, a, "app.lua", routeApp("version three!"))
	waitFor("version three!")
}
