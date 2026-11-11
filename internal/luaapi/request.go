package luaapi

import (
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"

	lua "github.com/yuin/gopher-lua"
)

// BuildRequest creates the per-request `req` table passed to handlers.
//
//	req.method       "GET", "POST", ...
//	req.path         decoded URL path
//	req.host         Host header
//	req.remote_addr  client IP (the proxy's IP when behind a reverse proxy)
//	req.params       route parameters (":id" -> req.params.id)
//	req.query        first value of each query parameter
//	req.form         form fields when Content-Type is x-www-form-urlencoded or
//	                 multipart/form-data (text fields only; first value per name)
//	req.files        uploaded files of a multipart/form-data body, by field name
//	                 (first file per name); each has filename, content_type, size
//	                 and :text(); filename and content_type are client-supplied
//	                 and untrusted. Empty when the body is not multipart.
//	req.headers      lower-case header names; repeated headers joined by ", "
//	req.cookies      cookies by name (first value of a repeated name; at most 50 pairs
//	                 are read)
//	req.body         raw body (POST, PUT, PATCH, DELETE only); empty for a
//	                 multipart/form-data body, which is in req.form and req.files
//	req.caller       name of the calling application for an apps.call request;
//	                 absent (nil) for a client request. Set from Go's context, so
//	                 a client cannot forge it.
//
// The table is a fresh copy per request; mutating it affects only that request.
func BuildRequest(L *lua.LState, r *http.Request, params map[string]string, body []byte) *lua.LTable {
	mp := multipartFrom(r.Context())
	t := L.CreateTable(0, 10)
	t.RawSetString("method", lua.LString(r.Method))
	t.RawSetString("path", lua.LString(r.URL.Path))
	t.RawSetString("host", lua.LString(r.Host))
	if mp != nil {
		// The parts are in req.form and req.files; a second copy of the whole
		// body as a Lua string would only double the memory.
		t.RawSetString("body", lua.LString(""))
	} else {
		t.RawSetString("body", lua.LString(body))
	}
	if c := CallerName(r.Context()); c != "" {
		t.RawSetString("caller", lua.LString(c))
	}

	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	t.RawSetString("remote_addr", lua.LString(ip))

	p := L.CreateTable(0, len(params))
	for k, v := range params {
		p.RawSetString(k, lua.LString(v))
	}
	t.RawSetString("params", p)

	q := L.NewTable()
	for k, vs := range r.URL.Query() {
		if len(vs) > 0 {
			q.RawSetString(k, lua.LString(vs[0]))
		}
	}
	t.RawSetString("query", q)

	h := L.CreateTable(0, len(r.Header))
	for k, vs := range r.Header {
		h.RawSetString(strings.ToLower(k), lua.LString(strings.Join(vs, ", ")))
	}
	t.RawSetString("headers", h)

	// First value per cookie name (Go's parser, which skips malformed pairs).
	// A repeated name keeps its first value; the __Host- prefix is what stops a
	// sibling subdomain from shadowing a cookie.
	ck := L.NewTable()
	for n, c := range r.Cookies() {
		if n >= maxRequestCookies {
			break
		}
		if ck.RawGetString(c.Name) == lua.LNil {
			ck.RawSetString(c.Name, lua.LString(c.Value))
		}
	}
	t.RawSetString("cookies", ck)

	form := L.NewTable()
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && ct == "application/x-www-form-urlencoded" {
		if vals, err := url.ParseQuery(string(body)); err == nil {
			for k, vs := range vals {
				if len(vs) > 0 {
					form.RawSetString(k, lua.LString(vs[0]))
				}
			}
		}
	}
	files := L.NewTable()
	if mp != nil {
		for k, v := range mp.Fields {
			form.RawSetString(k, lua.LString(v))
		}
		for k, u := range mp.Files {
			files.RawSetString(k, newUploadUD(L, u))
		}
	}
	t.RawSetString("form", form)
	t.RawSetString("files", files)
	return t
}
