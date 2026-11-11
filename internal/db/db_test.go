package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A minimal database/sql driver, so these tests need no database server.

type fakeResp struct {
	cols     []string
	rows     [][]driver.Value
	affected int64
	lastID   int64
	err      error
}

type fakeState struct {
	mu        sync.Mutex
	queries   []string
	args      [][]driver.NamedValue
	commits   int
	rollbacks int
	handler   func(ctx context.Context, query string, args []driver.NamedValue) fakeResp
}

func (s *fakeState) run(ctx context.Context, q string, args []driver.NamedValue) fakeResp {
	s.mu.Lock()
	s.queries = append(s.queries, q)
	s.args = append(s.args, args)
	h := s.handler
	s.mu.Unlock()
	if h == nil {
		return fakeResp{}
	}
	return h(ctx, q, args)
}

type fakeDriver struct{ st *fakeState }

func (d fakeDriver) Open(string) (driver.Conn, error) { return &fakeConn{st: d.st}, nil }

type fakeConn struct{ st *fakeState }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("fake: prepare is not supported")
}
func (c *fakeConn) Close() error              { return nil }
func (c *fakeConn) Begin() (driver.Tx, error) { return &fakeTx{c.st}, nil }
func (c *fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &fakeTx{c.st}, nil
}

func (c *fakeConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	r := c.st.run(ctx, q, args)
	if r.err != nil {
		return nil, r.err
	}
	return &fakeRows{cols: r.cols, rows: r.rows}, nil
}

func (c *fakeConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	r := c.st.run(ctx, q, args)
	if r.err != nil {
		return nil, r.err
	}
	return fakeResult{id: r.lastID, n: r.affected}, nil
}

type fakeTx struct{ st *fakeState }

func (t *fakeTx) Commit() error {
	t.st.mu.Lock()
	t.st.commits++
	t.st.mu.Unlock()
	return nil
}

func (t *fakeTx) Rollback() error {
	t.st.mu.Lock()
	t.st.rollbacks++
	t.st.mu.Unlock()
	return nil
}

type fakeRows struct {
	cols []string
	rows [][]driver.Value
	i    int
}

func (r *fakeRows) Columns() []string { return r.cols }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.i >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.i])
	r.i++
	return nil
}

type fakeResult struct{ id, n int64 }

func (r fakeResult) LastInsertId() (int64, error) { return r.id, nil }
func (r fakeResult) RowsAffected() (int64, error) { return r.n, nil }

var driverSeq atomic.Int64

func newFakeDB(t *testing.T, cfg Config, h func(context.Context, string, []driver.NamedValue) fakeResp) (*DB, *fakeState) {
	t.Helper()
	st := &fakeState{handler: h}
	name := fmt.Sprintf("fake%d", driverSeq.Add(1))
	sql.Register(name, fakeDriver{st})
	cfg.Driver, cfg.DSN = name, "unused"
	d, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, st
}

func TestOpenValidates(t *testing.T) {
	if _, err := Open(Config{DSN: "x"}); err == nil {
		t.Error("Open without a driver succeeded")
	}
	if _, err := Open(Config{Driver: "fake-none"}); err == nil {
		t.Error("Open without a DSN succeeded")
	}
	if _, err := Open(Config{Driver: "no-such-driver", DSN: "x"}); err == nil {
		t.Error("Open with an unknown driver succeeded")
	}
}

func TestDefaults(t *testing.T) {
	c := Config{}
	c.applyDefaults()
	if c.MaxOpen < 10 || c.MaxIdle != c.MaxOpen {
		t.Errorf("pool defaults: open %d, idle %d", c.MaxOpen, c.MaxIdle)
	}
	if c.QueryTimeout != DefaultQueryTimeout || c.MaxRows != DefaultMaxRows || c.ConnMaxLifetime != DefaultConnMaxLifetime {
		t.Errorf("defaults not applied: %+v", c)
	}
	c = Config{MaxOpen: 4, MaxIdle: 9}
	c.applyDefaults()
	if c.MaxIdle != 4 {
		t.Errorf("idle above open should be capped to open, got %d", c.MaxIdle)
	}
}

func TestQueryMaterializesRows(t *testing.T) {
	d, st := newFakeDB(t, Config{}, func(_ context.Context, q string, _ []driver.NamedValue) fakeResp {
		return fakeResp{
			cols: []string{"id", "name"},
			rows: [][]driver.Value{{int64(1), []byte("ann")}, {int64(2), nil}},
		}
	})
	res, err := d.Query(context.Background(), "SELECT id, name FROM t WHERE x = ? AND y = ?", int64(5), "z")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.Columns, []string{"id", "name"}) {
		t.Errorf("columns = %v", res.Columns)
	}
	want := [][]any{{int64(1), []byte("ann")}, {int64(2), nil}}
	if !reflect.DeepEqual(res.Rows, want) {
		t.Errorf("rows = %#v, want %#v", res.Rows, want)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.args) != 1 || len(st.args[0]) != 2 || st.args[0][0].Value != int64(5) || st.args[0][1].Value != "z" {
		t.Errorf("arguments did not reach the driver: %+v", st.args)
	}
}

func TestExec(t *testing.T) {
	d, _ := newFakeDB(t, Config{}, func(context.Context, string, []driver.NamedValue) fakeResp {
		return fakeResp{affected: 3, lastID: 42}
	})
	res, err := d.Exec(context.Background(), "UPDATE t SET a = ?", int64(1))
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected != 3 || res.LastInsertID != 42 {
		t.Errorf("result = %+v", res)
	}
}

func TestTooManyRows(t *testing.T) {
	d, _ := newFakeDB(t, Config{MaxRows: 2}, func(context.Context, string, []driver.NamedValue) fakeResp {
		return fakeResp{cols: []string{"a"}, rows: [][]driver.Value{{int64(1)}, {int64(2)}, {int64(3)}}}
	})
	_, err := d.Query(context.Background(), "SELECT a FROM t")
	if !errors.Is(err, ErrTooManyRows) {
		t.Fatalf("err = %v, want ErrTooManyRows", err)
	}
	if k, _ := Classify(err); k != KindTooManyRows {
		t.Errorf("kind = %q", k)
	}

	// Exactly MaxRows rows is fine.
	d2, _ := newFakeDB(t, Config{MaxRows: 3}, func(context.Context, string, []driver.NamedValue) fakeResp {
		return fakeResp{cols: []string{"a"}, rows: [][]driver.Value{{int64(1)}, {int64(2)}, {int64(3)}}}
	})
	if _, err := d2.Query(context.Background(), "SELECT a FROM t"); err != nil {
		t.Errorf("MaxRows rows should be allowed: %v", err)
	}
}

func TestQueryTimeout(t *testing.T) {
	d, _ := newFakeDB(t, Config{QueryTimeout: 30 * time.Millisecond}, func(ctx context.Context, _ string, _ []driver.NamedValue) fakeResp {
		<-ctx.Done()
		return fakeResp{err: ctx.Err()}
	})
	start := time.Now()
	_, err := d.Query(context.Background(), "SELECT SLEEP(10)")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want a deadline error", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("the statement was not cancelled by the timeout")
	}
	if k, _ := Classify(err); k != KindTimeout {
		t.Errorf("kind = %q", k)
	}
}

func TestRequestDeadlineReachesDriver(t *testing.T) {
	d, _ := newFakeDB(t, Config{QueryTimeout: time.Minute}, func(ctx context.Context, _ string, _ []driver.NamedValue) fakeResp {
		<-ctx.Done()
		return fakeResp{err: ctx.Err()}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := d.Query(ctx, "SELECT 1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the request's deadline to apply", err)
	}
}

func TestTransactionCommitAndRollback(t *testing.T) {
	d, st := newFakeDB(t, Config{}, nil)
	ctx := context.Background()

	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO t VALUES (?)", int64(1)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	tx2, err := d.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatal(err)
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.commits != 1 || st.rollbacks != 1 {
		t.Errorf("commits %d rollbacks %d, want 1 and 1", st.commits, st.rollbacks)
	}
}

func TestClassify(t *testing.T) {
	if k, c := Classify(errors.New("plain")); k != KindError || c != 0 {
		t.Errorf("plain error: %q %d", k, c)
	}
	if k, _ := Classify(fmt.Errorf("wrapped: %w", context.Canceled)); k != KindCanceled {
		t.Errorf("canceled: %q", k)
	}
	SetClassifier(func(err error) (string, int) {
		if err.Error() == "dup" {
			return KindDuplicateKey, 1062
		}
		return "", 0
	})
	t.Cleanup(func() { SetClassifier(nil) })
	if k, c := Classify(errors.New("dup")); k != KindDuplicateKey || c != 1062 {
		t.Errorf("driver error: %q %d", k, c)
	}
	if k, _ := Classify(errors.New("other")); k != KindError {
		t.Errorf("unrecognised error should fall back to %q, got %q", KindError, k)
	}
	// Built-in kinds win over the classifier.
	if k, _ := Classify(context.DeadlineExceeded); k != KindTimeout {
		t.Errorf("deadline: %q", k)
	}
}
