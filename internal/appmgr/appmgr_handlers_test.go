package appmgr

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMiddlewareWrapsRoutesButNotNotFound(t *testing.T) {
	a := newApp(t, `
app.use(function(req, next)
    return res.header(next(req), "X-Mw", "on")
end)
app.get("/", function(req) return "hi" end)
`, Config{})
	rec := serve(a, "GET", "/")
	if rec.Code != 200 || rec.Header().Get("X-Mw") != "on" {
		t.Errorf("/: status = %d, X-Mw = %q", rec.Code, rec.Header().Get("X-Mw"))
	}
	rec = serve(a, "GET", "/nope")
	if rec.Code != 404 || rec.Header().Get("X-Mw") != "" {
		t.Errorf("/nope: status = %d, X-Mw = %q (middleware must not run for unmatched paths)",
			rec.Code, rec.Header().Get("X-Mw"))
	}
}

func TestMiddlewareCanGuardRoutes(t *testing.T) {
	a := newApp(t, `
app.use(function(req, next)
    if req.query.key ~= "secret" then
        return res.text("unauthorized", 401)
    end
    return next(req)
end)
app.get("/admin", function(req) return "welcome" end)
`, Config{})
	if rec := serve(a, "GET", "/admin"); rec.Code != 401 || rec.Body.String() != "unauthorized" {
		t.Errorf("without key: status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if rec := serve(a, "GET", "/admin?key=secret"); rec.Code != 200 || rec.Body.String() != "welcome" {
		t.Errorf("with key: status = %d, body = %q", rec.Code, rec.Body.String())
	}
}

func TestMiddlewareStateIsPerRequest(t *testing.T) {
	// A local declared inside the middleware must not leak between requests.
	a := newApp(t, `
app.use(function(req, next)
    local seen = {}
    seen[#seen + 1] = req.path
    local r = next(req)
    return res.header(r, "X-Seen", tostring(#seen))
end)
app.get("/a", function() return "a" end)
`, Config{PoolSize: 1})
	for i := 0; i < 3; i++ {
		if got := serve(a, "GET", "/a").Header().Get("X-Seen"); got != "1" {
			t.Fatalf("request %d: X-Seen = %q", i, got)
		}
	}
}

func TestCustomNotFound(t *testing.T) {
	a := newApp(t, `
app.get("/", function() return "home" end)
app.not_found(function(req)
    if req.path == "/old" then
        return res.text("gone for good", 410)
    end
    return html.page { title = "Missing", html.p("missing ", req.path) }
end)
`, Config{})

	rec := serve(a, "GET", "/nope")
	if rec.Code != 404 {
		t.Errorf("a plain 200 from the handler must become 404, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "missing /nope") {
		t.Errorf("body = %q", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q", ct)
	}

	if rec := serve(a, "GET", "/old"); rec.Code != 410 || rec.Body.String() != "gone for good" {
		t.Errorf("explicit status was not kept: %d %q", rec.Code, rec.Body.String())
	}
	if rec := serve(a, "GET", "/"); rec.Code != 200 || rec.Body.String() != "home" {
		t.Errorf("normal route broken: %d %q", rec.Code, rec.Body.String())
	}
	// 405 is not handled by not_found.
	if rec := serve(a, "POST", "/"); rec.Code != 405 {
		t.Errorf("POST /: status = %d, want 405", rec.Code)
	}
}

func TestBrokenNotFoundHandlerFallsBack(t *testing.T) {
	a := newApp(t, `
app.get("/", function() return "home" end)
app.not_found(function(req) error("not found handler is broken") end)
`, Config{})
	rec := serve(a, "GET", "/nope")
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "Not Found") {
		t.Errorf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "broken") {
		t.Errorf("handler error leaked: %q", rec.Body.String())
	}
}

func TestCustomErrorHandler(t *testing.T) {
	a := newApp(t, `
app.get("/boom", function() error("private detail") end)
app.on_error(function(req, err)
    return html.page { title = "Oops", html.p("status ", err.status, " id ", err.request_id) }
end)
`, Config{})
	rec := httptest.NewRecorder()
	rec.Header().Set("X-Request-Id", "req42")
	a.ServeHTTP(rec, httptest.NewRequest("GET", "/boom", nil))

	if rec.Code != 500 {
		t.Errorf("a plain 200 from the handler must become 500, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "status 500 id req42") {
		t.Errorf("handler did not receive status and request ID: %q", body)
	}
	if strings.Contains(body, "private detail") {
		t.Errorf("Lua error text leaked: %q", body)
	}
}

func TestErrorHandlerSeesTimeouts(t *testing.T) {
	a := newApp(t, `
app.get("/loop", function() while true do end end)
app.get("/", function() return "ok" end)
app.on_error(function(req, err) return res.text("failed " .. err.status) end)
`, Config{PoolSize: 1, RequestTimeout: 300 * time.Millisecond})

	rec := serve(a, "GET", "/loop")
	if rec.Code != 504 || rec.Body.String() != "failed 504" {
		t.Errorf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if rec := serve(a, "GET", "/"); rec.Code != 200 {
		t.Errorf("app unusable after timeout: %d", rec.Code)
	}
}

func TestBrokenErrorHandlerFallsBack(t *testing.T) {
	a := newApp(t, `
app.get("/boom", function() error("first failure") end)
app.on_error(function(req, err) error("second failure") end)
`, Config{})
	rec := serve(a, "GET", "/boom")
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "Internal Server Error") {
		t.Errorf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	for _, leak := range []string{"first failure", "second failure"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Errorf("leaked %q in %q", leak, rec.Body.String())
		}
	}
}

func TestErrorInsideMiddlewareUsesErrorHandler(t *testing.T) {
	a := newApp(t, `
app.use(function(req, next) error("middleware failed") end)
app.get("/", function() return "ok" end)
app.on_error(function(req, err) return res.text("handled " .. err.status) end)
`, Config{})
	if rec := serve(a, "GET", "/"); rec.Code != 500 || rec.Body.String() != "handled 500" {
		t.Errorf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
}

func TestSpecialHandlersDoNotBreakStateCreation(t *testing.T) {
	// Every pooled state registers not_found, so the signature check must accept
	// a second state built on demand.
	a := newApp(t, `
app.get("/", function() return "ok" end)
app.not_found(function() return "nf" end)
`, Config{PoolSize: 2})
	ctx := context.Background()
	w1, err := a.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer a.release(w1, false)
	w2, err := a.acquire(ctx) // builds a second state; must be accepted
	if err != nil {
		t.Fatalf("second state rejected: %v", err)
	}
	a.release(w2, false)
}
