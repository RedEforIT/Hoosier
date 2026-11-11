package luaapi_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"

	idb "git.initstack.org/initstack/Hoosier/internal/db"
	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/luavm"
)

// fakeCaller implements luaapi.AppCaller. With no fn set it answers 200 with
// the target's name as the body.
type fakeCaller struct {
	fn func(ctx context.Context, to string, req luaapi.CallRequest) (*luaapi.Response, error)

	mu    sync.Mutex
	calls []string
}

func (c *fakeCaller) CallApp(ctx context.Context, to string, req luaapi.CallRequest) (*luaapi.Response, error) {
	c.mu.Lock()
	c.calls = append(c.calls, to+" "+req.Method+" "+req.Path)
	fn := c.fn
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, to, req)
	}
	return &luaapi.Response{Status: 200, Header: http.Header{"X-From": {to}}, Body: []byte(to)}, nil
}

func (c *fakeCaller) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

// newAppsState returns a state that is "handling a request" and holds an apps
// grant, plus a database grant when f is not nil.
func newAppsState(t *testing.T, c *fakeCaller, f *fakeDB) (*lua.LState, *bytes.Buffer) {
	t.Helper()
	logs := &bytes.Buffer{}
	deps := luaapi.Deps{
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
		Apps:   c,
	}
	if f != nil {
		deps.DB = f // only when set: a nil *fakeDB would be a non-nil interface
	}
	L := luavm.New(t.TempDir())
	reg := luaapi.Install(L, deps)
	reg.Seal()
	L.SetContext(context.Background())
	t.Cleanup(L.Close)
	return L, logs
}

func TestAppsAsyncAndParallelExistWithOnlyAnAppsGrant(t *testing.T) {
	L, _ := newAppsState(t, &fakeCaller{}, nil)
	doLua(t, L, `
		assert(type(apps.call_async) == "function", "apps.call_async")
		assert(type(parallel.all) == "function", "parallel.all")
		assert(db == nil, "no db grant, no db global")
	`)
}

// Two calls must be in flight together: each waits for the other to start, so
// running them one after the other cannot pass.
func TestAppsCallAsyncRunsConcurrently(t *testing.T) {
	var started int32
	both := make(chan struct{})
	c := &fakeCaller{fn: func(ctx context.Context, to string, _ luaapi.CallRequest) (*luaapi.Response, error) {
		if atomic.AddInt32(&started, 1) == 2 {
			close(both)
		}
		select {
		case <-both:
			return &luaapi.Response{Status: 200, Body: []byte(to)}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			return nil, errors.New("calls did not run at the same time")
		}
	}}
	L, _ := newAppsState(t, c, nil)
	doLua(t, L, `
		local a = apps.call_async("one", "GET", "/a")
		local b = apps.call_async("two", "GET", "/b")
		local ra, rb = parallel.all(a, b)
		assert(ra.status == 200 and ra.body == "one", "first result")
		assert(rb.status == 200 and rb.body == "two", "second result")
	`)
}

func TestAppsCallAsyncReturnsWhatCallReturns(t *testing.T) {
	c := &fakeCaller{fn: func(_ context.Context, to string, req luaapi.CallRequest) (*luaapi.Response, error) {
		return &luaapi.Response{
			Status: 201,
			Header: http.Header{"Content-Type": {"application/json"}, "X-Path": {req.Path}},
			Body:   []byte(`{"to":"` + to + `"}`),
		}, nil
	}}
	L, _ := newAppsState(t, c, nil)
	doLua(t, L, `
		local sync = apps.call("svc", "POST", "/items", { json = { a = 1 } })
		local async = apps.call_async("svc", "POST", "/items", { json = { a = 1 } }):await()
		assert(async.status == 201 and async.status == sync.status, "status")
		assert(async.body == sync.body, "body")
		assert(async.json.to == "svc" and sync.json.to == "svc", "json")
		assert(async.headers["x-path"] == "/items" and sync.headers["x-path"] == "/items", "headers")
	`)
}

func TestAppsCallAsyncChecksArgumentsBeforeStarting(t *testing.T) {
	c := &fakeCaller{}
	L, _ := newAppsState(t, c, nil)
	mustFail(t, L, `apps.call_async("svc", "TRACE", "/a")`, "unsupported method")
	mustFail(t, L, `apps.call_async("svc", "GET", "/a?x=1")`, "apps.call_async:")
	mustFail(t, L, `apps.call_async("svc", "GET", "/a/../b")`, "apps.call_async:")
	mustFail(t, L, `apps.call_async("svc", "GET", "/a", { nope = 1 })`, "unknown option")
	mustFail(t, L, `apps.call_async("svc", "GET")`, "string expected")
	if n := c.callCount(); n != 0 {
		t.Errorf("a rejected async call reached the caller: %d calls", n)
	}
}

func TestAppsCallAsyncErrorsAreRaisedAtAwait(t *testing.T) {
	c := &fakeCaller{fn: func(_ context.Context, to string, _ luaapi.CallRequest) (*luaapi.Response, error) {
		switch to {
		case "denied":
			return nil, luaapi.ErrNotPermitted
		case "deep":
			return nil, luaapi.ErrCallDepth
		}
		return nil, errors.New("connection to 10.1.2.3 refused (secret detail)")
	}}
	L, _ := newAppsState(t, c, nil)
	doLua(t, L, `
		local function awaiting(name)
			local fut = apps.call_async(name, "GET", "/") -- starting never raises
			local ok, e = pcall(fut.await, fut)
			assert(not ok, "await must raise for " .. name)
			return tostring(e)
		end
		assert(awaiting("denied"):find("apps.call_async: not permitted", 1, true))
		assert(awaiting("deep"):find("call depth limit reached", 1, true))
		local other = awaiting("broken")
		assert(other:find("call failed", 1, true), other)
		assert(not other:find("secret") and not other:find("10.1.2.3"), "no internal detail: " .. other)
	`)
}

func TestAppsCallAsyncIsCanceledWhenTheRequestEnds(t *testing.T) {
	started := make(chan struct{})
	sawCancel := make(chan struct{})
	c := &fakeCaller{fn: func(ctx context.Context, _ string, _ luaapi.CallRequest) (*luaapi.Response, error) {
		close(started)
		<-ctx.Done()
		close(sawCancel)
		return nil, ctx.Err()
	}}
	L, _ := newAppsState(t, c, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	L.SetContext(ctx)

	doLua(t, L, `local never_awaited = apps.call_async("slow", "GET", "/")`)
	waitFor(t, started, "the call to start")
	cancel() // the request is over
	waitFor(t, sawCancel, "the call to see the cancellation")
}

func TestAppsCallAsyncKeepsTheCallContextValues(t *testing.T) {
	// The depth and caller marks travel in the context, and a future runs under
	// a child of the request's context, so they must still be there.
	var depth atomic.Int32
	var caller atomic.Value
	c := &fakeCaller{fn: func(ctx context.Context, to string, _ luaapi.CallRequest) (*luaapi.Response, error) {
		depth.Store(int32(luaapi.CallDepth(ctx)))
		caller.Store(luaapi.CallerName(ctx))
		return &luaapi.Response{Status: 200}, nil
	}}
	L, _ := newAppsState(t, c, nil)
	L.SetContext(luaapi.WithCall(context.Background(), "shop", 2))
	doLua(t, L, `apps.call_async("svc", "GET", "/"):await()`)
	if depth.Load() != 2 || caller.Load() != "shop" {
		t.Errorf("depth=%d caller=%v, want 2 and shop", depth.Load(), caller.Load())
	}
}

func TestAppsCallAsyncRefusedInsideCoroutines(t *testing.T) {
	c := &fakeCaller{}
	L, _ := newAppsState(t, c, nil)
	doLua(t, L, `
		local ok, e = coroutine.wrap(function() return pcall(apps.call_async, "svc", "GET", "/") end)()
		assert(not ok and tostring(e):find("coroutine"), tostring(e))
	`)
	if n := c.callCount(); n != 0 {
		t.Errorf("a refused call reached the caller: %d calls", n)
	}
}

// A database statement and a call to another application, in flight together.
func TestParallelAllMixesDatabaseAndAppCalls(t *testing.T) {
	var started int32
	both := make(chan struct{})
	arrive := func(ctx context.Context) error {
		if atomic.AddInt32(&started, 1) == 2 {
			close(both)
		}
		select {
		case <-both:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("the two operations did not run at the same time")
		}
	}
	c := &fakeCaller{fn: func(ctx context.Context, to string, _ luaapi.CallRequest) (*luaapi.Response, error) {
		if err := arrive(ctx); err != nil {
			return nil, err
		}
		return &luaapi.Response{Status: 200, Body: []byte(to)}, nil
	}}
	f := &fakeDB{queryFn: func(ctx context.Context, q string, _ []any) (*idb.Result, error) {
		if err := arrive(ctx); err != nil {
			return nil, err
		}
		return echoResult(q), nil
	}}
	L, _ := newAppsState(t, c, f)
	doLua(t, L, `
		local q = db.query_async("Q")
		local s = apps.call_async("stats", "GET", "/u/1")
		local rows, resp = parallel.all(q, s)
		assert(rows[1].q == "Q", "database result")
		assert(resp.status == 200 and resp.body == "stats", "app call result")
	`)
}

func TestAppsCallAsyncLimitIsSharedWithDatabaseFutures(t *testing.T) {
	block := make(chan struct{})
	c := &fakeCaller{fn: func(ctx context.Context, _ string, _ luaapi.CallRequest) (*luaapi.Response, error) {
		select {
		case <-block:
		case <-ctx.Done():
		}
		return &luaapi.Response{Status: 200}, nil
	}}
	L, _ := newAppsState(t, c, &fakeDB{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer close(block)
	L.SetContext(ctx)
	doLua(t, L, `
		local pending = {}
		for i = 1, 8 do pending[#pending + 1] = apps.call_async("svc", "GET", "/") end
		for i = 1, 8 do pending[#pending + 1] = db.query_async("q") end
		local ok, e = pcall(apps.call_async, "svc", "GET", "/")
		assert(not ok and tostring(e):find("too many pending"), tostring(e))
	`)
}
