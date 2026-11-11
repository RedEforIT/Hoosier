package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	idb "git.initstack.org/initstack/Hoosier/internal/db"
	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/luavm"
)

func TestHardenDSNForcesTheSettingsHoosierDependsOn(t *testing.T) {
	got, err := hardenDSN("user:pw@tcp(127.0.0.1:3306)/app?multiStatements=true&interpolateParams=true&allowAllFiles=true&parseTime=false&loc=Local")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := mysql.ParseDSN(got)
	if err != nil {
		t.Fatalf("hardened DSN does not parse: %v", err)
	}
	if !cfg.ParseTime {
		t.Error("parseTime must be on")
	}
	if cfg.Loc != time.UTC {
		t.Errorf("loc = %v, want UTC", cfg.Loc)
	}
	if cfg.MultiStatements {
		t.Error("multiStatements must be off")
	}
	if cfg.InterpolateParams {
		t.Error("interpolateParams must be off: arguments must reach the server as parameters")
	}
	if cfg.AllowAllFiles {
		t.Error("allowAllFiles must be off")
	}
	if cfg.User != "user" || cfg.Passwd != "pw" || cfg.DBName != "app" || cfg.Addr != "127.0.0.1:3306" {
		t.Errorf("credentials or address changed: %+v", cfg)
	}
	if cfg.Timeout != defaultDialTimeout {
		t.Errorf("dial timeout = %v, want the default %v", cfg.Timeout, defaultDialTimeout)
	}
}

func TestHardenDSNKeepsAnExplicitDialTimeout(t *testing.T) {
	got, err := hardenDSN("u:p@tcp(h:3306)/d?timeout=2s")
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := mysql.ParseDSN(got)
	if cfg.Timeout != 2*time.Second {
		t.Errorf("dial timeout = %v, want 2s", cfg.Timeout)
	}
}

func TestHardenDSNErrorNeverRepeatsThePassword(t *testing.T) {
	for _, bad := range []string{"user:hunter2@nonsense", "user:hunter2@tcp(h)/db?timeout=notaduration"} {
		_, err := hardenDSN(bad)
		if err == nil {
			t.Fatalf("expected an error for %q", bad)
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("error repeats the password: %q", err)
		}
	}
}

func TestMySQLClassify(t *testing.T) {
	cases := []struct {
		number uint16
		kind   string
	}{
		{1062, idb.KindDuplicateKey},
		{1586, idb.KindDuplicateKey},
		{1213, idb.KindDeadlock},
		{1205, idb.KindLockTimeout},
		{1451, idb.KindForeignKey},
		{1452, idb.KindForeignKey},
		{1969, idb.KindTimeout},
		{3024, idb.KindTimeout},
		{1146, idb.KindError}, // table does not exist: kind error, code kept
	}
	for _, c := range cases {
		err := fmt.Errorf("query: %w", &mysql.MySQLError{Number: c.number, Message: "secret SQL text"})
		kind, code := mysqlClassify(err)
		if kind != c.kind || code != int(c.number) {
			t.Errorf("error %d: got (%q, %d), want (%q, %d)", c.number, kind, code, c.kind, c.number)
		}
	}
	if kind, code := mysqlClassify(errors.New("not a server error")); kind != "" || code != 0 {
		t.Errorf("a non-MySQL error must be left to the generic classifier, got (%q, %d)", kind, code)
	}
}

func TestClassifierEndToEnd(t *testing.T) {
	idb.SetClassifier(mysqlClassify)
	t.Cleanup(func() { idb.SetClassifier(nil) })
	kind, code := idb.Classify(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry"})
	if kind != idb.KindDuplicateKey || code != 1062 {
		t.Errorf("got (%q, %d)", kind, code)
	}
	// Context errors keep their own kinds even with a driver classifier installed.
	if kind, _ := idb.Classify(context.DeadlineExceeded); kind != idb.KindTimeout {
		t.Errorf("deadline kind = %q", kind)
	}
}

// Startup must fail, not silently run an application without its database.
func TestServeRejectsBadDatabaseSetups(t *testing.T) {
	app := writeApp(t, "name = \"forum\"\n")
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	grant := "[[database]]\nname = \"main\"\ndsn_env = \"HOOSIER_TEST_UNSET_DSN\"\napps = [\"forum\"]\n"

	t.Setenv("HOOSIER_TEST_UNSET_DSN", "")
	t.Setenv("HOOSIER_TEST_BAD_DSN", "user:hunter2@nonsense")
	t.Setenv("HOOSIER_TEST_DEAD_DSN", "root:pw@tcp(127.0.0.1:1)/app") // nothing listens on port 1

	tests := []struct {
		name string
		file string
	}{
		{"missing file", filepath.Join(dir, "nope.toml")},
		{"not TOML", write("garbage.toml", "this is [ not toml")},
		{"unknown key", write("badkey.toml", "surprise = 1\n")},
		{"names an application that is not loaded", write("ghost.toml", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"ghost\"]\n")},
		{"environment variable is not set", write("unset.toml", grant)},
		{"connection string is not a DSN", write("baddsn.toml", "[[database]]\nname = \"main\"\ndsn_env = \"HOOSIER_TEST_BAD_DSN\"\napps = [\"forum\"]\n")},
		{"server is unreachable", write("dead.toml", "[[database]]\nname = \"main\"\ndsn_env = \"HOOSIER_TEST_DEAD_DSN\"\napps = [\"forum\"]\n")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{"serve", "-app", app, "-databases", tt.file}
			if got := run(args); got != 1 {
				t.Errorf("run(%v) = %d, want 1", args, got)
			}
		})
	}
}

// Needs a real server. Set HOOSIER_TEST_DSN to a MariaDB or MySQL DSN whose
// user may create and drop tables, for example:
//
//	HOOSIER_TEST_DSN='root:secret@tcp(127.0.0.1:3306)/test' go test ./cmd/hoosier -run Live
//
// It makes one table with a unique name and drops it afterwards.
func TestLiveMariaDB(t *testing.T) {
	raw := os.Getenv("HOOSIER_TEST_DSN")
	if raw == "" {
		t.Skip("HOOSIER_TEST_DSN is not set; skipping the real-server test")
	}
	dsn, err := hardenDSN(raw)
	if err != nil {
		t.Fatal(err)
	}
	idb.SetClassifier(mysqlClassify)
	t.Cleanup(func() { idb.SetClassifier(nil) })

	pool, err := idb.Open(idb.Config{Driver: "mysql", DSN: dsn})
	if err != nil {
		t.Fatalf("cannot connect: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })

	table := fmt.Sprintf("hoosier_t_%d", time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, "CREATE TABLE "+table+` (
		id INT AUTO_INCREMENT PRIMARY KEY,
		name VARCHAR(50) NOT NULL UNIQUE,
		n BIGINT NULL,
		price DECIMAL(10,2) NULL,
		created DATETIME NULL,
		note TEXT NULL
	) ENGINE=InnoDB`); err != nil {
		t.Fatalf("cannot create the test table: %v", err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(c, "DROP TABLE IF EXISTS "+table)
	})

	L := luavm.New(t.TempDir())
	reg := luaapi.Install(L, luaapi.Deps{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:     pool,
	})
	reg.Seal()
	L.SetContext(ctx)
	t.Cleanup(L.Close)

	script := fmt.Sprintf(`
		local T = %q
		local function count() return db.one("SELECT COUNT(*) AS c FROM " .. T).c end

		-- insert with arguments of every kind; DECIMAL goes in as text
		local r = db.exec("INSERT INTO " .. T .. " (name, n, price, created) VALUES (?, ?, ?, ?)",
			{"ann", 2^60, "12.50", "2023-11-14 22:13:20"})
		assert(r.rows_affected == 1 and r.last_insert_id >= 1, "exec result")

		-- types read back
		local row = db.one("SELECT * FROM " .. T .. " WHERE name = ?", {"ann"})
		assert(row.name == "ann")
		assert(row.n == "1152921504606846976", "BIGINT beyond 2^53 is a string, got " .. tostring(row.n))
		assert(row.price == "12.50", "DECIMAL stays text, got " .. tostring(row.price))
		assert(row.created == 1700000000, "DATETIME is a timestamp, got " .. tostring(row.created))
		assert(row.note == nil, "NULL is an absent key")

		-- the duplicate key error is classified and sanitized
		local ok, e = pcall(db.exec, "INSERT INTO " .. T .. " (name) VALUES (?)", {"ann"})
		assert(not ok and e.kind == "duplicate_key" and e.code == 1062, "duplicate key: " .. tostring(e))
		assert(e.message == "duplicate key")

		-- hostile text stays data
		local evil = "x'; DROP TABLE t; --"
		db.exec("INSERT INTO " .. T .. " (name) VALUES (?)", {evil})
		assert(db.one("SELECT name FROM " .. T .. " WHERE name = ?", {evil}).name == evil)

		-- stacked statements are refused by the server
		local ok2 = pcall(db.query, "SELECT 1; SELECT 2")
		assert(not ok2, "multi statements must be disabled")

		-- NULL round trip
		db.exec("UPDATE " .. T .. " SET note = ? WHERE name = ?", {"hello", "ann"})
		assert(db.one("SELECT note FROM " .. T .. " WHERE name = ?", {"ann"}).note == "hello")
		db.exec("UPDATE " .. T .. " SET note = ? WHERE name = ?", {db.null, "ann"})
		assert(db.one("SELECT note FROM " .. T .. " WHERE name = ?", {"ann"}).note == nil)

		-- a transaction that raises leaves nothing behind
		local before = count()
		local ok3 = pcall(db.transaction, function(tx)
			tx.exec("INSERT INTO " .. T .. " (name) VALUES (?)", {"tmp"})
			error("abort")
		end)
		assert(not ok3 and count() == before, "rollback")

		-- a transaction that returns commits
		local got = db.transaction(function(tx)
			tx.exec("INSERT INTO " .. T .. " (name) VALUES (?)", {"kept"})
			return tx.one("SELECT name FROM " .. T .. " WHERE name = ?", {"kept"}).name
		end)
		assert(got == "kept" and count() == before + 1, "commit")

		-- many rows, with column names
		local rows, cols = db.query("SELECT id, name FROM " .. T .. " ORDER BY id")
		assert(#rows == count() and cols[1] == "id" and cols[2] == "name")
	`, table)
	if err := L.DoString(script); err != nil {
		t.Fatalf("live script failed: %v", err)
	}
}
