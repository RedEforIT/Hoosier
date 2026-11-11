package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.initstack.org/initstack/Hoosier/internal/appmgr"
)

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

type opts struct {
	timeout time.Duration
	pool    int
	maxBody int64
	maxUses int
}

// newTestServer copies testdata/app/app.lua into a temp dir, adds static
// fixtures (including hostile ones) and returns a Server for it.
func newTestServer(t *testing.T, o opts) *Server {
	t.Helper()
	dir := t.TempDir()
	src, err := os.ReadFile(filepath.Join("testdata", "app", "app.lua"))
	if err != nil {
		t.Fatal(err)
	}
	must(t, os.WriteFile(filepath.Join(dir, "app.lua"), src, 0o644))

	st := filepath.Join(dir, "static")
	must(t, os.MkdirAll(filepath.Join(st, "sub"), 0o755))
	must(t, os.WriteFile(filepath.Join(st, "hello.txt"), []byte("hello static"), 0o644))
	must(t, os.WriteFile(filepath.Join(st, "style.css"), []byte("body{}"), 0o644))
	must(t, os.WriteFile(filepath.Join(st, ".secret"), []byte("hidden"), 0o644))

	// A file outside the app, reachable only through a symlink.
	outside := filepath.Join(t.TempDir(), "outside.txt")
	must(t, os.WriteFile(outside, []byte("outside"), 0o644))
	if err := os.Symlink(outside, filepath.Join(st, "escape.txt")); err != nil {
		t.Logf("symlink unsupported, skipping escape fixture: %v", err)
	}

	cfg := appmgr.Config{
		Name:            "test",
		Dir:             dir,
		PoolSize:        o.pool,
		RequestTimeout:  o.timeout,
		MaxBodyBytes:    o.maxBody,
		MaxUsesPerState: o.maxUses,
		Logger:          discard,
	}
	a, err := appmgr.New(cfg)
	if err != nil {
		t.Fatalf("appmgr.New: %v", err)
	}
	t.Cleanup(a.Close)
	s, err := New(Config{App: a, Logger: discard})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func do(s *Server, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func get(s *Server, path string) *httptest.ResponseRecorder {
	return do(s, httptest.NewRequest(http.MethodGet, path, nil))
}

func post(s *Server, path, ctype, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	return do(s, req)
}

func TestHomeAndDefaultHeaders(t *testing.T) {
	s := newTestServer(t, opts{})
	rec := get(s, "/")
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "<h1>ok</h1>") {
		t.Errorf("body = %q", rec.Body.String())
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Error("missing X-Request-Id")
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("missing nosniff")
	}
}

func TestRequestIDsAreUnique(t *testing.T) {
	s := newTestServer(t, opts{})
	a := get(s, "/").Header().Get("X-Request-Id")
	b := get(s, "/").Header().Get("X-Request-Id")
	if a == b {
		t.Errorf("request IDs repeated: %q", a)
	}
}

func TestHTMLEscapesRequestParams(t *testing.T) {
	s := newTestServer(t, opts{})
	rec := get(s, "/xss/%3Cscript%3Ealert(1)")
	body := rec.Body.String()
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if strings.Contains(body, "<script") {
		t.Errorf("unescaped script tag in %q", body)
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Errorf("expected escaped text in %q", body)
	}
}

func TestJSONResponse(t *testing.T) {
	s := newTestServer(t, opts{})
	rec := get(s, "/api/status")
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}
	var got map[string]any
	must(t, json.Unmarshal(rec.Body.Bytes(), &got))
	if got["status"] != "online" {
		t.Errorf("got %v", got)
	}
}

func TestEchoJSONBody(t *testing.T) {
	s := newTestServer(t, opts{})
	rec := post(s, "/echo", "application/json", `{"a":1}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	var got map[string]map[string]float64
	must(t, json.Unmarshal(rec.Body.Bytes(), &got))
	if got["you_sent"]["a"] != 1 {
		t.Errorf("got %v", got)
	}

	bad := post(s, "/echo", "application/json", `{not json`)
	if bad.Code != 400 {
		t.Errorf("invalid JSON status = %d, want 400", bad.Code)
	}
}

func TestFormBody(t *testing.T) {
	s := newTestServer(t, opts{})
	rec := post(s, "/form", "application/x-www-form-urlencoded", "name=alice")
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	var got map[string]string
	must(t, json.Unmarshal(rec.Body.Bytes(), &got))
	if got["name"] != "alice" {
		t.Errorf("got %v", got)
	}
}

func TestNotFoundAndMethodNotAllowed(t *testing.T) {
	s := newTestServer(t, opts{})
	if rec := get(s, "/does-not-exist"); rec.Code != 404 {
		t.Errorf("404 case: status = %d", rec.Code)
	}
	rec := post(s, "/api/status", "", "")
	if rec.Code != 405 {
		t.Fatalf("405 case: status = %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Allow"), "GET") {
		t.Errorf("Allow = %q", rec.Header().Get("Allow"))
	}
}

func TestHeadFallsBackToGet(t *testing.T) {
	s := newTestServer(t, opts{})
	rec := do(s, httptest.NewRequest(http.MethodHead, "/api/status", nil))
	if rec.Code != 200 {
		t.Errorf("HEAD status = %d", rec.Code)
	}
}

func TestHandlerErrorDoesNotLeakDetails(t *testing.T) {
	s := newTestServer(t, opts{})
	rec := get(s, "/boom")
	if rec.Code != 500 {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "secret internal detail") || strings.Contains(body, "app.lua") {
		t.Errorf("internal details leaked: %q", body)
	}
	if !strings.Contains(body, rec.Header().Get("X-Request-Id")) {
		t.Errorf("body should include the request ID: %q", body)
	}
}

func TestNilReturnIsServerError(t *testing.T) {
	s := newTestServer(t, opts{})
	if rec := get(s, "/nothing"); rec.Code != 500 {
		t.Errorf("status = %d, want 500", rec.Code)
	}
}

func TestInfiniteLoopTimesOutAndServerRecovers(t *testing.T) {
	s := newTestServer(t, opts{timeout: 300 * time.Millisecond, pool: 1})
	start := time.Now()
	rec := get(s, "/loop")
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", rec.Code)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("timeout took %v", time.Since(start))
	}
	// The broken state is discarded; the next request must get a fresh one.
	if rec := get(s, "/"); rec.Code != 200 {
		t.Errorf("after timeout: status = %d", rec.Code)
	}
}

func TestGlobalsAreFrozen(t *testing.T) {
	s := newTestServer(t, opts{})
	if rec := get(s, "/newglobal"); rec.Code != 500 {
		t.Errorf("status = %d, want 500 (new global must be rejected)", rec.Code)
	}
	if rec := get(s, "/"); rec.Code != 200 {
		t.Errorf("app unusable after global write attempt: %d", rec.Code)
	}
}

func TestRedirectAndCustomHeader(t *testing.T) {
	s := newTestServer(t, opts{})
	rec := get(s, "/redirect")
	if rec.Code != 302 || rec.Header().Get("Location") != "/" {
		t.Errorf("redirect: status = %d, Location = %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = get(s, "/headers")
	if rec.Header().Get("X-Test") != "1" {
		t.Errorf("X-Test = %q", rec.Header().Get("X-Test"))
	}
}

func TestBodyLimit(t *testing.T) {
	s := newTestServer(t, opts{maxBody: 16})
	rec := post(s, "/echo", "application/json", `{"a":"`+strings.Repeat("x", 100)+`"}`)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", rec.Code)
	}
}

func TestConcurrentRequestsWithSmallPool(t *testing.T) {
	s := newTestServer(t, opts{pool: 4})
	var wg sync.WaitGroup
	errs := make(chan string, 100)
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := get(s, "/xss/hello")
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), "hello") {
				errs <- rec.Body.String()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Errorf("bad response: %q", e)
	}
}

func TestStateRecycling(t *testing.T) {
	s := newTestServer(t, opts{pool: 1, maxUses: 2})
	for i := 0; i < 10; i++ {
		if rec := get(s, "/"); rec.Code != 200 {
			t.Fatalf("request %d: status = %d", i, rec.Code)
		}
	}
}

func TestStatic(t *testing.T) {
	s := newTestServer(t, opts{})

	rec := get(s, "/static/hello.txt")
	if rec.Code != 200 || rec.Body.String() != "hello static" {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("static response missing nosniff")
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}

	req := httptest.NewRequest(http.MethodGet, "/static/hello.txt", nil)
	req.Header.Set("If-None-Match", etag)
	if rec := do(s, req); rec.Code != http.StatusNotModified {
		t.Errorf("conditional GET status = %d, want 304", rec.Code)
	}

	if ct := get(s, "/static/style.css").Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Errorf("css Content-Type = %q", ct)
	}

	head := do(s, httptest.NewRequest(http.MethodHead, "/static/hello.txt", nil))
	if head.Code != 200 || head.Body.Len() != 0 {
		t.Errorf("HEAD: status = %d, body len = %d", head.Code, head.Body.Len())
	}
}

func TestStaticRefusals(t *testing.T) {
	s := newTestServer(t, opts{})
	for _, p := range []string{
		"/static/.secret",
		"/static/../app.lua",
		"/static/%2e%2e/app.lua",
		"/static/sub/",
		"/static/sub",
		"/static/",
		"/static/missing.txt",
		"/static/escape.txt", // symlink to a file outside the app
	} {
		rec := get(s, p)
		if rec.Code != 404 {
			t.Errorf("GET %s: status = %d, want 404", p, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "hidden") ||
			strings.Contains(rec.Body.String(), "outside") ||
			strings.Contains(rec.Body.String(), "app.get") {
			t.Errorf("GET %s leaked content: %q", p, rec.Body.String())
		}
	}
	if rec := post(s, "/static/hello.txt", "", ""); rec.Code != 405 {
		t.Errorf("POST static: status = %d, want 405", rec.Code)
	}
}

func TestNewValidatesConfig(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Error("expected error without App")
	}
	s := newTestServer(t, opts{})
	if _, err := New(Config{App: s.sites[0].app, TLSCertFile: "cert.pem"}); err == nil {
		t.Error("expected error when only a TLS certificate is given")
	}
}
