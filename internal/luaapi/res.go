package luaapi

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	lua "github.com/yuin/gopher-lua"
)

// Response is what a handler produces, after conversion to Go values.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
	// Conditional marks a response (made by res.file) whose ETag may be
	// answered with 304 when the request's If-None-Match matches. The body is
	// shared read-only with the object cache and must not be modified.
	Conditional bool
}

const (
	responseTypeName = "hoosier.response"
	htmlContentType  = "text/html; charset=utf-8"
	textContentType  = "text/plain; charset=utf-8"
	jsonContentType  = "application/json; charset=utf-8"
)

var headerNameRE = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// Headers applications may not set. Set-Cookie goes through res.cookie, which
// fixes Secure, Path and the other attributes, so cookies cannot be created
// without safe flags.
var forbiddenHeaders = setOf(
	"content-length", "transfer-encoding", "connection", "upgrade",
	"keep-alive", "te", "trailer", "set-cookie",
)

func validHeaderValue(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

func newResponseUD(L *lua.LState, status int, contentType string, body []byte) *lua.LUserData {
	h := http.Header{}
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	ud := L.NewUserData()
	ud.Value = &Response{Status: status, Header: h, Body: body}
	L.SetMetatable(ud, L.GetTypeMetatable(responseTypeName))
	return ud
}

// checkStatus reads an optional status code argument.
func checkStatus(L *lua.LState, idx, def int) int {
	if L.Get(idx) == lua.LNil {
		return def
	}
	n := L.CheckInt(idx)
	if n < 200 || n > 599 {
		L.ArgError(idx, "status must be between 200 and 599")
	}
	return n
}

func resHTML(L *lua.LState) int {
	body, ok := RenderHTML(L.Get(1))
	if !ok {
		L.ArgError(1, "html node expected")
	}
	L.Push(newResponseUD(L, checkStatus(L, 2, 200), htmlContentType, body))
	return 1
}

func resText(L *lua.LState) int {
	L.Push(newResponseUD(L, checkStatus(L, 2, 200), textContentType, []byte(L.CheckString(1))))
	return 1
}

func resEmpty(L *lua.LState) int {
	L.Push(newResponseUD(L, checkStatus(L, 1, 204), "", nil))
	return 1
}

// resRedirect: the application is responsible for not redirecting to
// attacker-chosen locations (open redirect); only the syntax is checked here.
func resRedirect(L *lua.LState) int {
	loc := L.CheckString(1)
	status := 302
	if L.Get(2) != lua.LNil {
		status = L.CheckInt(2)
	}
	switch status {
	case 301, 302, 303, 307, 308:
	default:
		L.ArgError(2, "redirect status must be 301, 302, 303, 307 or 308")
	}
	if !validHeaderValue(loc) || !safeURL(loc) {
		L.ArgError(1, "invalid redirect location")
	}
	ud := newResponseUD(L, status, "", nil)
	ud.Value.(*Response).Header.Set("Location", loc)
	L.Push(ud)
	return 1
}

func resHeader(L *lua.LState) int {
	ud := L.CheckUserData(1)
	r, ok := ud.Value.(*Response)
	if !ok {
		L.ArgError(1, "response expected")
	}
	name := L.CheckString(2)
	value := L.CheckString(3)
	if !headerNameRE.MatchString(name) {
		L.ArgError(2, "invalid header name")
	}
	if forbiddenHeaders[strings.ToLower(name)] {
		L.ArgError(2, fmt.Sprintf("header %q cannot be set by applications", name))
	}
	if !validHeaderValue(value) {
		L.ArgError(3, "invalid header value")
	}
	r.Header.Set(name, value)
	L.Push(ud)
	return 1
}

func installRes(L *lua.LState, cp cookiePolicy) {
	meta := L.NewTypeMetatable(responseTypeName)
	meta.RawSetString("__metatable", lua.LString("locked"))
	mod := L.NewTable()
	L.SetFuncs(mod, map[string]lua.LGFunction{
		"html":          resHTML,
		"text":          resText,
		"empty":         resEmpty,
		"redirect":      resRedirect,
		"header":        resHeader,
		"cookie":        cp.resCookie,
		"cookie_delete": cp.resCookieDelete,
	})
	L.SetGlobal("res", mod)
}

// ToResponse converts a handler's return value into a Response.
// Accepted: res.* / json(...) responses, html nodes (200 text/html), strings
// (200 text/plain). Anything else is a programming error.
func ToResponse(v lua.LValue) (*Response, error) {
	switch val := v.(type) {
	case *lua.LUserData:
		if r, ok := val.Value.(*Response); ok {
			return r, nil
		}
		if body, ok := RenderHTML(val); ok {
			h := http.Header{}
			h.Set("Content-Type", htmlContentType)
			return &Response{Status: 200, Header: h, Body: body}, nil
		}
	case lua.LString:
		h := http.Header{}
		h.Set("Content-Type", textContentType)
		return &Response{Status: 200, Header: h, Body: []byte(string(val))}, nil
	case *lua.LNilType:
		return nil, errors.New("handler returned nil; return an html node, json(...), a string or a res.* response")
	}
	return nil, fmt.Errorf("handler returned unsupported %s; return an html node, json(...), a string or a res.* response", v.Type())
}
