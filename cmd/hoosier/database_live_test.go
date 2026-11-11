package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	idb "git.initstack.org/initstack/Hoosier/internal/db"
)

// These tests exercise internal/db and the MySQL error classifier against a
// real server. They complement TestLiveMariaDB, which drives the Lua module.
// They are skipped unless HOOSIER_TEST_DSN is set to a MariaDB or MySQL DSN
// whose user may create and drop tables, for example:
//
//	HOOSIER_TEST_DSN='user:secret@tcp(127.0.0.1:3306)/test' go test -race -run 'TestLive' ./cmd/hoosier
//
// Use a scratch database. Every test creates tables with a random name and
// drops them afterwards; nothing else is touched.
const liveDSNEnv = "HOOSIER_TEST_DSN"

// liveOpen opens a pool on the test server with the settings the real
// start-up path forces (hardenDSN) and the real error classifier.
func liveOpen(t *testing.T, tweak func(*idb.Config)) *idb.DB {
	t.Helper()
	raw := os.Getenv(liveDSNEnv)
	if raw == "" {
		t.Skipf("%s is not set; skipping the real-server tests", liveDSNEnv)
	}
	dsn, err := hardenDSN(raw)
	if err != nil {
		t.Fatal(err)
	}
	idb.SetClassifier(mysqlClassify)
	t.Cleanup(func() { idb.SetClassifier(nil) })

	cfg := idb.Config{Driver: "mysql", DSN: dsn, MaxOpen: 8}
	if tweak != nil {
		tweak(&cfg)
	}
	d, err := idb.Open(cfg)
	if err != nil {
		t.Fatalf("cannot connect: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func liveCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// liveTable creates a table with a random name and the given column list,
// and drops it when the test ends. Tables made later are dropped first, so a
// child table can reference a parent made earlier.
func liveTable(t *testing.T, d *idb.DB, columns string) string {
	t.Helper()
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "hoosier_live_" + hex.EncodeToString(b[:])
	if _, err := d.Exec(liveCtx(t), "CREATE TABLE "+name+" ("+columns+") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"); err != nil {
		t.Fatalf("cannot create the test table: %v", err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = d.Exec(c, "DROP TABLE IF EXISTS "+name)
	})
	return name
}

// liveStr renders a driver value the way a test wants to compare it: text
// columns arrive as []byte from a prepared statement.
func liveStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "<nil>"
	case []byte:
		return string(x)
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

func liveCount(t *testing.T, d *idb.DB, table string) string {
	t.Helper()
	res, err := d.Query(liveCtx(t), "SELECT COUNT(*) FROM "+table)
	if err != nil || len(res.Rows) != 1 {
		t.Fatalf("count: rows=%v err=%v", res, err)
	}
	return liveStr(res.Rows[0][0])
}

func TestLiveValuesRoundTrip(t *testing.T) {
	d := liveOpen(t, nil)
	table := liveTable(t, d, `id BIGINT NOT NULL PRIMARY KEY, n INT NOT NULL, price DECIMAL(10,2) NOT NULL,
		name VARCHAR(100) NOT NULL, note TEXT NULL, created DATETIME NOT NULL, flag TINYINT(1) NOT NULL`)
	ctx := liveCtx(t)

	const bigID = int64(1<<53) + 1 // not exact as a float64
	name := "héllo 😀 日本語; O'Brien"
	created := time.Date(2026, 11, 10, 12, 30, 45, 0, time.UTC)
	if _, err := d.Exec(ctx, "INSERT INTO "+table+" (id, n, price, name, note, created, flag) VALUES (?, ?, ?, ?, ?, ?, ?)",
		bigID, -5, "12.34", name, nil, created, 1); err != nil {
		t.Fatalf("insert: %v", err)
	}
	res, err := d.Query(ctx, "SELECT id, n, price, name, note, created, flag FROM "+table+" WHERE id = ?", bigID)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if got := strings.Join(res.Columns, ","); got != "id,n,price,name,note,created,flag" {
		t.Errorf("columns = %q", got)
	}
	if len(res.Rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(res.Rows))
	}
	row := res.Rows[0]
	if row[0] != bigID {
		t.Errorf("BIGINT = %v (%T), want exactly %d", row[0], row[0], bigID)
	}
	if liveStr(row[1]) != "-5" {
		t.Errorf("INT = %v", row[1])
	}
	if liveStr(row[2]) != "12.34" {
		t.Errorf("DECIMAL = %v, want the exact text 12.34", row[2])
	}
	if liveStr(row[3]) != name {
		t.Errorf("text = %q, want %q (utf8mb4 round trip)", liveStr(row[3]), name)
	}
	if row[4] != nil {
		t.Errorf("NULL = %v", row[4])
	}
	if at, ok := row[5].(time.Time); !ok || !at.Equal(created) {
		t.Errorf("DATETIME = %v (%T), want the instant %v", row[5], row[5], created)
	}
	if liveStr(row[6]) != "1" {
		t.Errorf("TINYINT = %v", row[6])
	}
}

func TestLiveExecResults(t *testing.T) {
	d := liveOpen(t, nil)
	table := liveTable(t, d, "id INT NOT NULL AUTO_INCREMENT PRIMARY KEY, v VARCHAR(20) NOT NULL")
	ctx := liveCtx(t)

	r1, err := d.Exec(ctx, "INSERT INTO "+table+" (v) VALUES (?)", "a")
	if err != nil || r1.RowsAffected != 1 || r1.LastInsertID != 1 {
		t.Fatalf("first insert: %+v, %v", r1, err)
	}
	r2, err := d.Exec(ctx, "INSERT INTO "+table+" (v) VALUES (?)", "b")
	if err != nil || r2.LastInsertID != 2 {
		t.Fatalf("second insert: %+v, %v", r2, err)
	}
	up, err := d.Exec(ctx, "UPDATE "+table+" SET v = ? WHERE id > ?", "x", 0)
	if err != nil || up.RowsAffected != 2 {
		t.Fatalf("update: %+v, %v", up, err)
	}
}

func TestLiveErrorKinds(t *testing.T) {
	d := liveOpen(t, nil)
	ctx := liveCtx(t)
	unique := liveTable(t, d, "k VARCHAR(20) NOT NULL PRIMARY KEY")
	parent := liveTable(t, d, "id INT NOT NULL PRIMARY KEY")
	child := liveTable(t, d, fmt.Sprintf("id INT NOT NULL PRIMARY KEY, parent_id INT NOT NULL, FOREIGN KEY (parent_id) REFERENCES %s (id)", parent))

	expect := func(name string, err error, kind string, code int) {
		t.Helper()
		if err == nil {
			t.Errorf("%s: expected an error", name)
			return
		}
		if k, c := idb.Classify(err); k != kind || c != code {
			t.Errorf("%s: classified as (%q, %d), want (%q, %d); error: %v", name, k, c, kind, code, err)
		}
	}

	if _, err := d.Exec(ctx, "INSERT INTO "+unique+" (k) VALUES (?)", "a"); err != nil {
		t.Fatal(err)
	}
	_, err := d.Exec(ctx, "INSERT INTO "+unique+" (k) VALUES (?)", "a")
	expect("duplicate key", err, idb.KindDuplicateKey, 1062)

	_, err = d.Exec(ctx, "INSERT INTO "+child+" (id, parent_id) VALUES (1, 999)")
	expect("missing parent", err, idb.KindForeignKey, 1452)

	if _, err := d.Exec(ctx, "INSERT INTO "+parent+" (id) VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, "INSERT INTO "+child+" (id, parent_id) VALUES (1, 1)"); err != nil {
		t.Fatal(err)
	}
	_, err = d.Exec(ctx, "DELETE FROM "+parent+" WHERE id = 1")
	expect("referenced parent", err, idb.KindForeignKey, 1451)

	_, err = d.Query(ctx, "SELECT * FROM hoosier_live_no_such_table")
	expect("unknown table", err, idb.KindError, 1146)
}

func TestLiveTransactions(t *testing.T) {
	d := liveOpen(t, nil)
	table := liveTable(t, d, "id INT NOT NULL PRIMARY KEY")
	ctx := liveCtx(t)

	tx, err := d.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO "+table+" (id) VALUES (?)", 1); err != nil {
		t.Fatal(err)
	}
	inside, err := tx.Query(ctx, "SELECT COUNT(*) FROM "+table)
	if err != nil || liveStr(inside.Rows[0][0]) != "1" {
		t.Fatalf("a transaction must see its own write: %v, %v", inside, err)
	}
	if got := liveCount(t, d, table); got != "0" {
		t.Errorf("another connection saw an uncommitted row: count = %s", got)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got := liveCount(t, d, table); got != "0" {
		t.Errorf("rollback left %s rows", got)
	}

	tx, err = d.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO "+table+" (id) VALUES (?)", 2); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback() // harmless after Commit
	if got := liveCount(t, d, table); got != "1" {
		t.Errorf("commit: count = %s, want 1", got)
	}
}

func TestLiveTimeouts(t *testing.T) {
	t.Run("statement timeout", func(t *testing.T) {
		d := liveOpen(t, func(c *idb.Config) { c.QueryTimeout = 300 * time.Millisecond })
		start := time.Now()
		_, err := d.Query(liveCtx(t), "SELECT SLEEP(5)")
		if kind, _ := idb.Classify(err); kind != idb.KindTimeout {
			t.Fatalf("kind = %q, want timeout; error: %v", kind, err)
		}
		if took := time.Since(start); took > 3*time.Second {
			t.Errorf("the statement ran for %v; the timeout did not reach the server connection", took)
		}
		// The pool must have discarded the broken connection and still work.
		if _, err := d.Query(liveCtx(t), "SELECT 1"); err != nil {
			t.Errorf("pool unusable after a timeout: %v", err)
		}
	})

	t.Run("request deadline shorter than the statement timeout", func(t *testing.T) {
		d := liveOpen(t, nil) // statement timeout defaults to 5 s
		ctx, cancel := context.WithTimeout(liveCtx(t), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := d.Query(ctx, "SELECT SLEEP(5)")
		if kind, _ := idb.Classify(err); kind != idb.KindTimeout {
			t.Fatalf("kind = %q, want timeout; error: %v", kind, err)
		}
		if took := time.Since(start); took > 3*time.Second {
			t.Errorf("took %v, the request deadline was 200 ms", took)
		}
	})

	t.Run("canceled request", func(t *testing.T) {
		d := liveOpen(t, nil)
		ctx, cancel := context.WithCancel(liveCtx(t))
		time.AfterFunc(200*time.Millisecond, cancel)
		_, err := d.Query(ctx, "SELECT SLEEP(5)")
		if kind, _ := idb.Classify(err); kind != idb.KindCanceled {
			t.Fatalf("kind = %q, want canceled; error: %v", kind, err)
		}
		if _, err := d.Query(liveCtx(t), "SELECT 1"); err != nil {
			t.Errorf("pool unusable after a cancel: %v", err)
		}
	})
}

func TestLiveRowCap(t *testing.T) {
	d := liveOpen(t, func(c *idb.Config) { c.MaxRows = 5 })
	table := liveTable(t, d, "id INT NOT NULL PRIMARY KEY")
	ctx := liveCtx(t)
	for i := 1; i <= 10; i++ {
		if _, err := d.Exec(ctx, "INSERT INTO "+table+" (id) VALUES (?)", i); err != nil {
			t.Fatal(err)
		}
	}
	res, err := d.Query(ctx, "SELECT id FROM "+table+" ORDER BY id LIMIT 5")
	if err != nil || len(res.Rows) != 5 {
		t.Fatalf("exactly MaxRows rows must be allowed: %v, %v", res, err)
	}
	_, err = d.Query(ctx, "SELECT id FROM "+table+" ORDER BY id LIMIT 6")
	if !errors.Is(err, idb.ErrTooManyRows) {
		t.Fatalf("error = %v, want ErrTooManyRows", err)
	}
	if kind, _ := idb.Classify(err); kind != idb.KindTooManyRows {
		t.Errorf("kind = %q", kind)
	}
	// A refused result must not poison the connection.
	if _, err := d.Query(ctx, "SELECT id FROM "+table+" LIMIT 1"); err != nil {
		t.Errorf("pool unusable after the cap: %v", err)
	}
}

func TestLiveStackedStatementsAreRefused(t *testing.T) {
	d := liveOpen(t, nil)
	table := liveTable(t, d, "k VARCHAR(20) NOT NULL PRIMARY KEY")
	ctx := liveCtx(t)

	if _, err := d.Query(ctx, "SELECT 1; SELECT 2"); err == nil {
		t.Error("two SELECTs in one call must be refused")
	}
	_, err := d.Exec(ctx, "INSERT INTO "+table+" (k) VALUES ('a'); INSERT INTO "+table+" (k) VALUES ('b')")
	if err == nil {
		t.Error("two INSERTs in one call must be refused")
	}
	if got := liveCount(t, d, table); got != "0" {
		t.Errorf("a refused stacked statement still wrote %s rows", got)
	}
}

func TestLiveLockWaitTimeout(t *testing.T) {
	d := liveOpen(t, nil)
	table := liveTable(t, d, "id INT NOT NULL PRIMARY KEY, v INT NOT NULL")
	ctx := liveCtx(t)
	if _, err := d.Exec(ctx, "INSERT INTO "+table+" (id, v) VALUES (1, 0)"); err != nil {
		t.Fatal(err)
	}

	tx1, err := d.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx1.Rollback()
	if _, err := tx1.Exec(ctx, "UPDATE "+table+" SET v = 1 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}

	tx2, err := d.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx2.Rollback()
	// Session setting on tx2's own connection, so the test does not wait the
	// server default of 50 s. This pool is closed when the test ends.
	if _, err := tx2.Exec(ctx, "SET SESSION innodb_lock_wait_timeout = 1"); err != nil {
		t.Fatal(err)
	}
	_, err = tx2.Exec(ctx, "UPDATE "+table+" SET v = 2 WHERE id = 1")
	if kind, code := idb.Classify(err); kind != idb.KindLockTimeout || code != 1205 {
		t.Fatalf("classified as (%q, %d), want (lock_timeout, 1205); error: %v", kind, code, err)
	}
}

func TestLiveDeadlock(t *testing.T) {
	d := liveOpen(t, nil)
	table := liveTable(t, d, "id INT NOT NULL PRIMARY KEY, v INT NOT NULL")
	ctx := liveCtx(t)
	for _, id := range []int{1, 2} {
		if _, err := d.Exec(ctx, "INSERT INTO "+table+" (id, v) VALUES (?, 0)", id); err != nil {
			t.Fatal(err)
		}
	}
	update := "UPDATE " + table + " SET v = v + 1 WHERE id = ?"

	tx1, err := d.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx1.Rollback()
	tx2, err := d.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx2.Rollback()

	if _, err := tx1.Exec(ctx, update, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := tx2.Exec(ctx, update, 2); err != nil {
		t.Fatal(err)
	}
	// Opposite order: one of the two is chosen as the victim, whichever
	// statement gets there second, and the other is released.
	errs := make(chan error, 1)
	go func() {
		_, err := tx1.Exec(ctx, update, 2)
		errs <- err
	}()
	time.Sleep(300 * time.Millisecond) // let tx1 start waiting
	_, err2 := tx2.Exec(ctx, update, 1)
	err1 := <-errs

	k1, c1 := idb.Classify(err1)
	k2, c2 := idb.Classify(err2)
	if k1 != idb.KindDeadlock && k2 != idb.KindDeadlock {
		t.Fatalf("neither statement was classified as a deadlock: (%q, %d, %v) and (%q, %d, %v)", k1, c1, err1, k2, c2, err2)
	}
	for _, c := range []int{c1, c2} {
		if c != 0 && c != 1213 {
			t.Errorf("unexpected error code %d", c)
		}
	}
}

func TestLiveConcurrentWritersShareASmallPool(t *testing.T) {
	d := liveOpen(t, func(c *idb.Config) { c.MaxOpen = 4 })
	table := liveTable(t, d, "id INT NOT NULL PRIMARY KEY, g INT NOT NULL")
	ctx := liveCtx(t)

	const goroutines, each = 40, 25 // far more callers than connections
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if _, err := d.Exec(ctx, "INSERT INTO "+table+" (id, g) VALUES (?, ?)", g*each+i, g); err != nil {
					errs <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a writer failed: %v", err)
	}
	if got, want := liveCount(t, d, table), fmt.Sprint(goroutines*each); got != want {
		t.Errorf("rows = %s, want %s", got, want)
	}
}

// The error from a failed connection must not contain the connection string.
func TestLiveWrongPasswordNeverLeaks(t *testing.T) {
	raw := os.Getenv(liveDSNEnv)
	if raw == "" {
		t.Skipf("%s is not set; skipping the real-server tests", liveDSNEnv)
	}
	cfg, err := mysql.ParseDSN(raw)
	if err != nil {
		t.Fatal(err)
	}
	const wrong = "not-the-password-7c1e"
	cfg.Passwd = wrong
	bad, err := hardenDSN(cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	d, err := idb.Open(idb.Config{Driver: "mysql", DSN: bad})
	if err == nil {
		_ = d.Close()
		t.Skip("the server accepted a wrong password (authentication is off); nothing to check")
	}
	if strings.Contains(err.Error(), wrong) || strings.Contains(err.Error(), bad) {
		t.Errorf("the error repeats the connection string or password: %q", err)
	}
}

// The path `serve -databases` takes: a databases file, the DSN from an
// environment variable, one pool per entry, the classifier installed.
func TestLiveOpenDatabases(t *testing.T) {
	raw := os.Getenv(liveDSNEnv)
	if raw == "" {
		t.Skipf("%s is not set; skipping the real-server tests", liveDSNEnv)
	}
	t.Cleanup(func() { idb.SetClassifier(nil) })
	t.Setenv("HOOSIER_TEST_LIVE_POOL_DSN", raw)

	file := filepath.Join(t.TempDir(), "databases.toml")
	body := "[[database]]\nname = \"main\"\ndsn_env = \"HOOSIER_TEST_LIVE_POOL_DSN\"\napps = [\"live\"]\n"
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dbs, pools, closeAll, err := openDatabases(logger, file, []string{"live"})
	if err != nil {
		t.Fatalf("openDatabases: %v", err)
	}
	defer closeAll()
	if dbs == nil || pools["main"] == nil {
		t.Fatalf("missing pool: dbs=%v pools=%v", dbs, pools)
	}
	res, err := pools["main"].Query(liveCtx(t), "SELECT 1")
	if err != nil || len(res.Rows) != 1 || liveStr(res.Rows[0][0]) != "1" {
		t.Fatalf("SELECT 1: %v, %v", res, err)
	}
	if kind, code := idb.Classify(&mysql.MySQLError{Number: 1062}); kind != idb.KindDuplicateKey || code != 1062 {
		t.Errorf("openDatabases did not install the MySQL classifier: (%q, %d)", kind, code)
	}
}
