package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseDatabasesValid(t *testing.T) {
	d, err := ParseDatabases([]byte(`
[[database]]
name = "main"
dsn_env = "HOOSIER_DB_MAIN"
apps = ["forum", "admin"]
max_open = 20
max_idle = 5
conn_max_lifetime = "30m"
query_timeout = "2s"
max_rows = 500

[[database]]
name = "stats"
dsn_env = "STATS_DSN"
apps = ["reports"]
`))
	if err != nil {
		t.Fatal(err)
	}
	entries := d.Entries()
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	main := entries[0]
	want := Database{
		Name: "main", DSNEnv: "HOOSIER_DB_MAIN", Apps: []string{"admin", "forum"},
		MaxOpen: 20, MaxIdle: 5, ConnMaxLifetime: 30 * time.Minute,
		QueryTimeout: 2 * time.Second, MaxRows: 500,
	}
	if !reflect.DeepEqual(main, want) {
		t.Errorf("main = %+v\nwant %+v", main, want)
	}
	// Omitted limits stay zero so internal/db applies its defaults.
	stats := entries[1]
	if stats.MaxOpen != 0 || stats.QueryTimeout != 0 || stats.MaxRows != 0 || stats.ConnMaxLifetime != 0 {
		t.Errorf("stats should have zero limits, got %+v", stats)
	}
}

func TestDatabasesForAndValidate(t *testing.T) {
	d, err := ParseDatabases([]byte(`
[[database]]
name = "main"
dsn_env = "A"
apps = ["forum"]
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := d.For("forum"); got == nil || got.Name != "main" {
		t.Errorf("For(forum) = %+v", got)
	}
	if got := d.For("other"); got != nil {
		t.Errorf("an application without a grant must get nothing, got %+v", got)
	}
	if err := d.Validate([]string{"forum", "other"}); err != nil {
		t.Errorf("Validate: %v", err)
	}
	err = d.Validate([]string{"other"})
	if err == nil || !strings.Contains(err.Error(), "forum") {
		t.Errorf("Validate should name the unknown application, got %v", err)
	}
}

func TestDatabasesNilGrantsNothing(t *testing.T) {
	var d *Databases
	if d.For("x") != nil || d.Entries() != nil || d.Validate([]string{"x"}) != nil {
		t.Error("a nil *Databases must grant nothing and validate cleanly")
	}
}

func TestDatabasesEntriesAreCopies(t *testing.T) {
	d, _ := ParseDatabases([]byte("[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\"]\n"))
	d.Entries()[0].Apps[0] = "tampered"
	d.For("x").Apps[0] = "tampered"
	if got := d.For("x"); got == nil {
		t.Fatal("mutating a returned copy changed the stored grant")
	}
}

func TestParseDatabasesRejects(t *testing.T) {
	tests := []struct {
		name, toml, want string
	}{
		{"unknown key", "surprise = 1\n", "unknown setting"},
		{"unknown key in an entry", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\"]\ndsn = \"user:pw@/db\"\n", "unknown setting"},
		{"bad name", "[[database]]\nname = \"Main DB\"\ndsn_env = \"A\"\napps = [\"x\"]\n", "not valid"},
		{"empty name", "[[database]]\ndsn_env = \"A\"\napps = [\"x\"]\n", "not valid"},
		{"duplicate name", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\"]\n[[database]]\nname = \"m\"\ndsn_env = \"B\"\napps = [\"y\"]\n", "used twice"},
		{"a DSN where the variable name belongs", "[[database]]\nname = \"m\"\ndsn_env = \"user:pw@tcp(h)/db\"\napps = [\"x\"]\n", "environment variable"},
		{"missing dsn_env", "[[database]]\nname = \"m\"\napps = [\"x\"]\n", "environment variable"},
		{"env name starting with a digit", "[[database]]\nname = \"m\"\ndsn_env = \"1A\"\napps = [\"x\"]\n", "environment variable"},
		{"no apps", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\n", "apps is empty"},
		{"bad app name", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"Bad Name\"]\n", "not a valid application name"},
		{"app listed twice", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\", \"x\"]\n", "listed twice"},
		{"app in two databases", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\"]\n[[database]]\nname = \"n\"\ndsn_env = \"B\"\napps = [\"x\"]\n", "gets one database"},
		{"negative max_open", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\"]\nmax_open = -1\n", "max_open"},
		{"huge max_open", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\"]\nmax_open = 100000\n", "max_open"},
		{"max_idle above max_open", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\"]\nmax_open = 5\nmax_idle = 6\n", "must not exceed"},
		{"bad query_timeout", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\"]\nquery_timeout = \"soon\"\n", "not a duration"},
		{"zero query_timeout", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\"]\nquery_timeout = \"0s\"\n", "greater than 0"},
		{"huge conn_max_lifetime", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\"]\nconn_max_lifetime = \"48h\"\n", "at most"},
		{"negative max_rows", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\"]\nmax_rows = -5\n", "max_rows"},
		{"huge max_rows", "[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\"]\nmax_rows = 99999999\n", "max_rows"},
		{"not TOML", "this is [ not toml", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseDatabases([]byte(tt.toml))
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not contain %q", err, tt.want)
			}
		})
	}
}

func TestParseDatabasesErrorNeverEchoesADSN(t *testing.T) {
	_, err := ParseDatabases([]byte("[[database]]\nname = \"m\"\ndsn_env = \"user:hunter2@tcp(h)/db\"\napps = [\"x\"]\n"))
	if err == nil {
		t.Fatal("expected an error")
	}
	// A DSN pasted here by mistake carries a password. It must not be echoed
	// back into the error text (which ends up in logs), only explained.
	if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "user:") {
		t.Errorf("the error repeats the value of dsn_env: %q", err)
	}
	if !strings.Contains(err.Error(), "environment variable") {
		t.Errorf("error should explain what dsn_env is, got %q", err)
	}
}

func TestEmptyDatabasesFileGrantsNothing(t *testing.T) {
	d, err := ParseDatabases(nil)
	if err != nil {
		t.Fatal(err)
	}
	if d.For("x") != nil || len(d.Entries()) != 0 {
		t.Error("an empty file must grant nothing")
	}
}

func TestLoadDatabases(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "databases.toml")
	if err := os.WriteFile(good, []byte("[[database]]\nname = \"m\"\ndsn_env = \"A\"\napps = [\"x\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := LoadDatabases(good)
	if err != nil || d.For("x") == nil {
		t.Fatalf("LoadDatabases: %v", err)
	}
	if _, err := LoadDatabases(filepath.Join(dir, "missing.toml")); err == nil {
		t.Error("a missing file must be an error")
	}
}
