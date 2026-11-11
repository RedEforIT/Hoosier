package luaapi

import (
	"crypto/subtle"
	"net/http"

	lua "github.com/yuin/gopher-lua"
)

const (
	csrfFieldName  = "_csrf"        // form field that carries the token
	csrfHeaderName = "x-csrf-token" // request header (lower case, as in req.headers)
)

// unsafeMethod reports whether a request with this method can change state, so
// that it needs the CSRF token. Same split as net/http's CrossOriginProtection.
func unsafeMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// luaString reads a string field of a table, or "" when it is not a string.
func luaString(t *lua.LTable, key string) string {
	s, _ := t.RawGetString(key).(lua.LString)
	return string(s)
}

// csrfProblem checks the request's token against the session's. It returns ""
// when the token is right, otherwise a short reason for the log (never shown to
// the visitor, never containing a token).
func csrfProblem(req *lua.LTable, st *sessionReq) string {
	if st.csrf == "" {
		return "no token was issued for this session"
	}
	got := ""
	if form, ok := req.RawGetString("form").(*lua.LTable); ok {
		got = luaString(form, csrfFieldName)
	}
	if got == "" {
		if headers, ok := req.RawGetString("headers").(*lua.LTable); ok {
			got = luaString(headers, csrfHeaderName)
		}
	}
	if got == "" {
		return "token missing"
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(st.csrf)) != 1 {
		return "token mismatch"
	}
	return ""
}

// installCSRF adds
//
//	csrf.token(req)        the session's token (made on first use)
//	html.csrf_field(req)   <input type="hidden" name="_csrf" value="...">
//
// Both need session.middleware to be active for req. Asking for a token
// creates the session if the visitor has none: the form that is about to be
// posted needs something to be checked against.
func installCSRF(L *lua.LState, sm *sessionModule) {
	token := func(L *lua.LState) string {
		st := sm.lookup(L, "csrf.token")
		if st.destroy {
			L.RaiseError("csrf.token: the session was destroyed in this request; redirect instead of rendering a form")
		}
		if st.csrf == "" {
			tok, err := newSessionID()
			if err != nil {
				sm.fail(L, "id", err)
			}
			st.csrf = tok
			st.csrfChanged = true
		}
		st.tokenShown = true
		return st.csrf
	}

	mod := L.NewTable()
	mod.RawSetString("token", L.NewFunction(func(L *lua.LState) int {
		L.Push(lua.LString(token(L)))
		return 1
	}))
	L.SetGlobal("csrf", mod)

	// html is installed first and its metatable is locked for Lua code; setting
	// a field from Go with RawSet is how a module adds a function to it.
	if h, ok := L.GetGlobal("html").(*lua.LTable); ok {
		h.RawSetString("csrf_field", L.NewFunction(func(L *lua.LState) int {
			tok := token(L)
			L.Push(newNode(L, &node{kind: kindElement, tag: "input", attrs: []attr{
				{name: "name", value: csrfFieldName},
				{name: "type", value: "hidden"},
				{name: "value", value: tok},
			}}))
			return 1
		}))
	}
}
