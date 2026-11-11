package config

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	maxConnLifetime = 24 * time.Hour
	maxRowsCeiling  = 1_000_000
	maxGrantedApps  = 64
)

// envNameRE is what an environment variable name may look like.
var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// Database is one entry of the global databases file: a database, where its
// connection string comes from, and the applications allowed to use it.
//
// The connection string itself is never in the file. DSNEnv names the
// environment variable that holds it, so the secret does not sit next to the
// applications' code or in anything that gets committed.
type Database struct {
	Name   string
	DSNEnv string
	Apps   []string // sorted; each gets the db module bound to this database

	// Pool limits. Zero means "use the default" (see internal/db).
	MaxOpen         int
	MaxIdle         int
	ConnMaxLifetime time.Duration
	QueryTimeout    time.Duration
	MaxRows         int
}

// Databases is the parsed global databases file. The zero value, and a nil
// *Databases, grant nothing.
type Databases struct {
	entries []Database
}

type rawDatabases struct {
	Database []struct {
		Name            string   `toml:"name"`
		DSNEnv          string   `toml:"dsn_env"`
		Apps            []string `toml:"apps"`
		MaxOpen         int      `toml:"max_open"`
		MaxIdle         int      `toml:"max_idle"`
		ConnMaxLifetime string   `toml:"conn_max_lifetime"`
		QueryTimeout    string   `toml:"query_timeout"`
		MaxRows         int      `toml:"max_rows"`
	} `toml:"database"`
}

// LoadDatabases reads the global databases file at file. The file must exist:
// if you do not want any database access, do not pass one.
func LoadDatabases(file string) (*Databases, error) {
	data, err := readLimited(file)
	if err != nil {
		return nil, fmt.Errorf("databases file: %w", err)
	}
	return ParseDatabases(data)
}

// ParseDatabases validates databases TOML. Example:
//
//	[[database]]
//	name = "main"
//	dsn_env = "HOOSIER_DB_MAIN"   # environment variable holding the DSN
//	apps = ["forum", "admin"]       # applications that get the db module
//	max_open = 20                   # optional pool and query limits
//	query_timeout = "5s"
//	max_rows = 10000
//
// An application can be granted at most one database.
func ParseDatabases(data []byte) (*Databases, error) {
	var raw rawDatabases
	if err := decodeStrict(data, &raw); err != nil {
		return nil, fmt.Errorf("databases: %w", err)
	}
	d := &Databases{}
	names := map[string]bool{}
	granted := map[string]string{} // application -> database
	for i, r := range raw.Database {
		where := fmt.Sprintf("databases: database #%d", i+1)
		if !nameRE.MatchString(r.Name) {
			return nil, fmt.Errorf("%s: name %q is not valid (use a-z, 0-9, '_' and '-')", where, r.Name)
		}
		where = fmt.Sprintf("databases: database %q", r.Name)
		if names[r.Name] {
			return nil, fmt.Errorf("%s: name used twice", where)
		}
		names[r.Name] = true
		if !envNameRE.MatchString(r.DSNEnv) {
			return nil, fmt.Errorf("%s: dsn_env must be the name of an environment variable such as HOOSIER_DB_MAIN (the connection string itself does not go in this file)", where)
		}
		if len(r.Apps) == 0 {
			return nil, fmt.Errorf("%s: apps is empty; list the applications that may use it", where)
		}
		if len(r.Apps) > maxGrantedApps {
			return nil, fmt.Errorf("%s: apps may list at most %d applications", where, maxGrantedApps)
		}
		apps := make([]string, 0, len(r.Apps))
		inThis := map[string]bool{}
		for _, a := range r.Apps {
			if !nameRE.MatchString(a) {
				return nil, fmt.Errorf("%s: %q is not a valid application name", where, a)
			}
			if inThis[a] {
				return nil, fmt.Errorf("%s: application %q is listed twice", where, a)
			}
			inThis[a] = true
			if other, ok := granted[a]; ok {
				return nil, fmt.Errorf("%s: application %q is already granted database %q; an application gets one database", where, a, other)
			}
			granted[a] = r.Name
			apps = append(apps, a)
		}
		sort.Strings(apps)

		e := Database{Name: r.Name, DSNEnv: r.DSNEnv, Apps: apps}
		if r.MaxOpen < 0 || r.MaxOpen > maxPoolSize {
			return nil, fmt.Errorf("%s: max_open must be between 0 and %d", where, maxPoolSize)
		}
		if r.MaxIdle < 0 || r.MaxIdle > maxPoolSize {
			return nil, fmt.Errorf("%s: max_idle must be between 0 and %d", where, maxPoolSize)
		}
		if r.MaxOpen > 0 && r.MaxIdle > r.MaxOpen {
			return nil, fmt.Errorf("%s: max_idle (%d) must not exceed max_open (%d)", where, r.MaxIdle, r.MaxOpen)
		}
		e.MaxOpen, e.MaxIdle = r.MaxOpen, r.MaxIdle
		var err error
		if e.QueryTimeout, err = parseDuration(where+": query_timeout", r.QueryTimeout); err != nil {
			return nil, err
		}
		if e.ConnMaxLifetime, err = parseDurationUpTo(where+": conn_max_lifetime", r.ConnMaxLifetime, maxConnLifetime); err != nil {
			return nil, err
		}
		if r.MaxRows < 0 || r.MaxRows > maxRowsCeiling {
			return nil, fmt.Errorf("%s: max_rows must be between 0 and %d", where, maxRowsCeiling)
		}
		e.MaxRows = r.MaxRows
		d.entries = append(d.entries, e)
	}
	return d, nil
}

func parseDurationUpTo(field, s string, limit time.Duration) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%s %q is not a duration (examples: \"30s\", \"5m\", \"1h\")", field, s)
	}
	if v <= 0 || v > limit {
		return 0, fmt.Errorf("%s %q must be greater than 0 and at most %s", field, s, limit)
	}
	return v, nil
}

// Entries returns a copy of the entries in file order.
func (d *Databases) Entries() []Database {
	if d == nil {
		return nil
	}
	out := make([]Database, len(d.entries))
	for i, e := range d.entries {
		e.Apps = append([]string(nil), e.Apps...)
		out[i] = e
	}
	return out
}

// For returns the database granted to application app, or nil when it has
// none. An application without a grant gets no db module at all.
func (d *Databases) For(app string) *Database {
	if d == nil {
		return nil
	}
	for _, e := range d.entries {
		for _, a := range e.Apps {
			if a == app {
				e.Apps = append([]string(nil), e.Apps...)
				return &e
			}
		}
	}
	return nil
}

// Validate checks that every application named in the file exists.
func (d *Databases) Validate(apps []string) error {
	if d == nil {
		return nil
	}
	known := make(map[string]bool, len(apps))
	for _, a := range apps {
		known[a] = true
	}
	var unknown []string
	for _, e := range d.entries {
		for _, a := range e.Apps {
			if !known[a] {
				unknown = append(unknown, a)
			}
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("databases file mentions unknown application(s): %s", strings.Join(unknown, ", "))
	}
	return nil
}
