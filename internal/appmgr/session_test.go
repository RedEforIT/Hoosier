package appmgr

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/session"
)

// These tests are about sessions, not CSRF (csrf_test.go covers that), and
// their logins create sessions without ever showing a token, so the token
// layer is off here.
const sessionTestAppLua = `
app.use(session.middleware{ csrf = false })
app.post("/login", function(req)
    local name = req.form.name
    if name == nil or name == "" then return res.text("name required", 400) end
    session.renew(req)
    req.session.user = name
    return res.redirect("/me", 303)
end)
app.get("/me", function(req) return req.session.user or "nobody" end)
app.post("/logout", function(req)
    session.destroy(req)
    return res.redirect("/", 303)
end)
`

func sessWriteFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func sessTestFiles() map[string]string {
	return map[string]string{
		"app.lua":           sessionTestAppLua,
		"public/whoami.lua": `return req.session.user or "nobody"`,
	}
}

func sessNewApp(t *testing.T, name, prefix string, store session.Store) *App {
	t.Helper()
	a, err := New(Config{
		Name:        name,
		Dir:         sessWriteFiles(t, sessTestFiles()),
		PoolSize:    4,
		MountPrefix: prefix,
		Sessions:    store,
	})
	if err != nil {
		t.Fatalf("New(%s): %v", name, err)
	}
	t.Cleanup(a.Close)
	return a
}

func sessNewStore(t *testing.T) *session.Memory {
	t.Helper()
	s := session.NewMemory(session.MemoryOptions{SweepEvery: -1})
	t.Cleanup(s.Close)
	return s
}

// sessClient is a browser with a cookie jar for one application.
type sessClient struct {
	t       *testing.T
	app     *App
	cookies map[string]string
}

func newSessClient(t *testing.T, a *App) *sessClient {
	return &sessClient{t: t, app: a, cookies: map[string]string{}}
}

func (c *sessClient) request(method, path, form string) *http.Request {
	var r *http.Request
	if form != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	for k, v := range c.cookies {
		r.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	return r
}

func (c *sessClient) do(method, path, form string) *httptest.ResponseRecorder {
	c.t.Helper()
	rec := httptest.NewRecorder()
	c.app.ServeHTTP(rec, c.request(method, path, form))
	for _, ck := range rec.Result().Cookies() {
		if ck.MaxAge < 0 {
			delete(c.cookies, ck.Name)
		} else {
			c.cookies[ck.Name] = ck.Value
		}
	}
	return rec
}

func (c *sessClient) get(path string) string {
	c.t.Helper()
	rec := c.do(http.MethodGet, path, "")
	if rec.Code != http.StatusOK {
		c.t.Fatalf("GET %s: status %d: %s", path, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func setCookieLine(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	lines := rec.Result().Header.Values("Set-Cookie")
	if len(lines) != 1 {
		t.Fatalf("Set-Cookie lines = %q", lines)
	}
	c, err := http.ParseSetCookie(lines[0])
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSessionLoginAndLogoutThroughServeHTTP(t *testing.T) {
	a := sessNewApp(t, "shop", "", sessNewStore(t))
	c := newSessClient(t, a)

	if got := c.get("/me"); got != "nobody" {
		t.Fatalf("anonymous /me = %q", got)
	}
	if len(c.cookies) != 0 {
		t.Fatalf("an anonymous request set cookies: %v", c.cookies)
	}

	rec := c.do(http.MethodPost, "/login", "name=bob")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/me" {
		t.Fatalf("login: %d, Location %q", rec.Code, rec.Header().Get("Location"))
	}
	ck := setCookieLine(t, rec)
	if ck.Name != "__Host-sid" || ck.Path != "/" || !ck.Secure || !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode {
		t.Fatalf("session cookie: %+v", ck)
	}
	if got := rec.Header().Get("Cache-Control"); got != "private" {
		t.Errorf("Cache-Control = %q", got)
	}
	old := ck.Value

	if got := c.get("/me"); got != "bob" {
		t.Fatalf("/me after login = %q", got)
	}
	// The document root is behind the same middleware.
	if got := c.get("/whoami.lua"); got != "bob" {
		t.Fatalf("/whoami.lua = %q", got)
	}

	// A form without a name must not create a session.
	other := newSessClient(t, a)
	if rec := other.do(http.MethodPost, "/login", "name="); rec.Code != http.StatusBadRequest || len(other.cookies) != 0 {
		t.Fatalf("empty name: %d, cookies %v", rec.Code, other.cookies)
	}

	rec = c.do(http.MethodPost, "/logout", "x=1")
	cleared := setCookieLine(t, rec)
	if cleared.Name != "__Host-sid" || cleared.MaxAge != -1 {
		t.Fatalf("logout cookie: %+v", cleared)
	}
	if got := c.get("/me"); got != "nobody" {
		t.Fatalf("/me after logout = %q", got)
	}
	// The old cookie, replayed, is worth nothing.
	c.cookies["__Host-sid"] = old
	if got := c.get("/me"); got != "nobody" {
		t.Fatalf("replayed cookie /me = %q", got)
	}
}

func TestSessionAcrossPooledStates(t *testing.T) {
	a := sessNewApp(t, "shop", "", sessNewStore(t))
	c := newSessClient(t, a)
	c.do(http.MethodPost, "/login", "name=carol")
	sid := c.cookies["__Host-sid"]
	if sid == "" {
		t.Fatal("no session cookie")
	}

	// Many concurrent requests use several Lua states; all see the same session.
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodGet, "/me", nil)
			r.AddCookie(&http.Cookie{Name: "__Host-sid", Value: sid})
			rec := httptest.NewRecorder()
			a.ServeHTTP(rec, r)
			if rec.Code != http.StatusOK || rec.Body.String() != "carol" {
				t.Errorf("concurrent /me: %d %q", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()
}

func TestSessionTamperedCookieThroughServeHTTP(t *testing.T) {
	a := sessNewApp(t, "shop", "", sessNewStore(t))
	c := newSessClient(t, a)
	c.do(http.MethodPost, "/login", "name=bob")
	good := c.cookies["__Host-sid"]

	for _, bad := range []string{good[:len(good)-1] + "A", good + "x", "garbage", strings.ToUpper(good)} {
		if bad == good {
			continue
		}
		c.cookies["__Host-sid"] = bad
		rec := c.do(http.MethodGet, "/me", "")
		if rec.Body.String() != "nobody" {
			t.Errorf("cookie %q: /me = %q", bad, rec.Body.String())
		}
		if _, still := c.cookies["__Host-sid"]; still {
			t.Errorf("cookie %q was not cleared", bad)
		}
	}
	c.cookies["__Host-sid"] = good
	if got := c.get("/me"); got != "bob" {
		t.Fatalf("the real session was damaged: %q", got)
	}
}

func TestSessionCookieScopeFollowsTheMountPrefix(t *testing.T) {
	a := sessNewApp(t, "blog", "/blog", sessNewStore(t))
	c := newSessClient(t, a)
	// The server strips the prefix before the application sees the request.
	rec := c.do(http.MethodPost, "/login", "name=dave")
	ck := setCookieLine(t, rec)
	if ck.Name != "__Secure-sid" || ck.Path != "/blog" || !ck.Secure {
		t.Fatalf("cookie under a prefix: %+v", ck)
	}
	if got := c.get("/me"); got != "dave" {
		t.Fatalf("/me = %q", got)
	}
	rec = c.do(http.MethodPost, "/logout", "x=1")
	if cl := setCookieLine(t, rec); cl.Path != "/blog" || cl.MaxAge != -1 {
		t.Fatalf("logout cookie must match the original path: %+v", cl)
	}
}

func TestSessionsOfApplicationsSharingAStoreStayApart(t *testing.T) {
	store := sessNewStore(t)
	shop := newSessClient(t, sessNewApp(t, "shop", "", store))
	other := newSessClient(t, sessNewApp(t, "other", "", store))

	shop.do(http.MethodPost, "/login", "name=bob")
	other.cookies["__Host-sid"] = shop.cookies["__Host-sid"]
	if got := other.get("/me"); got != "nobody" {
		t.Fatalf("another application accepted the shop's session: %q", got)
	}
	if got := shop.get("/me"); got != "bob" {
		t.Fatalf("the shop lost its session: %q", got)
	}
}

func TestSessionsWithoutAStoreUseTheDefault(t *testing.T) {
	a := sessNewApp(t, "defaultstore", "", nil)
	c := newSessClient(t, a)
	c.do(http.MethodPost, "/login", "name=eve")
	if got := c.get("/me"); got != "eve" {
		t.Fatalf("/me = %q", got)
	}
}
