package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/go-sql-driver/mysql"

	"git.initstack.org/initstack/Hoosier/internal/config"
	idb "git.initstack.org/initstack/Hoosier/internal/db"
)

const defaultDialTimeout = 5 * time.Second

// hardenDSN parses a MySQL/MariaDB connection string and forces the settings
// Hoosier depends on, whatever the operator wrote:
//
//   - parseTime and UTC: DATETIME values arrive as instants, which the Lua db
//     module turns into timestamps for the time module;
//   - no multi-statements: a stacked "; DROP ..." cannot run even if an
//     application manages to put one in a query;
//   - no client-side interpolation: arguments are sent to the server as
//     parameters of a prepared statement and never become part of the SQL text;
//   - no LOAD DATA LOCAL INFILE.
//
// Errors never repeat the DSN, which contains a password.
func hardenDSN(dsn string) (string, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return "", errors.New("the connection string is not a valid MySQL/MariaDB DSN (expected user:password@tcp(host:3306)/dbname)")
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.MultiStatements = false
	cfg.InterpolateParams = false
	cfg.AllowAllFiles = false
	if cfg.Timeout == 0 {
		cfg.Timeout = defaultDialTimeout
	}
	return cfg.FormatDSN(), nil
}

// mysqlClassify maps MySQL and MariaDB error numbers to the kinds the Lua db
// module reports. Any other server error is kind "error" but keeps its number,
// which is safe to show a script and useful to debug with.
func mysqlClassify(err error) (string, int) {
	var me *mysql.MySQLError
	if !errors.As(err, &me) {
		return "", 0
	}
	code := int(me.Number)
	switch me.Number {
	case 1062, 1586: // ER_DUP_ENTRY, ER_DUP_ENTRY_WITH_KEY_NAME
		return idb.KindDuplicateKey, code
	case 1213: // ER_LOCK_DEADLOCK
		return idb.KindDeadlock, code
	case 1205: // ER_LOCK_WAIT_TIMEOUT
		return idb.KindLockTimeout, code
	case 1451, 1452: // ER_ROW_IS_REFERENCED_2, ER_NO_REFERENCED_ROW_2
		return idb.KindForeignKey, code
	case 1969, 3024: // MariaDB max_statement_time, MySQL max_execution_time
		return idb.KindTimeout, code
	}
	return idb.KindError, code
}

// loadAppNames reads each application's hoosier.toml just far enough to
// learn its name, so the databases file can be checked before connecting.
func loadAppNames(dirs []string) ([]string, error) {
	names := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return nil, fmt.Errorf("bad application path %q: %w", dir, err)
		}
		c, err := config.LoadApp(abs)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", abs, err)
		}
		names = append(names, c.Name)
	}
	return names, nil
}

// openDatabases reads the databases file, checks it against the loaded
// applications' names, and opens one pool per entry (shared by every
// application granted that database). The returned function closes them.
// Nothing here ever logs or returns a connection string.
func openDatabases(logger *slog.Logger, file string, appNames []string) (*config.Databases, map[string]*idb.DB, func(), error) {
	dbs, err := config.LoadDatabases(file)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := dbs.Validate(appNames); err != nil {
		return nil, nil, nil, err
	}
	idb.SetClassifier(mysqlClassify)

	pools := map[string]*idb.DB{}
	closeAll := func() {
		for _, p := range pools {
			_ = p.Close()
		}
	}
	for _, e := range dbs.Entries() {
		dsn := os.Getenv(e.DSNEnv)
		if dsn == "" {
			closeAll()
			return nil, nil, nil, fmt.Errorf("database %q: environment variable %s is not set", e.Name, e.DSNEnv)
		}
		hardened, err := hardenDSN(dsn)
		if err != nil {
			closeAll()
			return nil, nil, nil, fmt.Errorf("database %q: %w", e.Name, err)
		}
		pool, err := idb.Open(idb.Config{
			Driver:          "mysql",
			DSN:             hardened,
			MaxOpen:         e.MaxOpen,
			MaxIdle:         e.MaxIdle,
			ConnMaxLifetime: e.ConnMaxLifetime,
			QueryTimeout:    e.QueryTimeout,
			MaxRows:         e.MaxRows,
		})
		if err != nil {
			closeAll()
			return nil, nil, nil, fmt.Errorf("database %q: %w", e.Name, err)
		}
		pools[e.Name] = pool
		logger.Info("database connected", "database", e.Name, "apps", e.Apps)
	}
	return dbs, pools, closeAll, nil
}
