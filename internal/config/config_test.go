package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseAppDefaults(t *testing.T) {
	a, err := ParseApp(nil, "/srv/apps/My-Blog")
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != "my-blog" {
		t.Errorf("Name = %q, want my-blog", a.Name)
	}
	if a.Entry != "app.lua" || a.DocRoot != "public" {
		t.Errorf("Entry = %q, DocRoot = %q", a.Entry, a.DocRoot)
	}
	if !reflect.DeepEqual(a.Index, []string{"index.lua", "index.html"}) {
		t.Errorf("Index = %v", a.Index)
	}
	if a.Mount != (Mount{}) || a.Limits != (Limits{}) {
		t.Errorf("Mount = %+v, Limits = %+v, want zero values", a.Mount, a.Limits)
	}
}

func TestParseAppFull(t *testing.T) {
	a, err := ParseApp([]byte(`
name = "shop"
entry = "boot/main.lua"
docroot = "www/site"
index = ["home.html", "index.lua"]

[mount]
host = "Shop.Example.COM"
prefix = "/store"

[limits]
pool_size = 8
request_timeout = "2s"
load_timeout = "500ms"
max_body_bytes = 2048
max_uses_per_state = 100
`), "/ignored")
	if err != nil {
		t.Fatal(err)
	}
	want := &App{
		Name:    "shop",
		Entry:   "boot/main.lua",
		DocRoot: "www/site",
		Index:   []string{"home.html", "index.lua"},
		Mount:   Mount{Host: "shop.example.com", Prefix: "/store"},
		Limits: Limits{
			PoolSize:        8,
			RequestTimeout:  2 * time.Second,
			LoadTimeout:     500 * time.Millisecond,
			MaxBodyBytes:    2048,
			MaxUsesPerState: 100,
		},
	}
	if !reflect.DeepEqual(a, want) {
		t.Errorf("got  %+v\nwant %+v", a, want)
	}
}

func TestParseAppRootPrefixIsNormalised(t *testing.T) {
	for _, p := range []string{"/", ""} {
		a, err := ParseApp([]byte("[mount]\nprefix = \""+p+"\"\n"), "/x/app")
		if err != nil {
			t.Fatalf("prefix %q: %v", p, err)
		}
		if a.Mount.Prefix != "" {
			t.Errorf("prefix %q normalised to %q, want empty", p, a.Mount.Prefix)
		}
	}
}

func TestParseAppRejects(t *testing.T) {
	tests := []struct {
		name string
		toml string
		dir  string
		want string // substring of the error
	}{
		{"bad name", `name = "Bad Name"`, "/x/app", "name"},
		{"directory name unusable as default", ``, "/x/has space", "name"},
		{"unknown key", `docrot = "public"`, "/x/app", "unknown setting"},
		{"unknown table key", "[limits]\npoolsize = 2", "/x/app", "unknown setting"},
		{"unknown table", "[extra]\na = 1", "/x/app", "unknown setting"},
		{"wrong type", `name = 5`, "/x/app", "hoosier.toml"},
		{"syntax error", `name = `, "/x/app", "hoosier.toml"},
		{"docroot absolute", `docroot = "/etc"`, "/x/app", "relative"},
		{"docroot traversal", `docroot = "../other"`, "/x/app", "inside"},
		{"docroot hidden", `docroot = ".git"`, "/x/app", "hidden"},
		{"docroot backslash", `docroot = "a\\b"`, "/x/app", "invalid character"},
		{"entry not lua", `entry = "main.txt"`, "/x/app", ".lua"},
		{"entry traversal", `entry = "../app.lua"`, "/x/app", "inside"},
		{"index with slash", `index = ["sub/index.html"]`, "/x/app", "plain file name"},
		{"index wrong type", `index = ["index.php"]`, "/x/app", ".lua, .html or .htm"},
		{"index hidden", `index = [".index.html"]`, "/x/app", "plain file name"},
		{"index too long", `index = ["a.html","b.html","c.html","d.html","e.html","f.html","g.html","h.html","i.html"]`, "/x/app", "at most 8"},
		{"host with port", "[mount]\nhost = \"example.com:8080\"", "/x/app", "host"},
		{"host wildcard", "[mount]\nhost = \"*.example.com\"", "/x/app", "host"},
		{"host double dot", "[mount]\nhost = \"a..b\"", "/x/app", "host"},
		{"prefix without slash", "[mount]\nprefix = \"blog\"", "/x/app", "prefix"},
		{"prefix trailing slash", "[mount]\nprefix = \"/blog/\"", "/x/app", "prefix"},
		{"prefix dotdot", "[mount]\nprefix = \"/a/../b\"", "/x/app", "prefix"},
		{"prefix empty segment", "[mount]\nprefix = \"/a//b\"", "/x/app", "prefix"},
		{"negative pool", "[limits]\npool_size = -1", "/x/app", "pool_size"},
		{"huge pool", "[limits]\npool_size = 100000", "/x/app", "pool_size"},
		{"bad duration", "[limits]\nrequest_timeout = \"soon\"", "/x/app", "duration"},
		{"zero duration", "[limits]\nload_timeout = \"0s\"", "/x/app", "greater than 0"},
		{"huge duration", "[limits]\nrequest_timeout = \"48h\"", "/x/app", "at most"},
		{"negative body", "[limits]\nmax_body_bytes = -5", "/x/app", "max_body_bytes"},
		{"huge body", "[limits]\nmax_body_bytes = 99999999999", "/x/app", "max_body_bytes"},
		{"negative uses", "[limits]\nmax_uses_per_state = -1", "/x/app", "max_uses_per_state"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseApp([]byte(tt.toml), tt.dir)
			if err == nil {
				t.Fatalf("expected an error for %q", tt.toml)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not mention %q", err, tt.want)
			}
		})
	}
}

func TestLoadApp(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "notes")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	// No file: defaults.
	a, err := LoadApp(dir)
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != "notes" {
		t.Errorf("default Name = %q", a.Name)
	}

	// With a file.
	if err := os.WriteFile(filepath.Join(dir, AppFileName), []byte(`name = "wiki"`), 0o644); err != nil {
		t.Fatal(err)
	}
	if a, err = LoadApp(dir); err != nil || a.Name != "wiki" {
		t.Errorf("LoadApp = %+v, %v", a, err)
	}

	// Oversized file.
	big := strings.Repeat("# padding\n", 10_000)
	if err := os.WriteFile(filepath.Join(dir, AppFileName), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadApp(dir); err == nil {
		t.Error("expected an error for an oversized config file")
	}

	// Missing directory and non-directory.
	if _, err := LoadApp(filepath.Join(dir, "missing")); err == nil {
		t.Error("expected an error for a missing directory")
	}
	file := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadApp(file); err == nil {
		t.Error("expected an error when the path is a file")
	}
}

const samplePermissions = `
[[allow]]
from = "shop"
to = "payments"
methods = ["get", "POST"]
path_prefix = "/api/"

[[allow]]
from = "shop"
to = "search"

[[allow]]
from = "admin"
to = "shop"
path_prefix = "/internal"
`

func TestPermissionsAllowed(t *testing.T) {
	p, err := ParsePermissions([]byte(samplePermissions))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		from, to, method, path string
		want                   bool
	}{
		{"shop", "payments", "GET", "/api/charge", true},
		{"shop", "payments", "post", "/api/charge", true}, // method is case-insensitive
		{"shop", "payments", "HEAD", "/api/charge", true}, // HEAD rides on GET
		{"shop", "payments", "DELETE", "/api/charge", false},
		{"shop", "payments", "GET", "/api", false},          // prefix ends in '/'
		{"shop", "payments", "GET", "/admin", false},        // outside the prefix
		{"shop", "payments", "GET", "/api/../admin", false}, // traversal
		{"shop", "payments", "GET", "api/charge", false},    // not absolute
		{"shop", "search", "DELETE", "/anything", true},     // no restrictions
		{"admin", "shop", "GET", "/internal", true},
		{"admin", "shop", "GET", "/internal/stats", true},
		{"admin", "shop", "GET", "/internalx", false}, // segment boundary
		{"payments", "shop", "GET", "/api/x", false},  // not symmetric
		{"search", "shop", "GET", "/", false},
		{"shop", "shop", "GET", "/", false},
		{"nobody", "payments", "GET", "/api/x", false},
	}
	for _, tt := range tests {
		if got := p.Allowed(tt.from, tt.to, tt.method, tt.path); got != tt.want {
			t.Errorf("Allowed(%s -> %s, %s %s) = %v, want %v", tt.from, tt.to, tt.method, tt.path, got, tt.want)
		}
	}
}

func TestPermissionsDefaultDeny(t *testing.T) {
	var nilPerms *Permissions
	if nilPerms.Allowed("a", "b", "GET", "/") {
		t.Error("nil permissions must deny")
	}
	empty, err := ParsePermissions(nil)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Allowed("a", "b", "GET", "/") {
		t.Error("empty permissions must deny")
	}
	if (&Permissions{}).Allowed("a", "b", "GET", "/") {
		t.Error("zero-value permissions must deny")
	}
	if nilPerms.Targets("a") != nil || nilPerms.Rules() != nil || nilPerms.Validate([]string{"a"}) != nil {
		t.Error("nil permissions must behave as empty")
	}
}

func TestPermissionsTargetsAndRules(t *testing.T) {
	p, err := ParsePermissions([]byte(samplePermissions))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Targets("shop"); !reflect.DeepEqual(got, []string{"payments", "search"}) {
		t.Errorf("Targets(shop) = %v", got)
	}
	if got := p.Targets("payments"); len(got) != 0 {
		t.Errorf("Targets(payments) = %v, want none", got)
	}
	rules := p.Rules()
	if len(rules) != 3 || !reflect.DeepEqual(rules[0].Methods, []string{"GET", "POST"}) {
		t.Errorf("Rules() = %+v", rules)
	}
	// The copy must not alias the original.
	rules[0].Methods[0] = "CHANGED"
	if p.Rules()[0].Methods[0] != "GET" {
		t.Error("Rules() exposed internal state")
	}
}

func TestPermissionsValidate(t *testing.T) {
	p, err := ParsePermissions([]byte(samplePermissions))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Validate([]string{"shop", "payments", "search", "admin"}); err != nil {
		t.Errorf("all apps known: %v", err)
	}
	err = p.Validate([]string{"shop", "payments"})
	if err == nil {
		t.Fatal("expected an error for unknown applications")
	}
	for _, name := range []string{"search", "admin"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q should mention %q", err, name)
		}
	}
}

func TestParsePermissionsRejects(t *testing.T) {
	tests := []struct {
		name string
		toml string
		want string
	}{
		{"self grant", "[[allow]]\nfrom=\"a\"\nto=\"a\"", "itself"},
		{"missing to", "[[allow]]\nfrom=\"a\"", "to"},
		{"missing from", "[[allow]]\nto=\"a\"", "from"},
		{"bad name", "[[allow]]\nfrom=\"A B\"\nto=\"b\"", "valid application name"},
		{"wildcard name", "[[allow]]\nfrom=\"*\"\nto=\"b\"", "valid application name"},
		{"bad method", "[[allow]]\nfrom=\"a\"\nto=\"b\"\nmethods=[\"TRACE\"]", "unknown method"},
		{"prefix without slash", "[[allow]]\nfrom=\"a\"\nto=\"b\"\npath_prefix=\"api\"", "path_prefix"},
		{"prefix traversal", "[[allow]]\nfrom=\"a\"\nto=\"b\"\npath_prefix=\"/a/../b\"", "path_prefix"},
		{"prefix with query", "[[allow]]\nfrom=\"a\"\nto=\"b\"\npath_prefix=\"/a?x=1\"", "path_prefix"},
		{"duplicate", "[[allow]]\nfrom=\"a\"\nto=\"b\"\n[[allow]]\nfrom=\"a\"\nto=\"b\"", "duplicate"},
		{"unknown key", "[[allow]]\nfrom=\"a\"\nto=\"b\"\nmethod=[\"GET\"]", "unknown setting"},
		{"unknown table", "[deny]\nx = 1", "unknown setting"},
		{"syntax error", "[[allow]", "permissions"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParsePermissions([]byte(tt.toml))
			if err == nil {
				t.Fatalf("expected an error for %q", tt.toml)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not mention %q", err, tt.want)
			}
		})
	}
}

func TestDuplicateDetectionIgnoresMethodOrder(t *testing.T) {
	_, err := ParsePermissions([]byte(`
[[allow]]
from = "a"
to = "b"
methods = ["POST", "GET"]

[[allow]]
from = "a"
to = "b"
methods = ["get", "post", "GET"]
`))
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("got %v, want a duplicate-rule error", err)
	}
}

func TestLoadPermissions(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "permissions.toml")
	if err := os.WriteFile(file, []byte(samplePermissions), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPermissions(file)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Allowed("shop", "search", "GET", "/x") {
		t.Error("rule from file not applied")
	}
	if _, err := LoadPermissions(filepath.Join(dir, "missing.toml")); err == nil {
		t.Error("a missing permissions file must be an error, not an empty grant")
	}
}
