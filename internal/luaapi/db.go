package luaapi

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	lua "github.com/yuin/gopher-lua"

	idb "git.initstack.org/initstack/Hoosier/internal/db"
)

const (
	maxQueryBytes = 64 << 10 // longest SQL text a script may send
	maxQueryArgs  = 1000     // most placeholders in one statement
	maxExactInt   = 1 << 53  // integers beyond this do not survive a float64
)

// What a script sees in a database error. The driver's own text can contain
// SQL fragments and server details, so it goes to the log, never to Lua.
var dbErrorMessages = map[string]string{
	idb.KindError:        "database error",
	idb.KindTimeout:      "database timeout",
	idb.KindCanceled:     "database request canceled",
	idb.KindTooManyRows:  "result has too many rows",
	idb.KindDuplicateKey: "duplicate key",
	idb.KindDeadlock:     "deadlock, retry the transaction",
	idb.KindLockTimeout:  "lock wait timeout",
	idb.KindForeignKey:   "foreign key constraint failed",
}

type dbOp int

const (
	opQuery dbOp = iota
	opOne
	opExec
)

// txState tracks one db.transaction call.
type txState struct {
	done   bool // the transaction has ended; its tx object is dead
	failed bool // a statement failed (the script may have caught the error)
}

// dbModule is the per-state implementation of the db module. A state is only
// ever used by one goroutine at a time, so inTx needs no lock.
type dbModule struct {
	reg      *Registry
	database idb.Database
	log      *slog.Logger
	futures  *futureSet
	null     *lua.LUserData
	errMeta  *lua.LTable
	inTx     bool
}

// installDB adds the db module. It is only called for applications that hold
// a database grant; every other application has no db global at all.
//
//	db.query(sql [, args])  -> rows, columns   rows: list of tables keyed by column name
//	db.one(sql [, args])    -> first row, or nil
//	db.exec(sql [, args])   -> {rows_affected, last_insert_id}
//	db.transaction(fn)      -> whatever fn returns; fn receives tx with query/one/exec
//	db.null                 -> the SQL NULL argument (nil cannot sit in a list)
//
// db.query_async, db.one_async and db.exec_async take the same arguments but
// return a future at once; future:await() (or parallel.all) returns exactly
// what the synchronous call returns. See future.go.
//
// Values travel only as arguments (?), never as part of the SQL text. A failure
// raises a table {kind, code, message}; see dbErrorMessages.
func installDB(L *lua.LState, reg *Registry, database idb.Database, lg *slog.Logger, fs *futureSet) {
	if lg == nil {
		lg = slog.Default()
	}
	m := &dbModule{reg: reg, database: database, log: lg, futures: fs}
	m.null = L.NewUserData()

	m.errMeta = L.NewTable()
	m.errMeta.RawSetString("__tostring", L.NewFunction(func(L *lua.LState) int {
		kind, msg := idb.KindError, dbErrorMessages[idb.KindError]
		if t, ok := L.Get(1).(*lua.LTable); ok {
			if s, ok := t.RawGetString("kind").(lua.LString); ok {
				kind = string(s)
			}
			if s, ok := t.RawGetString("message").(lua.LString); ok {
				msg = string(s)
			}
		}
		L.Push(lua.LString("db error (" + kind + "): " + msg))
		return 1
	}))

	mod := L.NewTable()
	mod.RawSetString("null", m.null)
	for name, kind := range map[string]dbOp{"query": opQuery, "one": opOne, "exec": opExec} {
		name, kind := name, kind
		mod.RawSetString(name, L.NewFunction(func(L *lua.LState) int {
			return m.op(L, m.database, nil, "db."+name, 1, kind)
		}))
		asyncName := name + "_async"
		mod.RawSetString(asyncName, L.NewFunction(func(L *lua.LState) int {
			return m.async(L, "db."+asyncName, kind)
		}))
	}
	mod.RawSetString("transaction", L.NewFunction(m.transaction))
	L.SetGlobal("db", mod)
}

// requireRequest returns the request context, or raises when called while the
// application is loading or outside a request.
func (m *dbModule) requireRequest(L *lua.LState, name string) {
	if !m.reg.sealed {
		L.RaiseError("%s: can only be called while handling a request", name)
	}
	if L.Context() == nil {
		L.RaiseError("%s: no request in progress", name)
	}
}

// dbCall is a statement that has been checked and converted. Preparing it
// needs the Lua state; running it does not, so a call can run on another
// goroutine (db.*_async) or inline (db.query and friends).
type dbCall struct {
	name  string
	kind  dbOp
	query string
	args  []any
	q     idb.Querier
	tx    *txState // nil for the pool
}

// run executes the statement. It never touches Lua values, so it is safe on
// any goroutine. out is an idb.ExecResult for opExec and a *idb.Result
// otherwise.
func (c *dbCall) run(ctx context.Context) (any, error) {
	if c.kind == opExec {
		r, err := c.q.Exec(ctx, c.query, c.args...)
		if err != nil {
			return nil, err
		}
		return r, nil
	}
	res, err := c.q.Query(ctx, c.query, c.args...)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// prepare checks and converts one statement. q is the pool or a transaction;
// tx is nil for the pool. first is the argument index of the SQL text.
func (m *dbModule) prepare(L *lua.LState, q idb.Querier, tx *txState, name string, first int, kind dbOp) *dbCall {
	m.requireRequest(L, name)
	switch {
	case tx == nil && m.inTx:
		// A pool statement here would run on another connection: it would not
		// see the transaction's writes and could wait on its locks.
		L.RaiseError("%s: inside db.transaction use the tx object", name)
	case tx != nil && tx.done:
		L.RaiseError("%s: the transaction is finished", name)
	case tx != nil && tx.failed:
		L.RaiseError("%s: a statement in this transaction already failed", name)
	}

	query := L.CheckString(first)
	if strings.TrimSpace(query) == "" {
		L.ArgError(first, "query is empty")
	}
	if len(query) > maxQueryBytes {
		L.ArgError(first, fmt.Sprintf("query is longer than %d bytes", maxQueryBytes))
	}
	args := m.args(L, first+1)
	return &dbCall{name: name, kind: kind, query: query, args: args, q: q, tx: tx}
}

// finish turns the outcome of run into Lua values, or raises the sanitized
// database error. It must run on the state's own goroutine.
func (m *dbModule) finish(L *lua.LState, c *dbCall, out any, err error) int {
	if err != nil {
		m.fail(L, c.name, err, c.tx)
	}
	if c.kind == opExec {
		r, _ := out.(idb.ExecResult)
		t := L.CreateTable(0, 2)
		t.RawSetString("rows_affected", lua.LNumber(r.RowsAffected))
		t.RawSetString("last_insert_id", lua.LNumber(r.LastInsertID))
		L.Push(t)
		return 1
	}
	res, _ := out.(*idb.Result)
	if res == nil {
		res = &idb.Result{}
	}
	rows, cols := m.rows(L, c.name, res)
	if c.kind == opOne {
		if rows.Len() == 0 {
			L.Push(lua.LNil)
		} else {
			L.Push(rows.RawGetInt(1))
		}
		return 1
	}
	L.Push(rows)
	L.Push(cols)
	return 2
}

// op runs one statement and waits for it: prepare, run, finish.
func (m *dbModule) op(L *lua.LState, q idb.Querier, tx *txState, name string, first int, kind dbOp) int {
	c := m.prepare(L, q, tx, name, first, kind)
	out, err := c.run(L.Context())
	return m.finish(L, c, out, err)
}

// async starts a pool statement on its own goroutine and returns a future.
// Arguments are checked and copied before it starts, so changing a table
// afterwards cannot change what runs.
func (m *dbModule) async(L *lua.LState, name string, kind dbOp) int {
	m.requireRequest(L, name)
	if m.inTx {
		L.RaiseError("%s: not available inside db.transaction (a transaction's statements run in order on one connection)", name)
	}
	c := m.prepare(L, m.database, nil, name, 1, kind)
	L.Push(m.futures.start(L, name, c.run, func(L *lua.LState, out any, err error) int {
		return m.finish(L, c, out, err)
	}))
	return 1
}

// transaction implements db.transaction(fn).
func (m *dbModule) transaction(L *lua.LState) int {
	m.requireRequest(L, "db.transaction")
	if m.inTx {
		L.RaiseError("db.transaction: transactions cannot be nested")
	}
	fn := L.CheckFunction(1)

	tx, err := m.database.Begin(L.Context())
	if err != nil {
		m.fail(L, "db.transaction", err, nil)
	}
	st := &txState{}
	m.inTx = true
	committed := false
	// Runs on every exit, including when fn raises (a Lua error is a Go panic
	// that passes through here), so a transaction can never be left open.
	defer func() {
		m.inTx = false
		st.done = true
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// Not protected: an error from fn keeps its original value and Lua stack
	// as it unwinds, and the deferred rollback above undoes the work.
	L.CallByParam(lua.P{Fn: fn, NRet: 1, Protect: false}, m.txTable(L, tx, st))
	ret := L.Get(-1)
	L.Pop(1)

	if st.failed {
		// The script caught a failed statement and carried on. The server may
		// already have rolled back (deadlock) or not; either way, committing
		// the rest would be a half-applied change.
		L.RaiseError("db.transaction: a statement failed and the error was caught; the transaction was rolled back")
	}
	if err := tx.Commit(); err != nil {
		m.fail(L, "db.transaction", err, nil)
	}
	committed = true
	L.Push(ret)
	return 1
}

// txTable builds the tx object handed to the transaction function. Both
// tx.query(sql) and tx:query(sql) work.
func (m *dbModule) txTable(L *lua.LState, tx idb.Tx, st *txState) *lua.LTable {
	t := L.CreateTable(0, 3)
	for name, kind := range map[string]dbOp{"query": opQuery, "one": opOne, "exec": opExec} {
		name, kind := name, kind
		t.RawSetString(name, L.NewFunction(func(L *lua.LState) int {
			first := 1
			if _, isSelf := L.Get(1).(*lua.LTable); isSelf {
				first = 2
			}
			return m.op(L, tx, st, "tx."+name, first, kind)
		}))
	}
	return t
}

// fail logs the driver's error and raises a sanitized error table.
func (m *dbModule) fail(L *lua.LState, name string, err error, tx *txState) {
	if tx != nil {
		tx.failed = true
	}
	kind, code := idb.Classify(err)
	m.log.Warn("database error", "op", name, "kind", kind, "code", code, "error", err.Error())
	msg, ok := dbErrorMessages[kind]
	if !ok {
		msg = dbErrorMessages[idb.KindError]
	}
	t := L.CreateTable(0, 3)
	t.RawSetString("kind", lua.LString(kind))
	if code != 0 {
		t.RawSetString("code", lua.LNumber(code))
	}
	t.RawSetString("message", lua.LString(msg))
	L.SetMetatable(t, m.errMeta)
	L.Error(t, 0)
}

// args reads the optional list of statement arguments at index n.
func (m *dbModule) args(L *lua.LState, n int) []any {
	v := L.Get(n)
	if v == lua.LNil {
		return nil
	}
	t, ok := v.(*lua.LTable)
	if !ok {
		L.ArgError(n, "arguments must be a list (a table)")
	}
	count, top := 0, 0
	t.ForEach(func(k, _ lua.LValue) {
		num, isNum := k.(lua.LNumber)
		f := float64(num)
		if !isNum || f < 1 || f != math.Trunc(f) {
			L.RaiseError("db: arguments must be a list without holes (use db.null for NULL)")
		}
		count++
		if count > maxQueryArgs || f > maxQueryArgs {
			L.RaiseError("db: too many arguments (at most %d)", maxQueryArgs)
		}
		if int(f) > top {
			top = int(f)
		}
	})
	if count != top {
		L.RaiseError("db: arguments must be a list without holes (use db.null for NULL)")
	}
	out := make([]any, top)
	for i := 1; i <= top; i++ {
		out[i-1] = m.arg(L, t.RawGetInt(i), i)
	}
	return out
}

// arg converts one Lua value to something a driver accepts.
func (m *dbModule) arg(L *lua.LState, v lua.LValue, i int) any {
	switch x := v.(type) {
	case lua.LBool:
		return bool(x)
	case lua.LString:
		return string(x)
	case lua.LNumber:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			L.RaiseError("db: argument %d: NaN and Inf are not SQL values", i)
		}
		// Whole numbers go as integers so they compare and index as integers.
		if f == math.Trunc(f) && f >= -9.223372036854775808e18 && f < 9.223372036854775808e18 {
			return int64(f)
		}
		return f
	case *lua.LUserData:
		if x == m.null {
			return nil
		}
	}
	L.RaiseError("db: argument %d: unsupported type %s (use a string, number, boolean or db.null)", i, v.Type())
	return nil
}

// rows converts a result into a list of row tables plus a list of column
// names. A NULL is an absent key.
func (m *dbModule) rows(L *lua.LState, name string, res *idb.Result) (*lua.LTable, *lua.LTable) {
	cols := L.CreateTable(len(res.Columns), 0)
	seen := make(map[string]bool, len(res.Columns))
	for _, c := range res.Columns {
		if seen[c] {
			L.RaiseError("%s: the query returns two columns named %q; give one an alias", name, c)
		}
		seen[c] = true
		cols.Append(lua.LString(c))
	}
	out := L.CreateTable(len(res.Rows), 0)
	for _, r := range res.Rows {
		row := L.CreateTable(0, len(r))
		for i, v := range r {
			if lv := dbValue(v); lv != lua.LNil {
				row.RawSetString(res.Columns[i], lv)
			}
		}
		out.Append(row)
	}
	return out, cols
}

// dbValue converts what a driver returned into a Lua value. Integers that a
// float64 cannot hold exactly become strings rather than silently losing
// digits; DECIMAL arrives from the driver as text and stays text.
func dbValue(v any) lua.LValue {
	switch x := v.(type) {
	case nil:
		return lua.LNil
	case int64:
		if x > maxExactInt || x < -maxExactInt {
			return lua.LString(strconv.FormatInt(x, 10))
		}
		return lua.LNumber(x)
	case int:
		return dbValue(int64(x))
	case uint64:
		if x > maxExactInt {
			return lua.LString(strconv.FormatUint(x, 10))
		}
		return lua.LNumber(x)
	case float32:
		return lua.LNumber(x)
	case float64:
		return lua.LNumber(x)
	case bool:
		return lua.LBool(x)
	case string:
		return lua.LString(x)
	case []byte:
		return lua.LString(string(x))
	case time.Time:
		// A timestamp in the same form the time module uses.
		return lua.LNumber(float64(x.Unix()) + float64(x.Nanosecond())/1e9)
	default:
		return lua.LString(fmt.Sprint(x))
	}
}
