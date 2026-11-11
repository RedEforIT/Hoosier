package appmgr

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

func writeApp(t *testing.T, lua string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.lua"), []byte(lua), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func newApp(t *testing.T, lua string, cfg Config) *App {
	t.Helper()
	cfg.Dir = writeApp(t, lua)
	cfg.Name = "test"
	cfg.Logger = discard
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(a.Close)
	return a
}

func serve(a *App, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestServesRoutes(t *testing.T) {
	a := newApp(t, `
app.get("/", function(req) return "hi" end)
app.get("/u/:id", function(req) return "user " .. req.params.id end)
`, Config{})
	if rec := serve(a, "GET", "/"); rec.Code != 200 || rec.Body.String() != "hi" {
		t.Errorf("/: status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if rec := serve(a, "GET", "/u/42"); rec.Body.String() != "user 42" {
		t.Errorf("/u/42 body = %q", rec.Body.String())
	}
	if rec := serve(a, "GET", "/nope"); rec.Code != 404 {
		t.Errorf("status = %d, want 404", rec.Code)
	}
	if rec := serve(a, "POST", "/"); rec.Code != 405 {
		t.Errorf("status = %d, want 405", rec.Code)
	}
}

func TestNewRejectsBadApplications(t *testing.T) {
	if _, err := New(Config{Dir: filepath.Join(t.TempDir(), "missing"), Logger: discard}); err == nil {
		t.Error("expected error for missing directory")
	}

	dir := t.TempDir() // no app.lua
	if _, err := New(Config{Dir: dir, Logger: discard}); err == nil {
		t.Error("expected error for missing app.lua")
	}

	_, err := New(Config{Dir: writeApp(t, `this is not lua`), Logger: discard})
	if err == nil || !strings.Contains(err.Error(), "app.lua") {
		t.Errorf("syntax error: got %v", err)
	}

	_, err = New(Config{Dir: writeApp(t, `app.get("no-leading-slash", function() end)`), Logger: discard})
	if err == nil {
		t.Error("expected error for invalid route pattern")
	}
}

func TestLoadTimeout(t *testing.T) {
	start := time.Now()
	_, err := New(Config{
		Dir:         writeApp(t, `while true do end`),
		LoadTimeout: 200 * time.Millisecond,
		Logger:      discard,
	})
	if err == nil {
		t.Fatal("expected load to time out")
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("load timeout took %v", time.Since(start))
	}
}

func TestRoutesCannotBeRegisteredAfterLoad(t *testing.T) {
	a := newApp(t, `
app.get("/late", function(req)
    app.get("/sneaky", function() return "x" end)
    return "unreachable"
end)
`, Config{})
	if rec := serve(a, "GET", "/late"); rec.Code != 500 {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	if rec := serve(a, "GET", "/sneaky"); rec.Code != 404 {
		t.Errorf("late route became reachable: status = %d", rec.Code)
	}
}

func TestNonDeterministicRoutesAreRejected(t *testing.T) {
	// Each state allocates a different table, so tostring({}) differs per state.
	a := newApp(t, `
local id = (tostring({}):gsub("%W", ""))
app.get("/r" .. id, function() return "x" end)
`, Config{PoolSize: 2})

	ctx := context.Background()
	w1, err := a.acquire(ctx) // the idle state built by New
	if err != nil {
		t.Fatal(err)
	}
	defer a.release(w1, false)

	_, err = a.acquire(ctx) // forces a second state to be built
	if err == nil || !strings.Contains(err.Error(), "deterministic") {
		t.Errorf("expected determinism error, got %v", err)
	}
	// The failed build must give its slot back.
	if len(a.current().slots) != 1 {
		t.Errorf("slots in use = %d, want 1", len(a.current().slots))
	}
}

func TestPoolExhaustionReturns503(t *testing.T) {
	a := newApp(t, `app.get("/", function() return "ok" end)`,
		Config{PoolSize: 1, RequestTimeout: 150 * time.Millisecond})

	w, err := a.acquire(context.Background()) // hold the only state
	if err != nil {
		t.Fatal(err)
	}
	rec := serve(a, "GET", "/")
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("missing Retry-After")
	}

	a.release(w, false)
	if rec := serve(a, "GET", "/"); rec.Code != 200 {
		t.Errorf("after release: status = %d", rec.Code)
	}
}

func TestBrokenStateIsDiscarded(t *testing.T) {
	a := newApp(t, `app.get("/", function() return "ok" end)`, Config{PoolSize: 1})
	w, err := a.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	a.release(w, true)
	if len(a.current().slots) != 0 {
		t.Fatalf("slots = %d after discarding the only state, want 0", len(a.current().slots))
	}
	if rec := serve(a, "GET", "/"); rec.Code != 200 {
		t.Errorf("a fresh state should be built on demand: status = %d", rec.Code)
	}
}

func TestStateRecycledAfterMaxUses(t *testing.T) {
	a := newApp(t, `app.get("/", function() return "ok" end)`,
		Config{PoolSize: 1, MaxUsesPerState: 3})
	for i := 0; i < 10; i++ {
		if rec := serve(a, "GET", "/"); rec.Code != 200 {
			t.Fatalf("request %d: status = %d", i, rec.Code)
		}
	}
}

func TestBodyTooLarge(t *testing.T) {
	a := newApp(t, `app.post("/", function(req) return "ok" end)`, Config{MaxBodyBytes: 8})
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, httptest.NewRequest("POST", "/", strings.NewReader(strings.Repeat("x", 100))))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", rec.Code)
	}
}

func TestErrorResponseIncludesRequestID(t *testing.T) {
	a := newApp(t, `app.get("/", function() error("private") end)`, Config{})
	rec := httptest.NewRecorder()
	rec.Header().Set("X-Request-Id", "abc123")
	a.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "abc123") {
		t.Errorf("body should contain the request ID: %q", body)
	}
	if strings.Contains(body, "private") {
		t.Errorf("error detail leaked: %q", body)
	}
}
