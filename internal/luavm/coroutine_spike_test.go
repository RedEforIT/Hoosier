package luavm_test

import (
	"context"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"
)

// These tests record how gopher-lua coroutines behave with respect to the
// request deadline, the request context and pcall. They came out of the
// Milestone 3 concurrency design (docs/CONCURRENCY_DESIGN.md), which relies on
// the results: the first two hold, the third does not, which is why fan-out is
// built on futures and not on yielding coroutines.

// runWithTimeout runs fn in a goroutine and fails the test if it does not
// finish within limit (a Lua loop that ignores the deadline would otherwise
// hang the whole test run).
func runWithTimeout(t *testing.T, limit time.Duration, what string, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("%s: still running after %s", what, limit)
		return nil
	}
}

// The request deadline must stop a busy loop that runs inside a coroutine.
// If it did not, a script could escape the per-request timeout with
// coroutine.wrap.
func TestDeadlineReachesCoroutines(t *testing.T) {
	L := newState(t, newRoot(t, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	L.SetContext(ctx)

	err := runWithTimeout(t, 5*time.Second, "busy loop inside a coroutine", func() error {
		return L.DoString(`
			local f = coroutine.wrap(function() while true do end end)
			f()
		`)
	})
	if err == nil {
		t.Fatal("expected the deadline to stop the loop with an error, got nil")
	}
}

// Go functions (the db module, apps.call) read the request context with
// L.Context(). Inside a coroutine that must be the request's context, not nil.
func TestContextVisibleInCoroutines(t *testing.T) {
	L := newState(t, newRoot(t, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	L.SetContext(ctx)

	L.SetGlobal("has_ctx", L.NewFunction(func(L *lua.LState) int {
		L.Push(lua.LBool(L.Context() != nil))
		return 1
	}))
	if err := L.DoString(`
		outer = has_ctx()
		inner = coroutine.wrap(function() return has_ctx() end)()
	`); err != nil {
		t.Fatal(err)
	}
	if L.GetGlobal("outer") != lua.LTrue {
		t.Fatal("test setup: no context on the main state")
	}
	if L.GetGlobal("inner") != lua.LTrue {
		t.Error("L.Context() is nil inside a coroutine: db and apps calls made there would fail")
	}
}

// Known gopher-lua limitation: a coroutine that yields from inside pcall
// cannot be resumed (the resume fails with a nil pointer dereference inside
// gopher-lua, which it turns into a Lua error). The documented way to handle a
// database error is pcall(db.exec, ...), so a scheduler built on yielding I/O
// would break it. That is why concurrency uses futures instead of coroutines.
//
// The test pins the behaviour: it must fail cleanly (an error, no crash, no
// hang) and leave the state usable. If a gopher-lua upgrade makes the yield
// work, this test fails; revisit the "Why futures instead of coroutines"
// section of the design then.
func TestYieldAcrossPcallIsUnsupported(t *testing.T) {
	L := newState(t, newRoot(t, nil))
	err := runWithTimeout(t, 5*time.Second, "yield inside pcall", func() error {
		return L.DoString(`
			local co = coroutine.wrap(function()
				local ok, v = pcall(function()
					local x = coroutine.yield("first")
					return x
				end)
				return ok, v
			end)
			co()
			co("resumed")
		`)
	})
	if err == nil {
		t.Fatal("yield inside pcall now works in gopher-lua: revisit docs/CONCURRENCY_DESIGN.md")
	}

	// The main state must still work after the failed coroutine.
	if err := L.DoString(`result = 1 + 1`); err != nil {
		t.Fatalf("state unusable after the failed resume: %v", err)
	}
	if L.GetGlobal("result") != lua.LNumber(2) {
		t.Errorf("result = %v, want 2", L.GetGlobal("result"))
	}
}
