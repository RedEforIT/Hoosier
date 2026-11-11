package luaapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/luavm"
	"git.initstack.org/initstack/Hoosier/internal/session"
)

var sessCtx = context.Background()

type sessClock struct {
	mu sync.Mutex
	t  time.Time
}

func newSessClock() *sessClock {
	return &sessClock{t: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)}
}

func (c *sessClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *sessClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// countingStore wraps a store, counts calls and can be made to fail.
type countingStore struct {
	session.Store
	gets, puts, touches, deletes int
	getErr                       error
}

func (c *countingStore) Get(ctx context.Context, app, id string) (session.Record, error) {
	c.gets++
	if c.getErr != nil {
		return session.Record{}, c.getErr
	}
	return c.Store.Get(ctx, app, id)
}

func (c *countingStore) Put(ctx context.Context, app, id string, r session.Record) error {
	c.puts++
	return c.Store.Put(ctx, app, id, r)
}

func (c *countingStore) Touch(ctx context.Context, app, id string, e time.Time) error {
	c.touches++
	return c.Store.Touch(ctx, app, id, e)
}

func (c *countingStore) Delete(ctx context.Context, app, id string) error {
	c.deletes++
	return c.Store.Delete(ctx, app, id)
}

type sessOpts struct {
	app      string // default "app"
	noName   bool   // leave AppName empty
	prefix   string
	insecure bool
	store    session.Store
	clk      *sessClock
}

// sessHarness is one application (one Lua state) with a cookie jar, driven
// request by request through the middleware chain.
type sessHarness struct {
	t     *testing.T
	L     *lua.LState
	reg   *Registry
	mem   *session.Memory
	store session.Store
	clk   *sessClock
	app   string
	jar   map[string]string
}

// sessSetup loads script and returns the harness plus the error from loading
// it (some tests want that error).
func sessSetup(t *testing.T, o sessOpts, script string) (*sessHarness, error) {
	t.Helper()
	if o.clk == nil {
		o.clk = newSessClock()
	}
	if o.app == "" {
		o.app = "app"
	}
	h := &sessHarness{t: t, clk: o.clk, app: o.app, jar: map[string]string{}}
	h.mem = session.NewMemory(session.MemoryOptions{SweepEvery: -1, Now: o.clk.Now})
	t.Cleanup(h.mem.Close)
	h.store = o.store
	if h.store == nil {
		h.store = h.mem
	}
	deps := Deps{Sessions: h.store, Clock: o.clk.Now, MountPrefix: o.prefix, InsecureCookies: o.insecure}
	if !o.noName {
		deps.AppName = o.app
	}
	h.L = luavm.New(t.TempDir())
	t.Cleanup(h.L.Close)
	h.L.SetContext(sessCtx)
	h.reg = Install(h.L, deps)
	err := h.L.DoString(script)
	h.reg.Seal()
	return h, err
}

func newSess(t *testing.T, o sessOpts, script string) *sessHarness {
	t.Helper()
	h, err := sessSetup(t, o, script)
	if err != nil {
		t.Fatalf("script failed: %v", err)
	}
	return h
}

// do sends a request for the route registered at path, with the jar's cookies.
func (h *sessHarness) do(path string) (*Response, error) {
	h.t.Helper()
	var fn *lua.LFunction
	for _, r := range h.reg.Routes {
		if r.Pattern == path {
			fn = r.Fn
		}
	}
	if fn == nil {
		h.t.Fatalf("no route %q", path)
	}
	h.L.SetTop(0)
	req := h.L.NewTable()
	req.RawSetString("path", lua.LString(path))
	// Every route in these tests is a GET. (A request without a method counts as
	// unsafe for the CSRF check, so the harness has to say.)
	req.RawSetString("method", lua.LString("GET"))
	ck := h.L.NewTable()
	for k, v := range h.jar {
		ck.RawSetString(k, lua.LString(v))
	}
	req.RawSetString("cookies", ck)
	ret, err := h.reg.Dispatch(h.L, fn, req)
	if err != nil {
		return nil, err
	}
	resp, err := ToResponse(ret)
	if err != nil {
		return nil, err
	}
	for _, line := range resp.Header.Values("Set-Cookie") {
		c, perr := http.ParseSetCookie(line)
		if perr != nil {
			h.t.Fatalf("cannot parse %q: %v", line, perr)
		}
		if c.MaxAge < 0 {
			delete(h.jar, c.Name)
		} else {
			h.jar[c.Name] = c.Value
		}
	}
	return resp, nil
}

func (h *sessHarness) mustDo(path string) *Response {
	h.t.Helper()
	resp, err := h.do(path)
	if err != nil {
		h.t.Fatalf("%s: %v", path, err)
	}
	return resp
}

// body returns the body of a request that must succeed.
func (h *sessHarness) body(path string) string {
	h.t.Helper()
	return string(h.mustDo(path).Body)
}

func (h *sessHarness) mustFailWith(path, want string) {
	h.t.Helper()
	_, err := h.do(path)
	if err == nil {
		h.t.Fatalf("%s: expected an error containing %q", path, want)
	}
	if !strings.Contains(err.Error(), want) {
		h.t.Fatalf("%s: error %q does not contain %q", path, err, want)
	}
}

func (h *sessHarness) setCookies(resp *Response) []*http.Cookie {
	h.t.Helper()
	var out []*http.Cookie
	for _, line := range resp.Header.Values("Set-Cookie") {
		c, err := http.ParseSetCookie(line)
		if err != nil {
			h.t.Fatalf("cannot parse %q: %v", line, err)
		}
		out = append(out, c)
	}
	return out
}

func (h *sessHarness) sid() string { return h.jar["__Host-sid"] }

const sessApp = `
app.use(session.middleware{ idle = 60, absolute = 300 })
app.get("/me", function(req) return req.session.user or "nobody" end)
app.get("/login", function(req) req.session.user = "bob"; return "in" end)
app.get("/renew", function(req) session.renew(req); return "renewed" end)
app.get("/logout", function(req) session.destroy(req); return "out" end)
app.get("/bump", function(req)
	req.session.n = (req.session.n or 0) + 1
	return tostring(req.session.n)
end)
app.get("/plain", function(req) return "ok" end)
`

func TestSessionAnonymousVisitorCostsNothing(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp)
	resp := h.mustDo("/plain")
	if got := resp.Header.Values("Set-Cookie"); len(got) != 0 {
		t.Fatalf("Set-Cookie on an anonymous request: %q", got)
	}
	if h.body("/me") != "nobody" {
		t.Fatal("anonymous /me")
	}
	if h.mem.Len() != 0 {
		t.Fatalf("store has %d sessions", h.mem.Len())
	}
}

func TestSessionLoginFlow(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp)
	resp := h.mustDo("/login")
	cookies := h.setCookies(resp)
	if len(cookies) != 1 {
		t.Fatalf("cookies = %v", cookies)
	}
	c := cookies[0]
	if c.Name != "__Host-sid" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
		t.Errorf("cookie attributes: %+v", c)
	}
	if c.MaxAge != 0 || !c.Expires.IsZero() {
		t.Errorf("the session cookie must not carry a lifetime: %+v", c)
	}
	if !validSessionID(c.Value) {
		t.Errorf("id %q is not a 43-character base64url value", c.Value)
	}
	if got := resp.Header.Get("Cache-Control"); got != "private" {
		t.Errorf("Cache-Control = %q", got)
	}
	if h.mem.Len() != 1 {
		t.Fatalf("store has %d sessions", h.mem.Len())
	}

	// The next request sees the data and sends no cookie.
	resp = h.mustDo("/me")
	if string(resp.Body) != "bob" {
		t.Fatalf("/me = %q", resp.Body)
	}
	if got := resp.Header.Values("Set-Cookie"); len(got) != 0 {
		t.Errorf("an unchanged request set cookies: %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "" {
		t.Errorf("Cache-Control = %q on a response without a session cookie", got)
	}
}

func TestSessionIDsAreOpaqueAndFresh(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp)
	h.mustDo("/login")
	id1 := h.sid()
	rec, err := h.mem.Get(sessCtx, "app", id1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rec.Data), id1) {
		t.Error("the stored data contains the session id")
	}
	if got, want := string(rec.Data), `{"v":1,"d":{"user":"bob"}}`; got != want {
		t.Errorf("stored envelope = %s, want %s", got, want)
	}
	h.jar = map[string]string{}
	h.mustDo("/login")
	if id2 := h.sid(); id2 == id1 || !validSessionID(id2) {
		t.Errorf("second id %q", id2)
	}
}

func TestSessionFixationIsRefused(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp)
	planted := strings.Repeat("A", sessionIDLen)
	h.jar["__Host-sid"] = planted
	h.mustDo("/login")
	if h.sid() == planted {
		t.Fatal("the server adopted an id chosen by the client")
	}
	if _, err := h.mem.Get(sessCtx, "app", planted); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("a session exists under the planted id: %v", err)
	}
	if h.body("/me") != "bob" {
		t.Fatal("login did not stick")
	}
}

func TestSessionRenewRotatesTheID(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp)
	h.mustDo("/login")
	old := h.sid()
	h.mustDo("/bump")

	resp := h.mustDo("/renew")
	cookies := h.setCookies(resp)
	if len(cookies) != 1 || cookies[0].Value == old {
		t.Fatalf("renew did not issue a new id: %v", cookies)
	}
	if _, err := h.mem.Get(sessCtx, "app", old); !errors.Is(err, session.ErrNotFound) {
		t.Errorf("the old id still works: %v", err)
	}
	if h.mem.Len() != 1 {
		t.Errorf("store has %d sessions", h.mem.Len())
	}
	// Data and creation time carry over.
	if h.body("/me") != "bob" || h.body("/bump") != "2" {
		t.Error("data lost in renew")
	}

	// The old id, replayed, is a visitor without a session.
	h.jar["__Host-sid"] = old
	if h.body("/me") != "nobody" {
		t.Error("the old id still logs in")
	}
}

func TestSessionRenewWithoutASessionDoesNothing(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp)
	resp := h.mustDo("/renew")
	if got := resp.Header.Values("Set-Cookie"); len(got) != 0 || h.mem.Len() != 0 {
		t.Fatalf("cookies %q, sessions %d", got, h.mem.Len())
	}
}

func TestSessionDestroy(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp)
	h.mustDo("/login")
	old := h.sid()

	resp := h.mustDo("/logout")
	cookies := h.setCookies(resp)
	if len(cookies) != 1 || cookies[0].Name != "__Host-sid" || cookies[0].MaxAge != -1 || !cookies[0].Secure || cookies[0].Path != "/" {
		t.Fatalf("logout cookie: %v", cookies)
	}
	if h.mem.Len() != 0 {
		t.Errorf("store has %d sessions", h.mem.Len())
	}
	if _, ok := h.jar["__Host-sid"]; ok {
		t.Error("the cookie is still in the jar")
	}
	h.jar["__Host-sid"] = old
	if h.body("/me") != "nobody" {
		t.Error("a replayed cookie still logs in")
	}
}

func TestSessionDestroyDiscardsWritesAndNeedsNoSession(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp+`
app.get("/dw", function(req) req.session.x = 1; session.destroy(req); return "ok" end)
`)
	resp := h.mustDo("/dw")
	if got := resp.Header.Values("Set-Cookie"); len(got) != 0 || h.mem.Len() != 0 {
		t.Fatalf("cookies %q, sessions %d", got, h.mem.Len())
	}
	if got := h.mustDo("/logout").Header.Values("Set-Cookie"); len(got) != 0 {
		t.Fatalf("logging out of nothing set cookies: %q", got)
	}
}

func TestSessionBadCookiesAreIgnoredAndCleared(t *testing.T) {
	cs := &countingStore{}
	h := newSess(t, sessOpts{store: cs}, sessApp)
	cs.Store = h.mem
	h.mustDo("/login")
	good := h.sid()

	bad := map[string]string{
		"empty":          "",
		"too short":      "abc",
		"too long":       good + "x",
		"bad character":  good[:42] + "=",
		"space":          good[:42] + " ",
		"unknown id":     strings.Repeat("B", sessionIDLen),
		"flipped (misc)": strings.Repeat("-", sessionIDLen),
	}
	for name, value := range bad {
		h.jar["__Host-sid"] = value
		getsBefore := cs.gets
		resp := h.mustDo("/me")
		if string(resp.Body) != "nobody" {
			t.Errorf("%s: /me = %q", name, resp.Body)
		}
		cookies := h.setCookies(resp)
		if len(cookies) != 1 || cookies[0].MaxAge != -1 {
			t.Errorf("%s: the bad cookie was not cleared: %v", name, cookies)
		}
		// Only well-formed ids reach the store.
		wantGets := 0
		if validSessionID(value) {
			wantGets = 1
		}
		if cs.gets-getsBefore != wantGets {
			t.Errorf("%s: store lookups = %d, want %d", name, cs.gets-getsBefore, wantGets)
		}
	}
	if h.mem.Len() != 1 {
		t.Errorf("the real session was disturbed: %d sessions", h.mem.Len())
	}
	h.jar["__Host-sid"] = good
	if h.body("/me") != "bob" {
		t.Error("the real session no longer works")
	}
}

func TestSessionExpiry(t *testing.T) {
	// idle = 60 s, absolute = 300 s
	h := newSess(t, sessOpts{}, sessApp)
	h.mustDo("/login")
	for i := 1; i <= 5; i++ { // every 50 s, up to t = 250 s: the idle timeout keeps sliding
		h.clk.Advance(50 * time.Second)
		if got := h.body("/me"); got != "bob" {
			t.Fatalf("t = %d s: /me = %q", i*50, got)
		}
	}
	h.clk.Advance(50 * time.Second) // t = 300 s: the absolute limit
	if got := h.body("/me"); got != "nobody" {
		t.Fatalf("after the absolute limit /me = %q", got)
	}
	if h.mem.Len() != 0 {
		t.Errorf("the expired session is still stored")
	}

	// Idle expiry.
	h.mustDo("/login")
	h.clk.Advance(61 * time.Second)
	if got := h.body("/me"); got != "nobody" {
		t.Fatalf("after the idle timeout /me = %q", got)
	}
}

func TestSessionAbsoluteLimitHoldsWhenTheOperatorShortensIt(t *testing.T) {
	clk := newSessClock()
	h := newSess(t, sessOpts{clk: clk}, `
app.use(session.middleware{ idle = 100, absolute = 100 })
app.get("/login", function(req) req.session.user = "bob"; return "in" end)
app.get("/me", function(req) return req.session.user or "nobody" end)
`)
	h.mustDo("/login")
	// Same store, same clock, but a new load with a shorter absolute limit.
	h2, err := sessSetup(t, sessOpts{clk: clk, store: h.mem}, `
app.use(session.middleware{ idle = 10, absolute = 10 })
app.get("/me", function(req) return req.session.user or "nobody" end)
`)
	if err != nil {
		t.Fatal(err)
	}
	h2.jar["__Host-sid"] = h.sid()
	clk.Advance(20 * time.Second)
	if got := h2.body("/me"); got != "nobody" {
		t.Fatalf("/me = %q after the shortened absolute limit", got)
	}
}

func TestSessionsOfDifferentApplicationsAreSeparate(t *testing.T) {
	clk := newSessClock()
	a := newSess(t, sessOpts{app: "shop", clk: clk}, sessApp)
	b, err := sessSetup(t, sessOpts{app: "blog", clk: clk, store: a.mem}, sessApp)
	if err != nil {
		t.Fatal(err)
	}
	a.mustDo("/login")
	b.jar["__Host-sid"] = a.sid() // the cookie of one application shown to another
	if got := b.body("/me"); got != "nobody" {
		t.Fatalf("blog accepted a shop session: %q", got)
	}
	if got := a.body("/me"); got != "bob" {
		t.Fatalf("shop lost its own session: %q", got)
	}
}

func TestSessionUnchangedRequestsWriteNothing(t *testing.T) {
	cs := &countingStore{}
	h := newSess(t, sessOpts{store: cs}, sessApp)
	cs.Store = h.mem
	h.mustDo("/login")
	if cs.puts != 1 {
		t.Fatalf("puts after login = %d", cs.puts)
	}
	for i := 0; i < 3; i++ {
		h.mustDo("/me")
	}
	if cs.puts != 1 || cs.touches != 3 || cs.deletes != 0 {
		t.Errorf("puts %d touches %d deletes %d", cs.puts, cs.touches, cs.deletes)
	}
	// An anonymous request makes no store call at all.
	h.jar = map[string]string{}
	before := cs.gets + cs.puts + cs.touches + cs.deletes
	h.mustDo("/me")
	if after := cs.gets + cs.puts + cs.touches + cs.deletes; after != before {
		t.Errorf("an anonymous request made %d store calls", after-before)
	}
}

func TestSessionChangeKeepsIDAndCreationTime(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp)
	h.mustDo("/login")
	id := h.sid()
	first, err := h.mem.Get(sessCtx, "app", id)
	if err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(10 * time.Second)
	resp := h.mustDo("/bump")
	if got := resp.Header.Values("Set-Cookie"); len(got) != 0 {
		t.Errorf("a change to an existing session set cookies: %q", got)
	}
	again, err := h.mem.Get(sessCtx, "app", id)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Created.Equal(first.Created) {
		t.Errorf("creation time moved: %v -> %v", first.Created, again.Created)
	}
	if string(again.Data) == string(first.Data) {
		t.Error("the change was not saved")
	}
}

func TestSessionReplacingTheWholeTable(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp+`
app.get("/replace", function(req) req.session = { a = 1 }; return "ok" end)
app.get("/geta", function(req) return tostring(req.session.a) end)
app.get("/nil", function(req) req.session = nil; return "ok" end)
app.get("/str", function(req) req.session = "x"; return "ok" end)
`)
	h.mustDo("/replace")
	if got := h.body("/geta"); got != "1" {
		t.Fatalf("a = %q", got)
	}
	h.mustFailWith("/nil", "req.session must be a table")
	h.mustFailWith("/str", "req.session must be a table")
	if got := h.body("/geta"); got != "1" {
		t.Fatalf("a failed request changed the session: %q", got)
	}
}

func TestSessionRefusesBadData(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp+`
app.get("/fn", function(req) req.session.f = function() end; return "ok" end)
app.get("/list", function(req) req.session = { "a", "b" }; return "ok" end)
app.get("/nan", function(req) req.session.n = 0/0; return "ok" end)
app.get("/deep8", function(req)
	local t = req.session
	for i = 1, 7 do t.n = {}; t = t.n end
	return "ok"
end)
app.get("/deep9", function(req)
	local t = req.session
	for i = 1, 8 do t.n = {}; t = t.n end
	return "ok"
end)
app.get("/big", function(req) req.session.big = string.rep("x", 17000); return "ok" end)
app.get("/cycle", function(req) req.session.me = req.session; return "ok" end)
`)
	h.mustFailWith("/fn", "unsupported type")
	h.mustFailWith("/list", "string keys")
	h.mustFailWith("/nan", "NaN")
	h.mustFailWith("/deep9", "nested deeper than 8")
	h.mustFailWith("/big", "larger than 16384 bytes")
	h.mustFailWith("/cycle", "nested too deeply")
	if h.mem.Len() != 0 {
		t.Fatalf("a refused write left %d sessions behind", h.mem.Len())
	}
	h.mustDo("/deep8") // exactly at the limit
	if h.mem.Len() != 1 {
		t.Fatalf("a session at the depth limit was not saved")
	}
}

func TestSessionNothingIsSavedWhenTheHandlerFails(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp+`
app.get("/boom", function(req) req.session.user = "mallory"; error("boom") end)
app.get("/boom_destroy", function(req) session.destroy(req); error("boom") end)
`)
	h.mustFailWith("/boom", "boom")
	if h.mem.Len() != 0 {
		t.Fatalf("an anonymous failing request created %d sessions", h.mem.Len())
	}

	h.mustDo("/login")
	h.mustFailWith("/boom", "boom")
	if got := h.body("/me"); got != "bob" {
		t.Fatalf("a failing request changed the session: %q", got)
	}
	h.mustFailWith("/boom_destroy", "boom")
	if got := h.body("/me"); got != "bob" {
		t.Fatalf("a failing request destroyed the session: %q", got)
	}
}

func TestSessionLeavesAnExistingCacheControlAlone(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp+`
app.get("/cc", function(req)
	req.session.user = "x"
	return res.header(res.text("ok"), "Cache-Control", "no-store")
end)
`)
	resp := h.mustDo("/cc")
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
}

func TestSessionCookieNamesAndScope(t *testing.T) {
	// Under a prefix: __Secure- name, Path = the prefix.
	h := newSess(t, sessOpts{prefix: "/blog"}, sessApp)
	cookies := h.setCookies(h.mustDo("/login"))
	if len(cookies) != 1 || cookies[0].Name != "__Secure-sid" || cookies[0].Path != "/blog" || !cookies[0].Secure {
		t.Fatalf("prefix mount cookie: %v", cookies)
	}
	if h.jar["__Secure-sid"] == "" || h.body("/me") != "bob" {
		t.Fatal("session under a prefix does not work")
	}
	cookies = h.setCookies(h.mustDo("/logout"))
	if len(cookies) != 1 || cookies[0].Name != "__Secure-sid" || cookies[0].Path != "/blog" || cookies[0].MaxAge != -1 {
		t.Fatalf("prefix mount logout cookie: %v", cookies)
	}

	// Insecure development mode: plain name, no Secure.
	h = newSess(t, sessOpts{insecure: true}, sessApp)
	cookies = h.setCookies(h.mustDo("/login"))
	if len(cookies) != 1 || cookies[0].Name != "sid" || cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("insecure mode cookie: %v", cookies)
	}
	if h.body("/me") != "bob" {
		t.Fatal("insecure mode session does not work")
	}
}

func TestSessionStoreFailureIsGeneric(t *testing.T) {
	cs := &countingStore{}
	h := newSess(t, sessOpts{store: cs}, sessApp)
	cs.Store = h.mem
	cs.getErr = errors.New("connection to db at 10.0.0.5 as root with password hunter2 failed")
	h.jar["__Host-sid"] = strings.Repeat("C", sessionIDLen)
	_, err := h.do("/me")
	if err == nil {
		t.Fatal("a store failure was swallowed")
	}
	if !strings.Contains(err.Error(), "store failure") || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("error = %v", err)
	}
}

func TestSessionOptionsAreValidated(t *testing.T) {
	cases := map[string]string{
		`session.middleware{ idle = 0 }`:                  "idle must be a whole number",
		`session.middleware{ idle = 1.5 }`:                "idle must be a whole number",
		`session.middleware{ idle = "60" }`:               "idle must be a whole number",
		`session.middleware{ absolute = 31536001 }`:       "absolute must be a whole number",
		`session.middleware{ absolute = 0/0 }`:            "absolute must be a whole number",
		`session.middleware{ bogus = 1 }`:                 "unknown option",
		`session.middleware{ "positional" }`:              "option names must be strings",
		`session.middleware{ idle = 100, absolute = 50 }`: "idle must not exceed absolute",
		`session.middleware{ idle = 100000000 }`:          "idle must be a whole number",
		`session.middleware("strict")`:                    "table expected",
		`session.middleware{}; session.middleware{}`:      "already registered",
		`session.middleware{ idle = 8 * 86400 }`:          "idle must not exceed absolute",
	}
	for script, want := range cases {
		_, err := sessSetup(t, sessOpts{}, script)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want one containing %q", script, err, want)
		}
	}
	for _, ok := range []string{`session.middleware{}`, `session.middleware()`, `session.middleware{ idle = 1, absolute = 1 }`, `session.middleware{ absolute = 31536000, idle = 31536000 }`} {
		if _, err := sessSetup(t, sessOpts{}, ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
}

func TestSessionMiddlewareNeedsANameAndTheLoadingPhase(t *testing.T) {
	if _, err := sessSetup(t, sessOpts{noName: true}, `session.middleware{}`); err == nil || !strings.Contains(err.Error(), "no name") {
		t.Errorf("without a name: %v", err)
	}
	h := newSess(t, sessOpts{}, sessApp)
	if err := h.L.DoString(`session.middleware{}`); err == nil || !strings.Contains(err.Error(), "while the application is loading") {
		t.Errorf("after loading: %v", err)
	}
}

func TestSessionRenewAndDestroyNeedTheMiddleware(t *testing.T) {
	h := newSess(t, sessOpts{}, sessApp+`
app.get("/other", function(req) session.renew({}); return "ok" end)
`)
	if err := h.L.DoString(`session.renew({})`); err == nil || !strings.Contains(err.Error(), "not active") {
		t.Errorf("renew outside a request: %v", err)
	}
	if err := h.L.DoString(`session.destroy({})`); err == nil || !strings.Contains(err.Error(), "not active") {
		t.Errorf("destroy outside a request: %v", err)
	}
	h.mustFailWith("/other", "not active")

	// An application without the middleware has the functions but no active request.
	h2 := newSess(t, sessOpts{}, `app.get("/x", function(req) session.destroy(req); return "ok" end)`)
	h2.mustFailWith("/x", "not active")
	if h2.mem.Len() != 0 {
		t.Error("something was stored")
	}
}
