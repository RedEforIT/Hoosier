package luaapi_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"

	idb "git.initstack.org/initstack/Hoosier/internal/db"
	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/luavm"
)

// fakeDB implements idb.Database without a server. It records every statement
// as "db: <sql>" or "tx: <sql>".
type fakeDB struct {
	queryFn func(ctx context.Context, q string, args []any) (*idb.Result, error)
	execFn  func(ctx context.Context, q string, args []any) (idb.ExecResult, error)

	beginErr  error
	commitErr error

	mu       sync.Mutex // guards calls, lastArgs and lastCtx (async statements run concurrently)
	calls    []string
	lastArgs []any
	lastCtx  context.Context
	tx       *fakeTx
}

func (f *fakeDB) record(prefix string, ctx context.Context, q string, args []any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, prefix+": "+q)
	f.lastArgs = args
	f.lastCtx = ctx
}

func (f *fakeDB) query(prefix string, ctx context.Context, q string, args []any) (*idb.Result, error) {
	f.record(prefix, ctx, q, args)
	if f.queryFn != nil {
		return f.queryFn(ctx, q, args)
	}
	return &idb.Result{}, nil
}

func (f *fakeDB) exec(prefix string, ctx context.Context, q string, args []any) (idb.ExecResult, error) {
	f.record(prefix, ctx, q, args)
	if f.execFn != nil {
		return f.execFn(ctx, q, args)
	}
	return idb.ExecResult{}, nil
}

func (f *fakeDB) Query(ctx context.Context, q string, args ...any) (*idb.Result, error) {
	return f.query("db", ctx, q, args)
}

func (f *fakeDB) Exec(ctx context.Context, q string, args ...any) (idb.ExecResult, error) {
	return f.exec("db", ctx, q, args)
}

func (f *fakeDB) Begin(context.Context) (idb.Tx, error) {
	if f.beginErr != nil {
		return nil, f.beginErr
	}
	f.tx = &fakeTx{f: f}
	return f.tx, nil
}

type fakeTx struct {
	f                  *fakeDB
	commits, rollbacks int
}

func (t *fakeTx) Query(ctx context.Context, q string, args ...any) (*idb.Result, error) {
	return t.f.query("tx", ctx, q, args)
}

func (t *fakeTx) Exec(ctx context.Context, q string, args ...any) (idb.ExecResult, error) {
	return t.f.exec("tx", ctx, q, args)
}

func (t *fakeTx) Commit() error {
	t.commits++
	return t.f.commitErr
}

func (t *fakeTx) Rollback() error {
	t.rollbacks++
	return nil
}

// fakeDupErr stands in for a driver's duplicate-key error. Its text contains
// things that must never reach a script.
type fakeDupErr struct{}

func (fakeDupErr) Error() string {
	return "Error 1062: Duplicate entry 'bob' for key 'users.name' (password=hunter2)"
}

// newDBState returns a state that is "handling a request": the registry is
// sealed and a context is set. The buffer receives the log output.
func newDBState(t *testing.T, f *fakeDB) (*lua.LState, *bytes.Buffer) {
	t.Helper()
	logs := &bytes.Buffer{}
	L := luavm.New(t.TempDir())
	reg := luaapi.Install(L, luaapi.Deps{
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
		DB:     f,
	})
	reg.Seal()
	L.SetContext(context.Background())
	t.Cleanup(L.Close)
	return L, logs
}

func setDupClassifier(t *testing.T) {
	t.Helper()
	idb.SetClassifier(func(err error) (string, int) {
		var d fakeDupErr
		if errors.As(err, &d) {
			return idb.KindDuplicateKey, 1062
		}
		return "", 0
	})
	t.Cleanup(func() { idb.SetClassifier(nil) })
}

func doLua(t *testing.T, L *lua.LState, code string) {
	t.Helper()
	if err := L.DoString(code); err != nil {
		t.Fatalf("lua error: %v", err)
	}
}

func TestDBModuleAbsentWithoutDatabase(t *testing.T) {
	L := newState(t) // no DB in Deps
	if got := eval(t, L, `db`); got != lua.LNil {
		t.Errorf("db global = %v, want nil for an application without a grant", got)
	}
}

func TestDBQueryConvertsRows(t *testing.T) {
	f := &fakeDB{queryFn: func(context.Context, string, []any) (*idb.Result, error) {
		return &idb.Result{
			Columns: []string{"id", "name", "bio", "big", "ubig", "score", "ok", "raw", "made", "n"},
			Rows: [][]any{{
				int64(7), "ann", nil, int64(1 << 60), uint64(1 << 63), 1.5, true,
				[]byte("bytes"), time.Unix(1700000000, 500_000_000).UTC(), int64(-5),
			}},
		}, nil
	}}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		local rows, cols = db.query("SELECT x")
		assert(#rows == 1, "row count")
		local r = rows[1]
		assert(r.id == 7 and r.name == "ann", "plain values")
		assert(r.bio == nil, "NULL is an absent key")
		assert(r.big == "1152921504606846976", "int64 beyond 2^53 becomes a string")
		assert(r.ubig == "9223372036854775808", "uint64 beyond 2^53 becomes a string")
		assert(r.score == 1.5 and r.ok == true, "float and bool")
		assert(r.raw == "bytes", "bytes become a string")
		assert(r.made == 1700000000.5, "time becomes a timestamp")
		assert(r.n == -5, "negative int")
		assert(#cols == 10 and cols[1] == "id" and cols[10] == "n", "columns")
	`)
}

func TestDBQueryEmptyResult(t *testing.T) {
	f := &fakeDB{queryFn: func(context.Context, string, []any) (*idb.Result, error) {
		return &idb.Result{Columns: []string{"id"}}, nil
	}}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		local rows, cols = db.query("SELECT id FROM t WHERE 0")
		assert(type(rows) == "table" and #rows == 0)
		assert(#cols == 1)
	`)
}

func TestDBOneReturnsFirstRowOrNil(t *testing.T) {
	f := &fakeDB{}
	L, _ := newDBState(t, f)
	f.queryFn = func(context.Context, string, []any) (*idb.Result, error) {
		return &idb.Result{Columns: []string{"id"}, Rows: [][]any{{int64(1)}, {int64(2)}}}, nil
	}
	doLua(t, L, `assert(db.one("SELECT id").id == 1)`)
	f.queryFn = func(context.Context, string, []any) (*idb.Result, error) {
		return &idb.Result{Columns: []string{"id"}}, nil
	}
	doLua(t, L, `assert(db.one("SELECT id") == nil)`)
}

func TestDBExecReportsAffectedRowsAndInsertID(t *testing.T) {
	f := &fakeDB{execFn: func(context.Context, string, []any) (idb.ExecResult, error) {
		return idb.ExecResult{RowsAffected: 3, LastInsertID: 42}, nil
	}}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		local r = db.exec("UPDATE t SET a = 1")
		assert(r.rows_affected == 3 and r.last_insert_id == 42)
	`)
}

func TestDBConvertsArguments(t *testing.T) {
	f := &fakeDB{}
	L, _ := newDBState(t, f)
	doLua(t, L, `db.query("q", {1, "a", true, 1.5, db.null, 2.0, -7})`)
	want := []any{int64(1), "a", true, 1.5, nil, int64(2), int64(-7)}
	if !reflect.DeepEqual(f.lastArgs, want) {
		t.Errorf("driver got %#v\nwant %#v", f.lastArgs, want)
	}

	doLua(t, L, `db.exec("q")`)
	if len(f.lastArgs) != 0 {
		t.Errorf("no arguments should reach the driver as none, got %#v", f.lastArgs)
	}
}

func TestDBRejectsBadArguments(t *testing.T) {
	L, _ := newDBState(t, &fakeDB{})
	mustFail(t, L, `db.query("q", {{1}})`, "unsupported type table")
	mustFail(t, L, `db.query("q", {function() end})`, "unsupported type function")
	mustFail(t, L, `db.query("q", {0/0})`, "NaN")
	mustFail(t, L, `db.query("q", {1/0})`, "Inf")
	mustFail(t, L, `db.query("q", {1, nil, 3})`, "without holes")
	mustFail(t, L, `db.query("q", {a = 1})`, "without holes")
	mustFail(t, L, `db.query("q", {[1.5] = 1})`, "without holes")
	mustFail(t, L, `db.query("q", "x")`, "must be a list")
	mustFail(t, L, `local t = {}; for i = 1, 1001 do t[i] = i end; db.query("q", t)`, "too many arguments")
}

func TestDBRejectsBadQueries(t *testing.T) {
	f := &fakeDB{}
	L, _ := newDBState(t, f)
	mustFail(t, L, `db.query("")`, "query is empty")
	mustFail(t, L, `db.query("   ")`, "query is empty")
	mustFail(t, L, `local s = "x"; for i = 1, 17 do s = s .. s end; db.query(s)`, "longer than")
	mustFail(t, L, `db.query()`, "string expected")
	if len(f.calls) != 0 {
		t.Errorf("a rejected query reached the driver: %v", f.calls)
	}
}

func TestDBRejectsDuplicateColumnNames(t *testing.T) {
	f := &fakeDB{queryFn: func(context.Context, string, []any) (*idb.Result, error) {
		return &idb.Result{Columns: []string{"id", "id"}, Rows: [][]any{{int64(1), int64(2)}}}, nil
	}}
	L, _ := newDBState(t, f)
	mustFail(t, L, `db.query("SELECT a.id, b.id FROM a, b")`, "two columns named")
}

type dbCtxKey struct{}

func TestDBPassesTheRequestContext(t *testing.T) {
	f := &fakeDB{}
	L, _ := newDBState(t, f)
	L.SetContext(context.WithValue(context.Background(), dbCtxKey{}, "marker"))
	doLua(t, L, `db.query("q")`)
	if f.lastCtx == nil || f.lastCtx.Value(dbCtxKey{}) != "marker" {
		t.Error("the driver did not get the request's context")
	}
}

func TestDBOnlyDuringARequest(t *testing.T) {
	f := &fakeDB{}

	// While app.lua is loading (registry not sealed).
	L := luavm.New(t.TempDir())
	luaapi.Install(L, luaapi.Deps{DB: f, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	L.SetContext(context.Background())
	t.Cleanup(L.Close)
	mustFail(t, L, `db.query("SELECT 1")`, "while handling a request")
	mustFail(t, L, `db.transaction(function() end)`, "while handling a request")

	// Sealed but no request context.
	L2 := luavm.New(t.TempDir())
	reg := luaapi.Install(L2, luaapi.Deps{DB: f, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	reg.Seal()
	t.Cleanup(L2.Close)
	mustFail(t, L2, `db.query("SELECT 1")`, "no request in progress")

	if len(f.calls) != 0 {
		t.Errorf("statements reached the driver outside a request: %v", f.calls)
	}
}

func TestDBErrorsAreSanitizedAndLogged(t *testing.T) {
	setDupClassifier(t)
	f := &fakeDB{execFn: func(context.Context, string, []any) (idb.ExecResult, error) {
		return idb.ExecResult{}, fakeDupErr{}
	}}
	L, logs := newDBState(t, f)
	doLua(t, L, `
		local ok, e = pcall(db.exec, "INSERT")
		assert(not ok)
		assert(type(e) == "table", "error is a table")
		assert(e.kind == "duplicate_key" and e.code == 1062, "kind and code")
		assert(e.message == "duplicate key", "generic message")
		assert(tostring(e) == "db error (duplicate_key): duplicate key", "tostring")
		assert(not tostring(e):find("hunter2") and not e.message:find("bob"), "no driver text")
	`)
	out := logs.String()
	if !strings.Contains(out, "hunter2") || !strings.Contains(out, "duplicate_key") {
		t.Errorf("the full driver error should be in the server log, got: %s", out)
	}
}

func TestDBErrorKinds(t *testing.T) {
	cases := []struct {
		err  error
		kind string
	}{
		{errors.New("boom secret"), "error"},
		{idb.ErrTooManyRows, "too_many_rows"},
		{fmt.Errorf("query: %w", context.DeadlineExceeded), "timeout"},
		{fmt.Errorf("query: %w", context.Canceled), "canceled"},
	}
	for _, c := range cases {
		c := c
		f := &fakeDB{queryFn: func(context.Context, string, []any) (*idb.Result, error) { return nil, c.err }}
		L, _ := newDBState(t, f)
		doLua(t, L, fmt.Sprintf(`
			local ok, e = pcall(db.query, "SELECT 1")
			assert(not ok and e.kind == %q, "kind: " .. tostring(e.kind))
			assert(e.code == nil, "no code when the driver gave none")
			assert(not tostring(e):find("secret"))
		`, c.kind))
	}
}

func TestDBUncaughtErrorStillFailsTheHandler(t *testing.T) {
	f := &fakeDB{queryFn: func(context.Context, string, []any) (*idb.Result, error) {
		return nil, errors.New("down")
	}}
	L, _ := newDBState(t, f)
	if err := L.DoString(`db.query("SELECT 1")`); err == nil {
		t.Fatal("an uncaught database error must fail the handler")
	}
}

func TestDBTransactionCommits(t *testing.T) {
	f := &fakeDB{}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		local out = db.transaction(function(tx)
			tx.exec("INSERT a", {1})
			tx.query("SELECT b")
			tx:exec("INSERT c")
			tx:one("SELECT d")
			return "done"
		end)
		assert(out == "done", "transaction returns what the function returns")
		assert(db.transaction(function() end) == nil)
	`)
	want := []string{"tx: INSERT a", "tx: SELECT b", "tx: INSERT c", "tx: SELECT d"}
	if got := f.calls[:4]; !reflect.DeepEqual(got, want) {
		t.Errorf("calls = %v\nwant %v", got, want)
	}
	if f.tx.commits != 1 || f.tx.rollbacks != 0 {
		t.Errorf("commits=%d rollbacks=%d, want 1 and 0", f.tx.commits, f.tx.rollbacks)
	}
}

func TestDBTransactionRollsBackWhenTheFunctionRaises(t *testing.T) {
	f := &fakeDB{}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		local ok, e = pcall(db.transaction, function(tx)
			tx.exec("INSERT a")
			error("boom")
		end)
		assert(not ok and tostring(e):find("boom"), "original error is kept")
	`)
	if f.tx.commits != 0 || f.tx.rollbacks != 1 {
		t.Errorf("commits=%d rollbacks=%d, want 0 and 1", f.tx.commits, f.tx.rollbacks)
	}
}

func TestDBTransactionKeepsADatabaseErrorValue(t *testing.T) {
	setDupClassifier(t)
	f := &fakeDB{execFn: func(context.Context, string, []any) (idb.ExecResult, error) {
		return idb.ExecResult{}, fakeDupErr{}
	}}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		local ok, e = pcall(db.transaction, function(tx) tx.exec("INSERT") end)
		assert(not ok and e.kind == "duplicate_key" and e.code == 1062)
	`)
	if f.tx.commits != 0 || f.tx.rollbacks != 1 {
		t.Errorf("commits=%d rollbacks=%d, want 0 and 1", f.tx.commits, f.tx.rollbacks)
	}
}

func TestDBTransactionRefusesNestingAndPoolCallsInside(t *testing.T) {
	f := &fakeDB{}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		db.transaction(function(tx)
			local ok, e = pcall(db.query, "SELECT 1")
			assert(not ok and tostring(e):find("tx object"), "pool query inside a transaction")
			local ok2, e2 = pcall(db.exec, "UPDATE t SET a = 1")
			assert(not ok2 and tostring(e2):find("tx object"), "pool exec inside a transaction")
			local ok3, e3 = pcall(db.transaction, function() end)
			assert(not ok3 and tostring(e3):find("nested"), "nested transaction")
		end)
	`)
	for _, c := range f.calls {
		if strings.HasPrefix(c, "db:") {
			t.Errorf("a pool statement reached the driver inside a transaction: %s", c)
		}
	}
	if f.tx.commits != 1 {
		t.Errorf("the refusals were caught, so the transaction should still commit; commits=%d", f.tx.commits)
	}
}

func TestDBTransactionObjectIsDeadAfterwardsAndPoolWorksAgain(t *testing.T) {
	f := &fakeDB{}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		local saved
		db.transaction(function(tx) saved = tx end)
		local ok, e = pcall(saved.exec, "x")
		assert(not ok and tostring(e):find("finished"), "stale tx object")
		db.query("SELECT 1") -- the state is usable again
	`)
}

func TestDBTransactionIsRolledBackWhenAFailedStatementWasCaught(t *testing.T) {
	f := &fakeDB{execFn: func(_ context.Context, q string, _ []any) (idb.ExecResult, error) {
		if q == "FAILS" {
			return idb.ExecResult{}, errors.New("nope")
		}
		return idb.ExecResult{}, nil
	}}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		local ok, e = pcall(db.transaction, function(tx)
			local ok2 = pcall(tx.exec, "FAILS")
			assert(not ok2)
			local ok3, e3 = pcall(tx.exec, "INSERT")
			assert(not ok3 and tostring(e3):find("failed"), "later statements are refused")
		end)
		assert(not ok and tostring(e):find("rolled back"), tostring(e))
	`)
	if f.tx.commits != 0 || f.tx.rollbacks != 1 {
		t.Errorf("commits=%d rollbacks=%d, want 0 and 1", f.tx.commits, f.tx.rollbacks)
	}
}

func TestDBTransactionBeginAndCommitFailures(t *testing.T) {
	// Begin fails: the function never runs.
	f := &fakeDB{beginErr: errors.New("connection refused")}
	L, _ := newDBState(t, f)
	doLua(t, L, `
		local ran = false
		local ok, e = pcall(db.transaction, function() ran = true end)
		assert(not ok and e.kind == "error" and not ran)
		db.query("SELECT 1") -- inTx was not left set
	`)

	// Commit fails: reported as a database error.
	f2 := &fakeDB{commitErr: errors.New("commit failed secret")}
	L2, _ := newDBState(t, f2)
	doLua(t, L2, `
		local ok, e = pcall(db.transaction, function(tx) tx.exec("INSERT") end)
		assert(not ok and e.kind == "error")
		assert(not tostring(e):find("secret"))
		db.query("SELECT 1")
	`)
}
