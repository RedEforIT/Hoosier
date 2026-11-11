package appmgr

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// docApp writes files (paths relative to the application directory) and loads
// the application. app.lua is taken from files["app.lua"] ("" if absent).
func docApp(t *testing.T, files map[string]string, tweak func(*Config)) (*App, string) {
	t.Helper()
	dir := t.TempDir()
	if _, ok := files["app.lua"]; !ok {
		files["app.lua"] = ""
	}
	for rel, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{Name: "doc", Dir: dir, Logger: discard}
	if tweak != nil {
		tweak(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(a.Close)
	return a, dir
}

func request(a *App, method, path, ctype, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	return rec
}

func fetch(a *App, path string) *httptest.ResponseRecorder {
	return request(a, http.MethodGet, path, "", "")
}

func TestDocrootStaticFiles(t *testing.T) {
	a, _ := docApp(t, map[string]string{
		"public/style.css": "body{}",
		"public/page.html": "<p>file</p>",
		"public/notes.txt": "plain notes",
	}, nil)

	rec := fetch(a, "/style.css")
	if rec.Code != 200 || rec.Body.String() != "body{}" {
		t.Fatalf("css: status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Errorf("css Content-Type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "max-age") {
		t.Errorf("css Cache-Control = %q", cc)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}
	req := httptest.NewRequest(http.MethodGet, "/style.css", nil)
	req.Header.Set("If-None-Match", etag)
	cond := httptest.NewRecorder()
	a.ServeHTTP(cond, req)
	if cond.Code != http.StatusNotModified {
		t.Errorf("conditional GET status = %d, want 304", cond.Code)
	}

	html := fetch(a, "/page.html")
	if html.Code != 200 || !strings.HasPrefix(html.Header().Get("Content-Type"), "text/html") {
		t.Errorf("html: status = %d, Content-Type = %q", html.Code, html.Header().Get("Content-Type"))
	}
	if html.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("html Cache-Control = %q, want no-cache", html.Header().Get("Cache-Control"))
	}
	if txt := fetch(a, "/notes.txt"); txt.Code != 200 || !strings.HasPrefix(txt.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("txt: status = %d, Content-Type = %q", txt.Code, txt.Header().Get("Content-Type"))
	}

	head := request(a, http.MethodHead, "/style.css", "", "")
	if head.Code != 200 || head.Body.Len() != 0 {
		t.Errorf("HEAD: status = %d, body length = %d", head.Code, head.Body.Len())
	}
	post := request(a, http.MethodPost, "/style.css", "", "x")
	if post.Code != 405 || post.Header().Get("Allow") != "GET, HEAD" {
		t.Errorf("POST to a static file: status = %d, Allow = %q", post.Code, post.Header().Get("Allow"))
	}
}

func TestDocrootRefusals(t *testing.T) {
	a, dir := docApp(t, map[string]string{
		"app.lua":            `app.get("/ping", function(req) return "pong" end)`,
		"secret.txt":         "outside the document root",
		"public/.secret.txt": "hidden file",
		"public/data.bin":    "not on the whitelist",
		"public/page.html~":  "editor backup",
		"public/empty/x.css": "a directory without an index",
	}, nil)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside via symlink"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "public", "link.txt")); err != nil {
		t.Logf("symlinks unsupported, skipping the escape fixture: %v", err)
	}

	for _, p := range []string{
		"/.secret.txt",
		"/data.bin",
		"/page.html~",
		"/empty",
		"/empty/",
		"/missing.css",
		"/../secret.txt",
		"/%2e%2e/secret.txt",
		"/sub/../../secret.txt",
		"/..%2fsecret.txt",
		"/a//b",
		"/link.txt",
		"/empty/x.css/", // a file requested as a directory
	} {
		rec := fetch(a, p)
		if rec.Code != 404 {
			t.Errorf("GET %s: status = %d, want 404", p, rec.Code)
		}
		body := rec.Body.String()
		for _, leak := range []string{"outside", "hidden file", "whitelist", "backup", "without an index"} {
			if strings.Contains(body, leak) {
				t.Errorf("GET %s leaked %q: %q", p, leak, body)
			}
		}
	}
	if rec := fetch(a, "/ping"); rec.Code != 200 {
		t.Errorf("explicit routes must keep working: status = %d", rec.Code)
	}
}

func TestDocrootDirectoriesAndIndex(t *testing.T) {
	a, _ := docApp(t, map[string]string{
		"public/index.html":      "root html index",
		"public/sub/index.html":  "sub index",
		"public/both/index.lua":  `return "lua index"`,
		"public/both/index.html": "html index",
	}, nil)

	if rec := fetch(a, "/"); rec.Code != 200 || rec.Body.String() != "root html index" {
		t.Errorf("/: status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if rec := fetch(a, "/sub/"); rec.Code != 200 || rec.Body.String() != "sub index" {
		t.Errorf("/sub/: status = %d, body = %q", rec.Code, rec.Body.String())
	}
	// index.lua comes before index.html in the default order.
	if rec := fetch(a, "/both/"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "lua index") {
		t.Errorf("/both/: status = %d, body = %q", rec.Code, rec.Body.String())
	}

	rec := fetch(a, "/sub")
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/sub/" {
		t.Errorf("/sub: status = %d, Location = %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = fetch(a, "/sub?x=1")
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/sub/?x=1" {
		t.Errorf("/sub?x=1: status = %d, Location = %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestDocrootLuaFiles(t *testing.T) {
	a, _ := docApp(t, map[string]string{
		"lib.lua":            `return { greet = function() return "hi from lib" end }`,
		"public/hello.lua":   `return (req.query.q or "-") .. "|" .. req.method`,
		"public/uselib.lua":  `local lib = require("lib"); return lib.greet()`,
		"public/boom.lua":    `error("secret internal detail")`,
		"public/syntax.lua":  `return (`,
		"public/glob.lua":    `leaked = 1; return "x"`,
		"public/nothing.lua": `local x = 1`,
	}, nil)

	rec := fetch(a, "/hello.lua?q=7")
	if rec.Code != 200 || rec.Body.String() != "7|GET" {
		t.Fatalf("hello.lua: status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "req.query") {
		t.Errorf("Lua source must never be served: %q", rec.Body.String())
	}
	if rec := request(a, http.MethodPost, "/hello.lua", "", "x"); rec.Code != 200 || rec.Body.String() != "-|POST" {
		t.Errorf("POST hello.lua: status = %d, body = %q", rec.Code, rec.Body.String())
	}

	// require() works and stays rooted at the application directory.
	if rec := fetch(a, "/uselib.lua"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "hi from lib") {
		t.Errorf("uselib.lua: status = %d, body = %q", rec.Code, rec.Body.String())
	}

	for _, p := range []string{"/boom.lua", "/syntax.lua", "/glob.lua", "/nothing.lua"} {
		rec := fetch(a, p)
		if rec.Code != 500 {
			t.Errorf("GET %s: status = %d, want 500", p, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "secret internal detail") || strings.Contains(rec.Body.String(), ".lua") {
			t.Errorf("GET %s leaked internals: %q", p, rec.Body.String())
		}
	}
	// A broken state must not poison the pool.
	if rec := fetch(a, "/hello.lua"); rec.Code != 200 {
		t.Errorf("after errors: status = %d", rec.Code)
	}
}

func TestExplicitRoutesBeatFiles(t *testing.T) {
	a, _ := docApp(t, map[string]string{
		"app.lua":           `app.get("/page.html", function(req) return "from-route" end)`,
		"public/page.html":  "from-file",
		"public/other.html": "other file",
	}, nil)
	if rec := fetch(a, "/page.html"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "from-route") {
		t.Errorf("route should win: status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if rec := fetch(a, "/other.html"); rec.Code != 200 || rec.Body.String() != "other file" {
		t.Errorf("file should be served when no route matches: status = %d, body = %q", rec.Code, rec.Body.String())
	}
}

func TestMiddlewareAndNotFoundApplyToDocroot(t *testing.T) {
	a, _ := docApp(t, map[string]string{
		"app.lua": `
app.use(function(req, nxt)
    local r = nxt(req)
    return res.header(r, "X-Mw", "1")
end)
app.not_found(function(req) return res.text("custom 404", 404) end)
`,
		"public/hello.lua": `return "hi"`,
	}, nil)
	rec := fetch(a, "/hello.lua")
	if rec.Code != 200 || rec.Header().Get("X-Mw") != "1" {
		t.Errorf("middleware should wrap Lua files: status = %d, X-Mw = %q", rec.Code, rec.Header().Get("X-Mw"))
	}
	miss := fetch(a, "/nope.css")
	if miss.Code != 404 || !strings.Contains(miss.Body.String(), "custom 404") {
		t.Errorf("custom 404 should answer document-root misses: status = %d, body = %q", miss.Code, miss.Body.String())
	}
}

func TestCustomDocRootAndIndex(t *testing.T) {
	a, _ := docApp(t, map[string]string{
		"www/home.html":     "custom home",
		"www/index.html":    "not an index here",
		"public/index.html": "default docroot must not be used",
	}, func(c *Config) {
		c.DocRoot = "www"
		c.Index = []string{"home.html"}
	})
	if rec := fetch(a, "/"); rec.Code != 200 || rec.Body.String() != "custom home" {
		t.Errorf("/: status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if rec := fetch(a, "/index.html"); rec.Code != 200 || rec.Body.String() != "not an index here" {
		t.Errorf("/index.html: status = %d, body = %q", rec.Code, rec.Body.String())
	}
}

func TestMissingDocRootIsFine(t *testing.T) {
	a, _ := docApp(t, map[string]string{"app.lua": `app.get("/ping", function(req) return "pong" end)`}, nil)
	if rec := fetch(a, "/"); rec.Code != 404 {
		t.Errorf("/: status = %d, want 404", rec.Code)
	}
	if rec := fetch(a, "/ping"); rec.Code != 200 {
		t.Errorf("/ping: status = %d", rec.Code)
	}
}

func TestDocRootSymlinkOutsideAppIsIgnored(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "index.html"), []byte("outside docroot"), 0o644); err != nil {
		t.Fatal(err)
	}
	a, dir := docApp(t, map[string]string{"app.lua": ``}, nil)
	_ = a
	// Re-create the application with public/ pointing outside of it.
	if err := os.Symlink(outside, filepath.Join(dir, "public")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	b, err := New(Config{Name: "doc2", Dir: dir, Logger: discard})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	rec := fetch(b, "/")
	if rec.Code != 404 || strings.Contains(rec.Body.String(), "outside docroot") {
		t.Errorf("a docroot that leaves the application must be ignored: status = %d, body = %q", rec.Code, rec.Body.String())
	}
}
