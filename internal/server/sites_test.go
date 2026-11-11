package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/appmgr"
	"git.initstack.org/initstack/Hoosier/internal/config"
)

// luaSite builds an application whose routes answer with a fixed JSON marker
// so tests can tell which application served a request.
func luaSite(t *testing.T, name string, routes map[string]string, static map[string]string) *appmgr.App {
	t.Helper()
	dir := t.TempDir()
	var src strings.Builder
	for path, marker := range routes {
		src.WriteString("app.get(\"" + path + "\", function(req) return json({ site = \"" + marker + "\" }) end)\n")
	}
	must(t, os.WriteFile(filepath.Join(dir, "app.lua"), []byte(src.String()), 0o644))
	if len(static) > 0 {
		must(t, os.MkdirAll(filepath.Join(dir, "static"), 0o755))
		for n, c := range static {
			must(t, os.WriteFile(filepath.Join(dir, "static", n), []byte(c), 0o644))
		}
	}
	a, err := appmgr.New(appmgr.Config{Name: name, Dir: dir, Logger: discard})
	if err != nil {
		t.Fatalf("appmgr.New(%s): %v", name, err)
	}
	t.Cleanup(a.Close)
	return a
}

func getHost(s *Server, host, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = host
	return do(s, req)
}

func newSitesServer(t *testing.T) *Server {
	t.Helper()
	root := luaSite(t, "root", map[string]string{"/": "root", "/x": "root-x"}, nil)
	blog := luaSite(t, "blog", map[string]string{"/": "blog", "/post": "blog-post"},
		map[string]string{"hello.txt": "blog static"})
	hostA := luaSite(t, "host-a", map[string]string{"/": "host-a"}, nil)
	hostAAdmin := luaSite(t, "host-a-admin", map[string]string{"/": "host-a-admin"}, nil)

	s, err := New(Config{
		Logger: discard,
		Sites: []Site{
			{App: root},
			{App: blog, Mount: config.Mount{Prefix: "/blog"}},
			{App: hostA, Mount: config.Mount{Host: "a.test"}},
			{App: hostAAdmin, Mount: config.Mount{Host: "a.test", Prefix: "/admin"}},
		},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return s
}

func TestPrefixRouting(t *testing.T) {
	s := newSitesServer(t)
	tests := []struct {
		path string
		code int
		want string // substring of the body, "" = don't check
	}{
		{"/", 200, `"root"`},
		{"/x", 200, `"root-x"`},
		{"/blog", 200, `"blog"`},
		{"/blog/", 200, `"blog"`},
		{"/blog/post", 200, `"blog-post"`},
		{"/blog/missing", 404, ""},
		{"/blogx", 404, ""}, // not a segment boundary: goes to root, which has no such route
	}
	for _, tt := range tests {
		rec := get(s, tt.path)
		if rec.Code != tt.code {
			t.Errorf("GET %s: status = %d, want %d (body %q)", tt.path, rec.Code, tt.code, rec.Body.String())
			continue
		}
		if tt.want != "" && !strings.Contains(rec.Body.String(), tt.want) {
			t.Errorf("GET %s: body = %q, want it to contain %s", tt.path, rec.Body.String(), tt.want)
		}
	}
	if body := get(s, "/blogx").Body.String(); strings.Contains(body, "blog") && !strings.Contains(body, "Not Found") {
		t.Errorf("/blogx must not reach the blog app: %q", body)
	}
}

func TestStaticIsPerSiteAndUnderThePrefix(t *testing.T) {
	s := newSitesServer(t)
	rec := get(s, "/blog/static/hello.txt")
	if rec.Code != 200 || rec.Body.String() != "blog static" {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	// The root app has no static directory; blog's files must not leak into it.
	if rec := get(s, "/static/hello.txt"); rec.Code != 404 {
		t.Errorf("/static/hello.txt: status = %d, want 404", rec.Code)
	}
}

func TestHostRouting(t *testing.T) {
	s := newSitesServer(t)
	tests := []struct {
		host, path string
		code       int
		want       string
	}{
		{"a.test", "/", 200, `"host-a"`},
		{"a.test:8080", "/", 200, `"host-a"`},
		{"A.TEST", "/", 200, `"host-a"`},
		{"a.test.", "/", 200, `"host-a"`},
		{"a.test", "/admin", 200, `"host-a-admin"`},
		{"a.test", "/admin/", 200, `"host-a-admin"`},
		// A host-bound site at the root takes every path on that host; it does
		// not fall through to any-host sites such as /blog.
		{"a.test", "/blog/post", 404, ""},
		// Other hosts reach the any-host sites.
		{"b.test", "/", 200, `"root"`},
		{"b.test", "/blog/post", 200, `"blog-post"`},
		{"b.test", "/admin", 404, ""},
	}
	for _, tt := range tests {
		rec := getHost(s, tt.host, tt.path)
		if rec.Code != tt.code {
			t.Errorf("GET %s %s: status = %d, want %d (body %q)", tt.host, tt.path, rec.Code, tt.code, rec.Body.String())
			continue
		}
		if tt.want != "" && !strings.Contains(rec.Body.String(), tt.want) {
			t.Errorf("GET %s %s: body = %q, want it to contain %s", tt.host, tt.path, rec.Body.String(), tt.want)
		}
	}
}

func TestUnknownHostWithoutFallbackIsGeneric404(t *testing.T) {
	only := luaSite(t, "only", map[string]string{"/": "only"}, nil)
	s, err := New(Config{
		Logger: discard,
		Sites:  []Site{{App: only, Mount: config.Mount{Host: "a.test"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec := getHost(s, "a.test", "/"); rec.Code != 200 {
		t.Fatalf("a.test: status = %d", rec.Code)
	}
	rec := getHost(s, "evil.test", "/")
	if rec.Code != 404 {
		t.Fatalf("evil.test: status = %d, want 404", rec.Code)
	}
	if body := rec.Body.String(); strings.Contains(body, "a.test") || strings.Contains(body, "only") {
		t.Errorf("404 body reveals configured hosts or apps: %q", body)
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Error("404 for an unknown host should still carry a request ID")
	}
}

func TestSiteValidation(t *testing.T) {
	a := luaSite(t, "one", map[string]string{"/": "1"}, nil)
	b := luaSite(t, "two", map[string]string{"/": "2"}, nil)
	dupName := luaSite(t, "one", map[string]string{"/": "3"}, nil)

	tests := []struct {
		name string
		cfg  Config
	}{
		{"App and Sites together", Config{App: a, Sites: []Site{{App: b}}}},
		{"nothing at all", Config{}},
		{"nil application", Config{Sites: []Site{{}}}},
		{"same mount twice", Config{Sites: []Site{{App: a}, {App: b}}}},
		{"same host and prefix twice", Config{Sites: []Site{
			{App: a, Mount: config.Mount{Host: "x.test", Prefix: "/p"}},
			{App: b, Mount: config.Mount{Host: "X.test", Prefix: "/p"}},
		}}},
		{"duplicate application name", Config{Sites: []Site{
			{App: a},
			{App: dupName, Mount: config.Mount{Prefix: "/other"}},
		}}},
		{"prefix with trailing slash", Config{Sites: []Site{{App: a, Mount: config.Mount{Prefix: "/p/"}}}}},
		{"prefix without leading slash", Config{Sites: []Site{{App: a, Mount: config.Mount{Prefix: "p"}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.cfg.Logger = discard
			if _, err := New(tt.cfg); err == nil {
				t.Error("expected an error")
			}
		})
	}

	// The same prefix on different hosts is fine, and so is "/" as a prefix.
	if _, err := New(Config{Logger: discard, Sites: []Site{
		{App: a, Mount: config.Mount{Host: "x.test", Prefix: "/p"}},
		{App: b, Mount: config.Mount{Host: "y.test", Prefix: "/p"}},
	}}); err != nil {
		t.Errorf("same prefix on two hosts: %v", err)
	}
	if _, err := New(Config{Logger: discard, Sites: []Site{{App: a, Mount: config.Mount{Prefix: "/"}}}}); err != nil {
		t.Errorf(`prefix "/": %v`, err)
	}
}

func TestStripPrefix(t *testing.T) {
	tests := []struct {
		prefix, path, want string
		ok                 bool
	}{
		{"", "/a/b", "/a/b", true},
		{"/blog", "/blog", "/", true},
		{"/blog", "/blog/", "/", true},
		{"/blog", "/blog/x/y", "/x/y", true},
		{"/blog", "/blogx", "", false},
		{"/blog", "/bl", "", false},
		{"/blog", "/", "", false},
		{"/a/b", "/a/b/c", "/c", true},
		{"/a/b", "/a", "", false},
	}
	for _, tt := range tests {
		got, ok := stripPrefix(tt.prefix, tt.path)
		if got != tt.want || ok != tt.ok {
			t.Errorf("stripPrefix(%q, %q) = %q, %v; want %q, %v", tt.prefix, tt.path, got, ok, tt.want, tt.ok)
		}
	}
}

func TestRequestHost(t *testing.T) {
	tests := map[string]string{
		"example.com":      "example.com",
		"Example.COM:8080": "example.com",
		"example.com.":     "example.com",
		"example.com.:443": "example.com",
		"127.0.0.1:8080":   "127.0.0.1",
		"[::1]:8080":       "::1",
		"[::1]":            "::1",
		"":                 "",
	}
	for in, want := range tests {
		if got := requestHost(in); got != want {
			t.Errorf("requestHost(%q) = %q, want %q", in, got, want)
		}
	}
}
