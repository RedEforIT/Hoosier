package luaapi_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"

	idb "git.initstack.org/initstack/Hoosier/internal/db"
)

func echoResult(q string) *idb.Result {
	return &idb.Result{Columns: []string{"q"}, Rows: [][]any{{q}}}
}

// waitFor fails the test if ch is not closed or sent to within a few seconds.
func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for: %s", what)
	}
}

// parallel and password are standard modules; futures only run work the
// application is allowed to do, and a state with no grants has none to start.
func TestFuturesAreStandardButGrantedModulesAreNot(t *testing.T) {
	L := newState(t)
	if got := eval(t, L, `parallel`); got == lua.LNil {
		t.Error("parallel global is missing, want it present for every application")
	}
	for _, name := range []string{"db", "apps"} {
		if got := eval(t, L, name); got != lua.LNil {
			t.Errorf("%s global = %v, want nil for an application without a grant", name, got)
		}
	}
}

// Three statements must be in flight at the same time. Each one waits until
// all three have started, so sequential execution cannot pass this test.
func TestAsyncStatementsRunConcurrently(t *testing.T) {
	var started int32
	all := make(chan struct{})
	f := &fakeDB{queryFn: func(ctx context.Context, q string, _ []any) (*idb.Result, error) {
		if atomic.AddInt32(&started, 1) == 3 {
			close(all)
		}
		select {
		case <-all:
			return echoResult(q), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			return nil, errors.New("statements did not run at the same time")
		}
	}}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		local a = db.query_async("A")
		local b = db.one_async("B")
		local c = db.query_async("C")
		local ra, rb, rc = parallel.all(a, b, c)
		assert(ra[1].q == "A", "first result")
		assert(rb.q == "B", "one_async gives a row")
		assert(rc[1].q == "C", "third result")
	`)
}

func TestAsyncAwaitReturnsWhatTheSynchronousCallReturns(t *testing.T) {
	f := &fakeDB{
		queryFn: func(context.Context, string, []any) (*idb.Result, error) {
			return &idb.Result{Columns: []string{"id", "n"}, Rows: [][]any{{int64(1), "x"}, {int64(2), "y"}}}, nil
		},
		execFn: func(context.Context, string, []any) (idb.ExecResult, error) {
			return idb.ExecResult{RowsAffected: 3, LastInsertID: 42}, nil
		},
	}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		local rows, cols = db.query_async("SELECT"):await()
		assert(#rows == 2 and rows[2].n == "y", "rows")
		assert(#cols == 2 and cols[1] == "id", "columns")
		local one = db.one_async("SELECT"):await()
		assert(one.id == 1, "first row")
		local r = db.exec_async("UPDATE"):await()
		assert(r.rows_affected == 3 and r.last_insert_id == 42, "exec result")
	`)

	f.queryFn = func(context.Context, string, []any) (*idb.Result, error) {
		return &idb.Result{Columns: []string{"id"}}, nil
	}
	doLua(t, L, `assert(db.one_async("SELECT"):await() == nil, "no row gives nil")`)
}

func TestAsyncChecksAndCopiesArgumentsBeforeStarting(t *testing.T) {
	f := &fakeDB{}
	L, _ := newDBState(t, f)
	mustFail(t, L, `db.query_async("q", {{1}})`, "unsupported type table")
	mustFail(t, L, `db.one_async("")`, "query is empty")
	mustFail(t, L, `db.exec_async("q", "x")`, "must be a list")

	f.mu.Lock()
	n := len(f.calls)
	f.mu.Unlock()
	if n != 0 {
		t.Errorf("a rejected async statement reached the driver: %d calls", n)
	}

	doLua(t, L, `
		local args = {1, "a"}
		local fut = db.query_async("q", args)
		args[1] = 99 -- too late to matter
		fut:await()
	`)
	f.mu.Lock()
	got := f.lastArgs
	f.mu.Unlock()
	if want := []any{int64(1), "a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("driver got %#v, want %#v", got, want)
	}
}

func TestAsyncErrorsAreRaisedAtAwaitAndSanitized(t *testing.T) {
	setDupClassifier(t)
	f := &fakeDB{execFn: func(context.Context, string, []any) (idb.ExecResult, error) {
		return idb.ExecResult{}, fakeDupErr{}
	}}
	L, logs := newDBState(t, f)
	doLua(t, L, `
		local fut = db.exec_async("INSERT") -- starting never raises
		local ok, e = pcall(fut.await, fut)
		assert(not ok and type(e) == "table", "error is a table")
		assert(e.kind == "duplicate_key" and e.code == 1062, "kind and code")
		assert(e.message == "duplicate key", "generic message")
		assert(not tostring(e):find("hunter2"), "no driver text")
	`)
	if !strings.Contains(logs.String(), "hunter2") {
		t.Errorf("the full driver error should be in the server log, got: %s", logs.String())
	}
}

func TestAsyncFutureCanBeAwaitedOnlyOnce(t *testing.T) {
	L, _ := newDBState(t, &fakeDB{})
	doLua(t, L, `
		local fut = db.query_async("q")
		fut:await()
		local ok, e = pcall(fut.await, fut)
		assert(not ok and tostring(e):find("already awaited"), tostring(e))
	`)
}

func TestAsyncFutureObjectIsLocked(t *testing.T) {
	L, _ := newDBState(t, &fakeDB{})
	doLua(t, L, `
		local fut = db.query_async("q")
		assert(getmetatable(fut) == "locked")
		assert(tostring(fut) == "future")
		fut:await()
	`)
}

func TestAsyncLimitsPendingFutures(t *testing.T) {
	f := &fakeDB{queryFn: func(ctx context.Context, q string, _ []any) (*idb.Result, error) {
		if q == "fast" {
			return echoResult(q), nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	L, _ := newDBState(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // releases the slow statements
	L.SetContext(ctx)
	doLua(t, L, `
		local pending = {}
		for i = 1, 15 do pending[i] = db.query_async("slow") end
		local fast = db.query_async("fast") -- the 16th
		local ok, e = pcall(db.query_async, "slow")
		assert(not ok and tostring(e):find("too many pending"), tostring(e))
		fast:await() -- frees a slot
		db.query_async("fast"):await() -- works again
	`)
}

func TestAsyncIsCanceledWhenTheRequestEnds(t *testing.T) {
	started := make(chan struct{})
	sawCancel := make(chan struct{})
	f := &fakeDB{queryFn: func(ctx context.Context, _ string, _ []any) (*idb.Result, error) {
		close(started)
		<-ctx.Done()
		close(sawCancel)
		return nil, ctx.Err()
	}}
	L, _ := newDBState(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	L.SetContext(ctx)

	doLua(t, L, `local never_awaited = db.query_async("slow")`)
	waitFor(t, started, "the statement to start")
	cancel() // the request is over
	waitFor(t, sawCancel, "the statement to see the cancellation")
}

func TestAsyncFutureCannotBeAwaitedByAnotherRequest(t *testing.T) {
	sawCancel := make(chan struct{}, 1)
	f := &fakeDB{queryFn: func(ctx context.Context, q string, _ []any) (*idb.Result, error) {
		if q == "slow" {
			<-ctx.Done()
			sawCancel <- struct{}{}
			return nil, ctx.Err()
		}
		return echoResult(q), nil
	}}
	L, _ := newDBState(t, f)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	L.SetContext(ctx1)
	doLua(t, L, `old = db.query_async("slow")`) // stays in a global: the state is not frozen in this test

	// The next request that uses the same pooled state.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	L.SetContext(ctx2)
	doLua(t, L, `
		local ok, e = pcall(old.await, old)
		assert(not ok and tostring(e):find("another request"), tostring(e))
	`)
	waitFor(t, sawCancel, "the old statement to be canceled")
}

func TestAsyncStartCancelsFuturesLeftByAnEarlierRequest(t *testing.T) {
	sawCancel := make(chan struct{}, 1)
	f := &fakeDB{queryFn: func(ctx context.Context, q string, _ []any) (*idb.Result, error) {
		if q == "slow" {
			<-ctx.Done()
			sawCancel <- struct{}{}
			return nil, ctx.Err()
		}
		return echoResult(q), nil
	}}
	L, _ := newDBState(t, f)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	L.SetContext(ctx1)
	doLua(t, L, `local left_behind = db.query_async("slow")`)

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	L.SetContext(ctx2)
	doLua(t, L, `db.query_async("fast"):await()`) // starting a new one cleans up the old
	waitFor(t, sawCancel, "the left-behind statement to be canceled")
}

func TestAsyncRefusedInsideTransactions(t *testing.T) {
	f := &fakeDB{}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		db.transaction(function(tx)
			local ok, e = pcall(db.query_async, "q")
			assert(not ok and tostring(e):find("not available inside db.transaction"), tostring(e))
			assert(tx.query_async == nil and tx.one_async == nil and tx.exec_async == nil)
		end)
	`)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.HasPrefix(c, "db:") {
			t.Errorf("a pool statement reached the driver inside a transaction: %s", c)
		}
	}
}

func TestAsyncRefusedInsideCoroutines(t *testing.T) {
	L, _ := newDBState(t, &fakeDB{})
	doLua(t, L, `
		local ok, e = coroutine.wrap(function() return pcall(db.query_async, "q") end)()
		assert(not ok and tostring(e):find("coroutine"), tostring(e))

		local fut = db.query_async("q")
		local ok2, e2 = coroutine.wrap(function() return pcall(fut.await, fut) end)()
		assert(not ok2 and tostring(e2):find("coroutine"), tostring(e2))
		fut:await() -- still fine on the main state
	`)
}

func TestParallelAllCancelsTheRestWhenOneFails(t *testing.T) {
	sawCancel := make(chan struct{}, 1)
	f := &fakeDB{queryFn: func(ctx context.Context, q string, _ []any) (*idb.Result, error) {
		switch q {
		case "bad":
			return nil, errors.New("boom")
		case "slow":
			<-ctx.Done()
			sawCancel <- struct{}{}
			return nil, ctx.Err()
		}
		return echoResult(q), nil
	}}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		local a = db.query_async("bad")
		local b = db.query_async("slow")
		local ok, e = pcall(parallel.all, a, b)
		assert(not ok and e.kind == "error", "the first failure propagates")
		local ok2, e2 = pcall(b.await, b)
		assert(not ok2 and tostring(e2):find("already awaited"), "the canceled future is consumed: " .. tostring(e2))
	`)
	waitFor(t, sawCancel, "the slow statement to be canceled")
}

func TestParallelAllArguments(t *testing.T) {
	L, _ := newDBState(t, &fakeDB{})
	mustFail(t, L, `parallel.all(1)`, "userdata expected")
	mustFail(t, L, `parallel.all({})`, "userdata expected")
	mustFail(t, L, `local a = db.query_async("q"); parallel.all(a, a)`, "passed twice")
	doLua(t, L, `assert(select("#", parallel.all()) == 0, "no futures, no results")`)
}

func TestAsyncPanicInTheDriverIsContained(t *testing.T) {
	f := &fakeDB{queryFn: func(context.Context, string, []any) (*idb.Result, error) {
		panic("driver exploded")
	}}
	L, logs := newDBState(t, f)
	doLua(t, L, `
		local fut = db.query_async("q")
		local ok, e = pcall(fut.await, fut)
		assert(not ok and e.kind == "error", "reported as a database error")
		assert(not tostring(e):find("exploded"), "no panic text for the script")
	`)
	if !strings.Contains(logs.String(), "panic in async operation") {
		t.Errorf("the panic should be logged, got: %s", logs.String())
	}
}
