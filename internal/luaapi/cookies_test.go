package luaapi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/luavm"
)

func newCookieState(t *testing.T, d luaapi.Deps) *lua.LState {
	t.Helper()
	L := luavm.New(t.TempDir())
	luaapi.Install(L, d)
	L.SetContext(context.Background())
	t.Cleanup(L.Close)
	return L
}

// setCookieLines evaluates a Lua expression that yields a response and returns
// its raw Set-Cookie lines.
func setCookieLines(t *testing.T, L *lua.LState, expr string) []string {
	t.Helper()
	resp, err := luaapi.ToResponse(eval(t, L, expr))
	if err != nil {
		t.Fatal(err)
	}
	return resp.Header.Values("Set-Cookie")
}

func parsedCookie(t *testing.T, line string) *http.Cookie {
	t.Helper()
	c, err := http.ParseSetCookie(line)
	if err != nil {
		t.Fatalf("cannot parse %q: %v", line, err)
	}
	return c
}

func TestCookieDefaults(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	lines := setCookieLines(t, L, `res.cookie(res.text("x"), "theme", "dark")`)
	if len(lines) != 1 {
		t.Fatalf("Set-Cookie lines = %q", lines)
	}
	c := parsedCookie(t, lines[0])
	if c.Name != "theme" || c.Value != "dark" {
		t.Errorf("cookie = %s=%s", c.Name, c.Value)
	}
	if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
		t.Errorf("attributes: secure=%v httponly=%v samesite=%v path=%q", c.Secure, c.HttpOnly, c.SameSite, c.Path)
	}
	if c.MaxAge != 0 || !c.Expires.IsZero() {
		t.Errorf("default is a session cookie, got max-age %d expires %v", c.MaxAge, c.Expires)
	}
	if strings.Contains(strings.ToLower(lines[0]), "domain") {
		t.Errorf("Domain must never be sent: %q", lines[0])
	}
}

func TestCookiePathFollowsMountPrefix(t *testing.T) {
	for prefix, want := range map[string]string{"": "/", "/": "/", "/blog": "/blog", "/blog/": "/blog", "/a/b": "/a/b"} {
		L := newCookieState(t, luaapi.Deps{MountPrefix: prefix})
		lines := setCookieLines(t, L, `res.cookie(res.text("x"), "a", "1")`)
		if got := parsedCookie(t, lines[0]).Path; got != want {
			t.Errorf("prefix %q: Path = %q, want %q", prefix, got, want)
		}
	}
}

func TestCookieOptions(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	c := parsedCookie(t, setCookieLines(t, L,
		`res.cookie(res.text("x"), "a", "1", { http_only = false, same_site = "strict", max_age = 3600 })`)[0])
	if c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.MaxAge != 3600 {
		t.Errorf("options not applied: httponly=%v samesite=%v maxage=%d", c.HttpOnly, c.SameSite, c.MaxAge)
	}
	if !c.Secure {
		t.Error("Secure must stay on whatever the options say")
	}
	c = parsedCookie(t, setCookieLines(t, L, `res.cookie(res.text("x"), "a", "1", { same_site = "lax", max_age = 31536000 })`)[0])
	if c.SameSite != http.SameSiteLaxMode || c.MaxAge != 31536000 {
		t.Errorf("lax / one year: samesite=%v maxage=%d", c.SameSite, c.MaxAge)
	}
	// An empty value and an empty options table are fine.
	parsedCookie(t, setCookieLines(t, L, `res.cookie(res.text("x"), "a", "", {})`)[0])
}

func TestCookieRefusesOptionsAppsMayNotSet(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	mustFail(t, L, `return res.cookie(res.text("x"), "a", "1", { domain = "example.com" })`, "cannot be set by applications")
	mustFail(t, L, `return res.cookie(res.text("x"), "a", "1", { path = "/" })`, "cannot be set by applications")
	mustFail(t, L, `return res.cookie(res.text("x"), "a", "1", { secure = false })`, "cannot be set by applications")
	mustFail(t, L, `return res.cookie(res.text("x"), "a", "1", { same_site = "none" })`, "SameSite=None is not allowed")
	mustFail(t, L, `return res.cookie(res.text("x"), "a", "1", { same_site = "bogus" })`, "same_site must be")
	mustFail(t, L, `return res.cookie(res.text("x"), "a", "1", { same_site = true })`, "same_site must be")
	// A misspelled option must be loud: "httponly = false" silently ignored would hide a mistake.
	mustFail(t, L, `return res.cookie(res.text("x"), "a", "1", { httponly = false })`, "unknown option")
	mustFail(t, L, `return res.cookie(res.text("x"), "a", "1", { "positional" })`, "option names must be strings")
	mustFail(t, L, `return res.cookie(res.text("x"), "a", "1", { http_only = "no" })`, "http_only must be")
	mustFail(t, L, `return res.cookie(res.text("x"), "a", "1", "strict")`, "table expected")
}

func TestCookieMaxAgeBounds(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	for _, bad := range []string{"0", "-1", "1.5", "31536001", "0/0", "1/0", `"3600"`, "true"} {
		mustFail(t, L, fmt.Sprintf(`return res.cookie(res.text("x"), "a", "1", { max_age = %s })`, bad), "max_age must be")
	}
}

func TestCookieNameValidation(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	for _, name := range []string{`""`, `"a b"`, `"a;b"`, `"a=b"`, `"a,b"`, `"a\r\nSet-Cookie: x"`, `"na\0me"`, `"é"`, `'a"b'`, `"a(b)"`, `"` + strings.Repeat("n", 65) + `"`} {
		mustFail(t, L, fmt.Sprintf(`return res.cookie(res.text("x"), %s, "1")`, name), "invalid cookie name")
		mustFail(t, L, fmt.Sprintf(`return res.cookie_delete(res.text("x"), %s)`, name), "invalid cookie name")
	}
	// Token characters and the longest allowed name are accepted.
	for _, name := range []string{`"sid"`, `"a-b_c.d"`, `"A1!#$%&'*+^|~"`, `"` + strings.Repeat("n", 64) + `"`} {
		if got := setCookieLines(t, L, fmt.Sprintf(`res.cookie(res.text("x"), %s, "1")`, name)); len(got) != 1 {
			t.Errorf("name %s: Set-Cookie lines = %q", name, got)
		}
	}
}

func TestCookieValueValidation(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	bad := []string{`"a b"`, `"a;b"`, `"a,b"`, `'a"b'`, `"a\\b"`, `"a\r\nSet-Cookie: pwn=1"`, `"a\nb"`, `"a\0b"`, `"a\127b"`, `"é"`, `"\t"`}
	for _, v := range bad {
		mustFail(t, L, fmt.Sprintf(`return res.cookie(res.text("x"), "a", %s)`, v), "invalid cookie value")
	}
	for _, v := range []string{`"abc123"`, `"a=b"`, `"a.b-c_d~e"`, `"%41%42"`, `"eyJhIjoxfQ"`} {
		if got := setCookieLines(t, L, fmt.Sprintf(`res.cookie(res.text("x"), "a", %s)`, v)); len(got) != 1 {
			t.Errorf("value %s refused: %q", v, got)
		}
	}
}

func TestCookieSizeLimit(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	// name + value may total 4096 bytes.
	ok := strings.Repeat("v", 4095)
	if got := setCookieLines(t, L, fmt.Sprintf(`res.cookie(res.text("x"), "a", %q)`, ok)); len(got) != 1 {
		t.Errorf("4096 bytes should fit: %d lines", len(got))
	}
	mustFail(t, L, fmt.Sprintf(`return res.cookie(res.text("x"), "a", %q)`, ok+"v"), "larger than 4096")
}

func TestCookieSameNameReplacesAndCountIsLimited(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	lines := setCookieLines(t, L, `(function()
		local r = res.text("x")
		res.cookie(r, "a", "1")
		res.cookie(r, "ab", "keep")   -- "ab" must not be mistaken for "a"
		res.cookie(r, "a", "2")
		return r
	end)()`)
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %q", lines)
	}
	if v := parsedCookie(t, lines[0]); v.Name != "a" || v.Value != "2" {
		t.Errorf("first cookie = %s=%s, want a=2", v.Name, v.Value)
	}
	if v := parsedCookie(t, lines[1]); v.Name != "ab" || v.Value != "keep" {
		t.Errorf("second cookie = %s=%s", v.Name, v.Value)
	}

	// Ten distinct names fit, an eleventh does not, and replacing at the limit is fine.
	lines = setCookieLines(t, L, `(function()
		local r = res.text("x")
		for i = 1, 10 do res.cookie(r, "c" .. i, "v") end
		res.cookie(r, "c10", "again")
		return r
	end)()`)
	if len(lines) != 10 {
		t.Errorf("expected 10 lines, got %d", len(lines))
	}
	mustFail(t, L, `local r = res.text("x"); for i = 1, 11 do res.cookie(r, "c" .. i, "v") end; return r`, "at most 10 cookies")
}

func TestCookieDelete(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{MountPrefix: "/blog"})
	lines := setCookieLines(t, L, `(function()
		local r = res.text("x")
		res.cookie(r, "sid", "abc")
		res.cookie_delete(r, "sid")      -- replaces the line above
		return r
	end)()`)
	if len(lines) != 1 {
		t.Fatalf("lines = %q", lines)
	}
	c := parsedCookie(t, lines[0])
	if c.Name != "sid" || c.Value != "" || c.MaxAge != -1 || c.Expires.Unix() != 0 {
		t.Errorf("delete cookie: %+v", c)
	}
	// It must match the cookie it removes: same path, still Secure.
	if c.Path != "/blog" || !c.Secure {
		t.Errorf("path=%q secure=%v", c.Path, c.Secure)
	}
}

func TestCookiePrefixRules(t *testing.T) {
	root := newCookieState(t, luaapi.Deps{})
	for _, name := range []string{"__Host-sid", "__Secure-sid", "__host-sid", "__SECURE-sid"} {
		if got := setCookieLines(t, root, fmt.Sprintf(`res.cookie(res.text("x"), %q, "1")`, name)); len(got) != 1 {
			t.Errorf("%s should work at the root mount", name)
		}
	}
	// __Host- needs Path=/, so it is refused for an application on a prefix.
	// The check is case-insensitive: browsers differ on that, so be strict.
	sub := newCookieState(t, luaapi.Deps{MountPrefix: "/blog"})
	for _, name := range []string{"__Host-sid", "__host-sid", "__HOST-sid"} {
		mustFail(t, sub, fmt.Sprintf(`return res.cookie(res.text("x"), %q, "1")`, name), "mounted at the root")
	}
	if got := setCookieLines(t, sub, `res.cookie(res.text("x"), "__Secure-sid", "1")`); len(got) != 1 {
		t.Error("__Secure- is fine on a prefix mount")
	}
}

func TestInsecureCookiesModeDropsSecureAndPrefixedNames(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{InsecureCookies: true})
	c := parsedCookie(t, setCookieLines(t, L, `res.cookie(res.text("x"), "a", "1")`)[0])
	if c.Secure {
		t.Error("Secure should be off in insecure mode")
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Error("the other defaults stay")
	}
	mustFail(t, L, `return res.cookie(res.text("x"), "__Host-sid", "1")`, "need Secure cookies")
	mustFail(t, L, `return res.cookie(res.text("x"), "__Secure-sid", "1")`, "need Secure cookies")
	c = parsedCookie(t, setCookieLines(t, L, `res.cookie_delete(res.text("x"), "a")`)[0])
	if c.Secure {
		t.Error("a deleting cookie matches the one it removes")
	}
}

func TestCookieNeedsAResponse(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	mustFail(t, L, `return res.cookie("not a response", "a", "1")`, "userdata expected")
	mustFail(t, L, `return res.cookie(nil, "a", "1")`, "userdata expected")
	mustFail(t, L, `return res.cookie(html.p("x"), "a", "1")`, "response expected")
}

func TestSetCookieStaysForbiddenInRawHeaders(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	mustFail(t, L, `return res.header(res.text("x"), "Set-Cookie", "a=b")`, "cannot be set")
	mustFail(t, L, `return res.header(res.text("x"), "set-cookie", "a=b")`, "cannot be set")
}

func requestWithCookies(t *testing.T, L *lua.LState, cookieHeaders ...string) *lua.LTable {
	t.Helper()
	r := httptest.NewRequest("GET", "/", nil)
	for _, h := range cookieHeaders {
		r.Header.Add("Cookie", h)
	}
	return luaapi.BuildRequest(L, r, nil, nil)
}

func TestRequestCookies(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	req := requestWithCookies(t, L, `sid=abc123; theme=dark; empty=`, `extra="quoted"`)
	L.SetGlobal("req", req)
	doLua(t, L, `
		assert(type(req.cookies) == "table")
		assert(req.cookies.sid == "abc123", tostring(req.cookies.sid))
		assert(req.cookies.theme == "dark")
		assert(req.cookies.empty == "", "empty value is kept")
		assert(req.cookies.extra == "quoted", "quotes are stripped by the parser")
		assert(req.cookies.missing == nil)
	`)
}

func TestRequestCookiesAbsentIsAnEmptyTable(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	L.SetGlobal("req", requestWithCookies(t, L))
	doLua(t, L, `
		assert(type(req.cookies) == "table" and next(req.cookies) == nil)
	`)
}

// A repeated name keeps its first value: that is what a browser sends first
// (the most specific path), and a later duplicate must not override it.
func TestRequestCookiesRepeatedNameKeepsFirst(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	L.SetGlobal("req", requestWithCookies(t, L, `sid=first; sid=second`))
	doLua(t, L, `assert(req.cookies.sid == "first", req.cookies.sid)`)
}

func TestRequestCookiesAreBounded(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	var parts []string
	for i := 0; i < 80; i++ {
		parts = append(parts, fmt.Sprintf("c%d=v", i))
	}
	L.SetGlobal("req", requestWithCookies(t, L, strings.Join(parts, "; ")))
	doLua(t, L, `
		local n = 0
		for _ in pairs(req.cookies) do n = n + 1 end
		assert(n == 50, "read " .. n .. " cookies")
		assert(req.cookies.c0 == "v" and req.cookies.c49 == "v" and req.cookies.c50 == nil)
	`)
}

func TestRequestCookiesSkipMalformedPairs(t *testing.T) {
	L := newCookieState(t, luaapi.Deps{})
	L.SetGlobal("req", requestWithCookies(t, L, `good=1; no equals sign; bad name=2; also=ok`))
	doLua(t, L, `
		assert(req.cookies.good == "1" and req.cookies.also == "ok")
		assert(req.cookies["bad name"] == nil)
	`)
}
