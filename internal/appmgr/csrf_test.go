package appmgr

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

const csrfAppLua = `
app.use(session.middleware{})
app.get("/form", function(req)
    return html.page {
        html.form({ method = "post", action = "/act" }, html.csrf_field(req), html.input({ name = "v" })),
    }
end)
app.get("/token", function(req) return csrf.token(req) end)
app.get("/plain", function(req) return "plain" end)
app.post("/act", function(req)
    req.session.n = (req.session.n or 0) + 1
    return "acted"
end)
app.post("/anon", function(req) return "anon ok" end)
app.put("/api", function(req) return "put ok" end)
app.post("/login", function(req)
    session.renew(req)
    req.session.user = "bob"
    return "in"
end)
app.post("/out", function(req)
    session.destroy(req)
    return csrf.token(req)
end)
`

func csrfNewApp(t *testing.T, lua string) *App {
	t.Helper()
	a, err := New(Config{
		Name:     "csrf",
		Dir:      sessWriteFiles(t, map[string]string{"app.lua": lua}),
		PoolSize: 4,
		Sessions: sessNewStore(t),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(a.Close)
	return a
}

// csrfDo is sessClient.do with extra request headers.
func csrfDo(c *sessClient, method, path, form string, hdr map[string]string) *httptest.ResponseRecorder {
	c.t.Helper()
	r := c.request(method, path, form)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	c.app.ServeHTTP(rec, r)
	for _, ck := range rec.Result().Cookies() {
		if ck.MaxAge < 0 {
			delete(c.cookies, ck.Name)
		} else {
			c.cookies[ck.Name] = ck.Value
		}
	}
	return rec
}

func csrfToken(t *testing.T, c *sessClient) string {
	t.Helper()
	tok := c.get("/token")
	if len(tok) != 43 {
		t.Fatalf("token %q is not 43 characters", tok)
	}
	return tok
}

func TestCSRFTokenFlow(t *testing.T) {
	c := newSessClient(t, csrfNewApp(t, csrfAppLua))

	// Asking for a token creates the session (the form needs something to be checked against).
	rec := c.do(http.MethodGet, "/token", "")
	tok := rec.Body.String()
	if rec.Code != 200 || len(tok) != 43 {
		t.Fatalf("/token: %d %q", rec.Code, tok)
	}
	if ck := setCookieLine(t, rec); ck.Name != "__Host-sid" {
		t.Fatalf("cookie: %+v", ck)
	}

	// Second ask: same token, nothing new to save, no new cookie, never cacheable.
	rec = c.do(http.MethodGet, "/token", "")
	if rec.Body.String() != tok {
		t.Fatalf("token changed: %q then %q", tok, rec.Body.String())
	}
	if n := len(rec.Result().Header.Values("Set-Cookie")); n != 0 {
		t.Errorf("Set-Cookie lines on a repeat request: %d", n)
	}
	if got := rec.Header().Get("Cache-Control"); got != "private" {
		t.Errorf("Cache-Control on a page with a token = %q", got)
	}

	// The form field carries the same token.
	page := c.get("/form")
	want := `<input name="_csrf" type="hidden" value="` + tok + `">`
	if !strings.Contains(page, want) {
		t.Fatalf("form page lacks %s:\n%s", want, page)
	}

	// Unsafe request: no token, wrong token, right token (field and header).
	// A wrong token of the right length: the real one with its last character changed.
	last := byte('A')
	if tok[42] == 'A' {
		last = 'B'
	}
	for name, form := range map[string]string{"no token": "x=1", "wrong token": "_csrf=" + tok[:42] + string(last)} {
		rec := c.do(http.MethodPost, "/act", form)
		if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "acted") {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Body.String())
		}
	}
	if rec := c.do(http.MethodPost, "/act", "_csrf="+tok); rec.Code != 200 || rec.Body.String() != "acted" {
		t.Errorf("form token: %d %q", rec.Code, rec.Body.String())
	}
	if rec := csrfDo(c, http.MethodPost, "/act", "x=1", map[string]string{"X-CSRF-Token": tok}); rec.Code != 200 {
		t.Errorf("header token: %d %q", rec.Code, rec.Body.String())
	}
	if rec := csrfDo(c, http.MethodPut, "/api", "", nil); rec.Code != http.StatusForbidden {
		t.Errorf("PUT without token: %d", rec.Code)
	}
	if rec := csrfDo(c, http.MethodPut, "/api", "", map[string]string{"X-CSRF-Token": tok}); rec.Code != 200 {
		t.Errorf("PUT with header token: %d", rec.Code)
	}

	// Safe methods never need it.
	if got := c.get("/plain"); got != "plain" {
		t.Errorf("/plain = %q", got)
	}
}

func TestCSRFAnonymousRequestsSkipTheTokenCheck(t *testing.T) {
	c := newSessClient(t, csrfNewApp(t, csrfAppLua))
	rec := c.do(http.MethodPost, "/anon", "x=1")
	if rec.Code != 200 || rec.Body.String() != "anon ok" {
		t.Fatalf("anonymous POST: %d %q", rec.Code, rec.Body.String())
	}
	if len(c.cookies) != 0 {
		t.Errorf("an anonymous POST set cookies: %v", c.cookies)
	}
}

func TestCSRFTokenOfAnotherSessionIsRefused(t *testing.T) {
	a := csrfNewApp(t, csrfAppLua)
	alice, mallory := newSessClient(t, a), newSessClient(t, a)
	csrfToken(t, alice)
	malloryTok := csrfToken(t, mallory)
	if rec := alice.do(http.MethodPost, "/act", "_csrf="+malloryTok); rec.Code != http.StatusForbidden {
		t.Fatalf("another session's token was accepted: %d", rec.Code)
	}
}

func TestCSRFRenewDropsTheOldToken(t *testing.T) {
	c := newSessClient(t, csrfNewApp(t, csrfAppLua))
	t1 := csrfToken(t, c)
	if rec := c.do(http.MethodPost, "/login", "_csrf="+t1); rec.Code != 200 || rec.Body.String() != "in" {
		t.Fatalf("login: %d %q", rec.Code, rec.Body.String())
	}
	// The session now holds a user but no token yet, so even the old one fails.
	if rec := c.do(http.MethodPost, "/act", "_csrf="+t1); rec.Code != http.StatusForbidden {
		t.Fatalf("old token after renew: %d", rec.Code)
	}
	t2 := csrfToken(t, c)
	if t2 == t1 {
		t.Fatal("renew kept the token")
	}
	if rec := c.do(http.MethodPost, "/act", "_csrf="+t2); rec.Code != 200 {
		t.Fatalf("new token: %d %q", rec.Code, rec.Body.String())
	}
}

func TestCSRFCanBeSwitchedOff(t *testing.T) {
	lua := strings.Replace(csrfAppLua, "session.middleware{}", "session.middleware{ csrf = false }", 1)
	c := newSessClient(t, csrfNewApp(t, lua))
	c.do(http.MethodPost, "/login", "x=1") // creates a session without any token
	if len(c.cookies) == 0 {
		t.Fatal("no session")
	}
	if rec := c.do(http.MethodPost, "/act", "x=1"); rec.Code != 200 || rec.Body.String() != "acted" {
		t.Fatalf("csrf = false: %d %q", rec.Code, rec.Body.String())
	}
}

func TestCSRFOptionMustBeABoolean(t *testing.T) {
	_, err := New(Config{
		Name: "csrf",
		Dir:  sessWriteFiles(t, map[string]string{"app.lua": `app.use(session.middleware{ csrf = "no" })`}),
	})
	if err == nil || !strings.Contains(err.Error(), "csrf must be true or false") {
		t.Fatalf("error = %v", err)
	}
}

func TestCSRFTokenNeedsTheMiddlewareAndALiveSession(t *testing.T) {
	// Without session.middleware there is nothing to keep a token in.
	a := csrfNewApp(t, `app.get("/t", function(req) return csrf.token(req) end)`)
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/t", nil))
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "not active") {
		t.Errorf("without middleware: %d %q (the cause must stay in the log)", rec.Code, rec.Body.String())
	}

	// After session.destroy the request has no session to hold a token.
	c := newSessClient(t, csrfNewApp(t, csrfAppLua))
	tok := csrfToken(t, c)
	if rec := c.do(http.MethodPost, "/out", "_csrf="+tok); rec.Code != http.StatusInternalServerError {
		t.Errorf("csrf.token after destroy: %d %q", rec.Code, rec.Body.String())
	}
}

var csrfFieldRE = regexp.MustCompile(`<input name="_csrf" type="hidden" value="[A-Za-z0-9_-]{43}">`)

func TestCSRFFieldIsAHiddenInputWithAFreshTokenPerVisitor(t *testing.T) {
	a := csrfNewApp(t, csrfAppLua)
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		page := newSessClient(t, a).get("/form")
		m := csrfFieldRE.FindString(page)
		if m == "" {
			t.Fatalf("no csrf field in %s", page)
		}
		if seen[m] {
			t.Fatal("two visitors got the same token")
		}
		seen[m] = true
	}
}
