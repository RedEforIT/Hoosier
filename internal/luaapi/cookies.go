package luaapi

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	lua "github.com/yuin/gopher-lua"
)

const (
	maxCookieNameLen   = 64
	maxCookieSize      = 4096 // name plus value, the smallest limit browsers enforce
	maxResponseCookies = 10   // distinct cookies one response may set
	maxRequestCookies  = 50   // cookies exposed in req.cookies
	maxCookieMaxAge    = 365 * 24 * 3600
)

// cookiePolicy is everything about cookies that the runtime decides and the
// application cannot change.
type cookiePolicy struct {
	path     string // the application's mount prefix; "/" when mounted at the root
	insecure bool   // operator opted out of Secure (development only)
}

// newCookiePolicy normalizes the mount prefix: no prefix or "/" is the root,
// otherwise a leading slash and no trailing one.
func newCookiePolicy(prefix string, insecure bool) cookiePolicy {
	p := "/" + strings.Trim(prefix, "/")
	return cookiePolicy{path: p, insecure: insecure}
}

// validCookieName reports whether s is an HTTP token of a sensible length.
func validCookieName(s string) bool {
	if s == "" || len(s) > maxCookieNameLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// validCookieValue allows the RFC 6265 cookie-octets: printable ASCII except
// space, double quote, comma, semicolon and backslash. Applications that need
// more encode the value themselves (base64, JSON plus url encoding).
func validCookieValue(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x21 || c > 0x7e || c == '"' || c == ',' || c == ';' || c == '\\' {
			return false
		}
	}
	return true
}

// checkName validates a cookie name argument, including the prefix rules.
func (p cookiePolicy) checkName(L *lua.LState, idx int) string {
	name := L.CheckString(idx)
	if !validCookieName(name) {
		L.ArgError(idx, fmt.Sprintf("invalid cookie name (letters, digits and !#$%%&'*+-.^_`|~, at most %d bytes)", maxCookieNameLen))
	}
	lower := strings.ToLower(name)
	switch {
	case strings.HasPrefix(lower, "__host-"):
		if p.insecure || p.path != "/" {
			L.ArgError(idx, "cookie names starting with __Host- need Secure cookies and an application mounted at the root")
		}
	case strings.HasPrefix(lower, "__secure-"):
		if p.insecure {
			L.ArgError(idx, "cookie names starting with __Secure- need Secure cookies")
		}
	}
	return name
}

type cookieOpts struct {
	httpOnly bool
	sameSite http.SameSite
	maxAge   int // seconds; 0 means a session cookie
}

// parseOpts reads the optional options table at idx. Unknown keys are errors,
// because a misspelled security option that is silently ignored is worse than
// a loud failure.
func (p cookiePolicy) parseOpts(L *lua.LState, idx int) cookieOpts {
	o := cookieOpts{httpOnly: true, sameSite: http.SameSiteLaxMode}
	if L.Get(idx) == lua.LNil {
		return o
	}
	tbl := L.CheckTable(idx)
	tbl.ForEach(func(k, v lua.LValue) {
		key, ok := k.(lua.LString)
		if !ok {
			L.ArgError(idx, "option names must be strings")
		}
		switch string(key) {
		case "http_only":
			b, ok := v.(lua.LBool)
			if !ok {
				L.ArgError(idx, "http_only must be true or false")
			}
			o.httpOnly = bool(b)
		case "same_site":
			s, _ := v.(lua.LString)
			switch string(s) {
			case "lax":
				o.sameSite = http.SameSiteLaxMode
			case "strict":
				o.sameSite = http.SameSiteStrictMode
			case "none":
				L.ArgError(idx, "SameSite=None is not allowed")
			default:
				L.ArgError(idx, `same_site must be "lax" or "strict"`)
			}
		case "max_age":
			n, ok := v.(lua.LNumber)
			if !ok || float64(n) != float64(int(n)) || n < 1 || n > maxCookieMaxAge {
				L.ArgError(idx, fmt.Sprintf("max_age must be a whole number of seconds between 1 and %d", maxCookieMaxAge))
			}
			o.maxAge = int(n)
		case "domain", "path", "secure":
			L.ArgError(idx, fmt.Sprintf("option %q cannot be set by applications", string(key)))
		default:
			L.ArgError(idx, fmt.Sprintf("unknown option %q", string(key)))
		}
	})
	return o
}

// response reads argument 1 as a response object.
func cookieResponse(L *lua.LState) (*lua.LUserData, *Response) {
	ud := L.CheckUserData(1)
	r, ok := ud.Value.(*Response)
	if !ok {
		L.ArgError(1, "response expected")
	}
	return ud, r
}

// put adds the cookie's Set-Cookie line to r, replacing an earlier line for the
// same name, and enforces the per-response limit.
func putCookie(L *lua.LState, r *Response, c *http.Cookie) {
	line := c.String()
	if line == "" {
		L.RaiseError("cookie could not be built")
	}
	const key = "Set-Cookie"
	lines := r.Header[key]
	prefix := c.Name + "="
	for i, l := range lines {
		if strings.HasPrefix(l, prefix) {
			lines[i] = line
			return
		}
	}
	if len(lines) >= maxResponseCookies {
		L.RaiseError("a response can set at most %d cookies", maxResponseCookies)
	}
	r.Header[key] = append(lines, line)
}

// res.cookie(resp, name, value [, opts]) -> resp
//
// opts: http_only (default true), same_site ("lax" default, or "strict"),
// max_age (seconds, default: a session cookie). Secure is always set, Domain is
// never set, and Path is the application's mount prefix.
func (p cookiePolicy) resCookie(L *lua.LState) int {
	ud, r := cookieResponse(L)
	name := p.checkName(L, 2)
	value := L.CheckString(3)
	if !validCookieValue(value) {
		L.ArgError(3, "invalid cookie value (printable ASCII without space, quote, comma, semicolon or backslash; encode anything else)")
	}
	if len(name)+len(value) > maxCookieSize {
		L.ArgError(3, fmt.Sprintf("cookie is larger than %d bytes", maxCookieSize))
	}
	o := p.parseOpts(L, 4)
	putCookie(L, r, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     p.path,
		MaxAge:   o.maxAge,
		Secure:   !p.insecure,
		HttpOnly: o.httpOnly,
		SameSite: o.sameSite,
	})
	L.Push(ud)
	return 1
}

// res.cookie_delete(resp, name) -> resp: tells the browser to drop the cookie.
// It carries the same Path and Secure flag as a cookie set here, which is what
// the browser needs to match it (and what the __Host- prefix requires).
func (p cookiePolicy) resCookieDelete(L *lua.LState) int {
	ud, r := cookieResponse(L)
	name := p.checkName(L, 2)
	putCookie(L, r, &http.Cookie{
		Name:     name,
		Path:     p.path,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		Secure:   !p.insecure,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	L.Push(ud)
	return 1
}
