// Package db is the database layer behind the Lua db module.
//
// It uses only database/sql; the driver (go-sql-driver/mysql for MariaDB and
// MySQL) is imported by cmd/hoosier, so this package and its tests need no
// database. One DB holds one connection pool and is shared by every Lua state
// of an application, so the pool size is independent of the number of states.
//
// Results are materialized and capped (Config.MaxRows) before they are handed
// to Lua, so a careless query cannot exhaust memory, and a connection is never
// held while Lua code runs. Every call takes a context; the request's deadline
// reaches the driver, which cancels the statement.
//
// Only parameterized SQL is supported: values travel as arguments, never as
// part of the query text.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"
)

// Defaults for zero Config values.
const (
	DefaultQueryTimeout    = 5 * time.Second
	DefaultMaxRows         = 10000
	DefaultConnMaxLifetime = 5 * time.Minute
	pingTimeout            = 5 * time.Second
)

// ErrTooManyRows is returned when a query produces more than Config.MaxRows rows.
var ErrTooManyRows = errors.New("db: result has too many rows")

// Config configures a DB. Zero values get defaults.
type Config struct {
	Driver          string        // database/sql driver name, e.g. "mysql"
	DSN             string        // connection string; never logged
	MaxOpen         int           // max connections (default max(10, 2*GOMAXPROCS))
	MaxIdle         int           // max idle connections (default MaxOpen)
	ConnMaxLifetime time.Duration // recycle connections after this long (default 5m)
	QueryTimeout    time.Duration // per statement, within the request's deadline (default 5s)
	MaxRows         int           // rows a single query may return (default 10000)
}

func (c *Config) applyDefaults() {
	if c.MaxOpen <= 0 {
		c.MaxOpen = max(10, 2*runtime.GOMAXPROCS(0))
	}
	if c.MaxIdle <= 0 || c.MaxIdle > c.MaxOpen {
		c.MaxIdle = c.MaxOpen
	}
	if c.ConnMaxLifetime <= 0 {
		c.ConnMaxLifetime = DefaultConnMaxLifetime
	}
	if c.QueryTimeout <= 0 {
		c.QueryTimeout = DefaultQueryTimeout
	}
	if c.MaxRows <= 0 {
		c.MaxRows = DefaultMaxRows
	}
}

// Result is a fully read query result. Values are what the driver returned:
// nil, int64, uint64, float32, float64, bool, string, []byte or time.Time.
type Result struct {
	Columns []string
	Rows    [][]any
}

// ExecResult is the outcome of a statement that returns no rows.
type ExecResult struct {
	RowsAffected int64
	LastInsertID int64
}

// Querier runs statements. Both a DB and a transaction are Queriers.
type Querier interface {
	Query(ctx context.Context, query string, args ...any) (*Result, error)
	Exec(ctx context.Context, query string, args ...any) (ExecResult, error)
}

// Tx is an open transaction. Rollback after Commit is harmless.
type Tx interface {
	Querier
	Commit() error
	Rollback() error
}

// Database is what the Lua module needs; *DB implements it.
type Database interface {
	Querier
	Begin(ctx context.Context) (Tx, error)
}

// DB is a pooled database connection.
type DB struct {
	sql *sql.DB
	cfg Config
}

// Open connects using cfg and checks that the server answers. The check
// makes a wrong DSN or a stopped server a start-up error, not a surprise on the
// first request.
func Open(cfg Config) (*DB, error) {
	if cfg.Driver == "" {
		return nil, errors.New("db: driver is required")
	}
	if cfg.DSN == "" {
		return nil, errors.New("db: connection string is empty")
	}
	s, err := sql.Open(cfg.Driver, cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("db: %w", err)
	}
	d := New(s, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()
	if err := s.PingContext(ctx); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("db: cannot reach the database: %w", err)
	}
	return d, nil
}

// New wraps an existing pool. It applies cfg's pool settings to it.
func New(s *sql.DB, cfg Config) *DB {
	cfg.applyDefaults()
	s.SetMaxOpenConns(cfg.MaxOpen)
	s.SetMaxIdleConns(cfg.MaxIdle)
	s.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	return &DB{sql: s, cfg: cfg}
}

// Close closes the pool.
func (d *DB) Close() error { return d.sql.Close() }

// Query runs a statement that returns rows.
func (d *DB) Query(ctx context.Context, query string, args ...any) (*Result, error) {
	return runQuery(ctx, d.sql, d.cfg, query, args)
}

// Exec runs a statement that returns no rows.
func (d *DB) Exec(ctx context.Context, query string, args ...any) (ExecResult, error) {
	return runExec(ctx, d.sql, d.cfg, query, args)
}

// Begin starts a transaction. The transaction ends (rolled back) if ctx ends
// first, so pass the request's context.
func (d *DB) Begin(ctx context.Context) (Tx, error) {
	t, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	return &sqlTx{tx: t, cfg: d.cfg}, nil
}

type sqlTx struct {
	tx  *sql.Tx
	cfg Config
}

func (t *sqlTx) Query(ctx context.Context, query string, args ...any) (*Result, error) {
	return runQuery(ctx, t.tx, t.cfg, query, args)
}

func (t *sqlTx) Exec(ctx context.Context, query string, args ...any) (ExecResult, error) {
	return runExec(ctx, t.tx, t.cfg, query, args)
}

func (t *sqlTx) Commit() error   { return t.tx.Commit() }
func (t *sqlTx) Rollback() error { return t.tx.Rollback() }

// runner is the part of *sql.DB and *sql.Tx used here.
type runner interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func runQuery(ctx context.Context, r runner, cfg Config, query string, args []any) (*Result, error) {
	ctx, cancel := context.WithTimeout(ctx, cfg.QueryTimeout)
	defer cancel()
	rows, err := r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close() // runs before cancel
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	res := &Result{Columns: cols}
	for rows.Next() {
		if len(res.Rows) >= cfg.MaxRows {
			return nil, ErrTooManyRows
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		res.Rows = append(res.Rows, vals)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return res, nil
}

func runExec(ctx context.Context, r runner, cfg Config, query string, args []any) (ExecResult, error) {
	ctx, cancel := context.WithTimeout(ctx, cfg.QueryTimeout)
	defer cancel()
	res, err := r.ExecContext(ctx, query, args...)
	if err != nil {
		return ExecResult{}, err
	}
	var out ExecResult
	// Not every driver supports both; a failure leaves the field at zero.
	if n, err := res.RowsAffected(); err == nil {
		out.RowsAffected = n
	}
	if id, err := res.LastInsertId(); err == nil {
		out.LastInsertID = id
	}
	return out, nil
}

// Error kinds reported to Lua (the kind field of a db error).
const (
	KindError        = "error"
	KindTimeout      = "timeout"
	KindCanceled     = "canceled"
	KindTooManyRows  = "too_many_rows"
	KindDuplicateKey = "duplicate_key"
	KindDeadlock     = "deadlock"
	KindLockTimeout  = "lock_timeout"
	KindForeignKey   = "foreign_key"
)

var (
	classifierMu sync.RWMutex
	classifier   func(error) (string, int)
)

// SetClassifier installs a driver-specific error classifier: it returns a
// kind (one of the Kind constants) and the driver's own error code, or "" when
// it does not recognise the error. Pass nil to remove it.
func SetClassifier(f func(error) (kind string, code int)) {
	classifierMu.Lock()
	classifier = f
	classifierMu.Unlock()
}

// Classify says what kind of failure err is and, when the driver can tell,
// its numeric code. It never returns an empty kind.
func Classify(err error) (kind string, code int) {
	switch {
	case errors.Is(err, ErrTooManyRows):
		return KindTooManyRows, 0
	case errors.Is(err, context.DeadlineExceeded):
		return KindTimeout, 0
	case errors.Is(err, context.Canceled):
		return KindCanceled, 0
	}
	classifierMu.RLock()
	f := classifier
	classifierMu.RUnlock()
	if f != nil {
		if k, c := f(err); k != "" {
			return k, c
		}
	}
	return KindError, 0
}
