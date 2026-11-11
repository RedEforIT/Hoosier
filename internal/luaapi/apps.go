package luaapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strings"

	lua "github.com/yuin/gopher-lua"
)

// MaxCallDepth is how many applications deep a chain of apps.call may go
// (request -> A -> B -> C is depth 3). It stops runaway recursion between
// applications that are allowed to call each other.
const MaxCallDepth = 3

var (
	// ErrNotPermitted is returned for every refused call. It deliberately does
	// not say whether the target exists.
	ErrNotPermitted = errors.New("not permitted")
	// ErrCallDepth is returned when a call chain is too deep.
	ErrCallDepth = errors.New("call depth limit reached")
)

// CallRequest is one cross-application call. Path is the target's own,
// already-decoded path (its mount prefix does not apply).
type CallRequest struct {
	Method string
	Path   string
	Query  url.Values
	Header http.Header
	Body   []byte
}

// AppCaller performs a call from the application it is bound to.
type AppCaller interface {
	CallApp(ctx context.Context, to string, req CallRequest) (*Response, error)
}

type callCtxKey struct{}

type callInfo struct {
	caller string
	depth  int
}

// WithCall marks ctx as belonging to a cross-application call made by caller
// at the given depth. Only Go code can set this; a client cannot forge it.
func WithCall(ctx context.Context, caller string, depth int) context.Context {
	return context.WithValue(ctx, callCtxKey{}, callInfo{caller: caller, depth: depth})
}

// CallDepth returns the depth of ctx (0 for an ordinary external request).
func CallDepth(ctx context.Context) int {
	if ci, ok := ctx.Value(callCtxKey{}).(callInfo); ok {
		return ci.depth
	}
	return 0
}

// CallerName returns the calling application's name, or "" for an external request.
func CallerName(ctx context.Context) string {
	if ci, ok := ctx.Value(callCtxKey{}).(callInfo); ok {
		return ci.caller
	}
	return ""
}

var callMethods = setOf("GET", "HEAD", "POST", "PUT", "PATCH", "DELETE")

// Request headers an application may not set on a call.
var callForbiddenHeaders = setOf(
	"host", "content-length", "transfer-encoding", "connection", "upgrade",
	"keep-alive", "te", "trailer", "x-request-id",
)

// ValidateCallPath checks a path for apps.call: absolute, decoded, no query
// or fragment, no control characters, no "." or ".." segments.
func ValidateCallPath(p string) error {
	if p == "" || p[0] != '/' {
		return errors.New("path must start with '/'")
	}
	if len(p) > 2048 {
		return errors.New("path too long")
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c < 0x20 || c == 0x7f || c == '?' || c == '#' {
			return errors.New("path contains a forbidden character (pass the query string as opts.query)")
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return errors.New("path must not contain '.' or '..' segments")
		}
	}
	return nil
}

func scalarString(v lua.LValue) (string, error) {
	switch val := v.(type) {
	case lua.LString:
		return string(val), nil
	case lua.LNumber:
		return val.String(), nil
	case lua.LBool:
		if val {
			return "true", nil
		}
		return "false", nil
	}
	return "", fmt.Errorf("expected a string, number or boolean, got %s", v.Type())
}

// stringPairs reads a Lua table of scalar values keyed by strings.
func stringPairs(t *lua.LTable, what string) (map[string]string, error) {
	out := map[string]string{}
	var ferr error
	t.ForEach(func(k, v lua.LValue) {
		if ferr != nil {
			return
		}
		ks, ok := k.(lua.LString)
		if !ok {
			ferr = fmt.Errorf("%s: keys must be strings", what)
			return
		}
		s, err := scalarString(v)
		if err != nil {
			ferr = fmt.Errorf("%s.%s: %v", what, string(ks), err)
			return
		}
		out[string(ks)] = s
	})
	return out, ferr
}

// buildCallRequest validates the arguments of apps.call. opts may be nil.
//
//	opts.query    table of query parameters
//	opts.headers  table of request headers
//	opts.body     raw request body (not for GET/HEAD)
//	opts.json     value encoded as the JSON request body (excludes body)
func buildCallRequest(method, path string, opts *lua.LTable) (CallRequest, error) {
	if !callMethods[method] {
		return CallRequest{}, fmt.Errorf("unsupported method %q", method)
	}
	if err := ValidateCallPath(path); err != nil {
		return CallRequest{}, err
	}
	req := CallRequest{Method: method, Path: path, Header: http.Header{}}
	if opts == nil {
		return req, nil
	}
	var bodySet, useJSON bool
	var ferr error
	opts.ForEach(func(k, v lua.LValue) {
		if ferr != nil {
			return
		}
		key, ok := k.(lua.LString)
		if !ok {
			ferr = errors.New("options must have string keys")
			return
		}
		switch string(key) {
		case "query":
			t, ok := v.(*lua.LTable)
			if !ok {
				ferr = errors.New("query must be a table")
				return
			}
			pairs, err := stringPairs(t, "query")
			if err != nil {
				ferr = err
				return
			}
			req.Query = url.Values{}
			for qk, qv := range pairs {
				req.Query.Set(qk, qv)
			}
		case "headers":
			t, ok := v.(*lua.LTable)
			if !ok {
				ferr = errors.New("headers must be a table")
				return
			}
			pairs, err := stringPairs(t, "headers")
			if err != nil {
				ferr = err
				return
			}
			for name, val := range pairs {
				if !headerNameRE.MatchString(name) {
					ferr = fmt.Errorf("invalid header name %q", name)
					return
				}
				if callForbiddenHeaders[strings.ToLower(name)] {
					ferr = fmt.Errorf("header %q cannot be set on a call", name)
					return
				}
				if !validHeaderValue(val) {
					ferr = fmt.Errorf("invalid value for header %q", name)
					return
				}
				req.Header.Set(name, val)
			}
		case "body":
			s, ok := v.(lua.LString)
			if !ok {
				ferr = errors.New("body must be a string")
				return
			}
			if bodySet {
				ferr = errors.New("body and json cannot be combined")
				return
			}
			req.Body = []byte(s)
			bodySet = true
		case "json":
			if bodySet {
				ferr = errors.New("body and json cannot be combined")
				return
			}
			b, err := encodeJSON(v)
			if err != nil {
				ferr = fmt.Errorf("json: %v", err)
				return
			}
			req.Body = b
			bodySet, useJSON = true, true
		default:
			ferr = fmt.Errorf("unknown option %q", string(key))
		}
	})
	if ferr != nil {
		return CallRequest{}, ferr
	}
	if bodySet && (method == "GET" || method == "HEAD") {
		return CallRequest{}, errors.New("a body is not allowed for GET and HEAD")
	}
	if useJSON && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", jsonContentType)
	}
	return req, nil
}

func isJSONType(contentType string) bool {
	ct, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	return ct == "application/json" || strings.HasSuffix(ct, "+json")
}

// callResultTable converts a response into the table apps.call returns:
// status, headers (lower-case names), body, and json when the response is JSON.
func callResultTable(L *lua.LState, resp *Response) *lua.LTable {
	t := L.CreateTable(0, 4)
	t.RawSetString("status", lua.LNumber(resp.Status))
	h := L.CreateTable(0, len(resp.Header))
	for k, vs := range resp.Header {
		h.RawSetString(strings.ToLower(k), lua.LString(strings.Join(vs, ", ")))
	}
	t.RawSetString("headers", h)
	t.RawSetString("body", lua.LString(resp.Body))
	if len(resp.Body) > 0 && isJSONType(resp.Header.Get("Content-Type")) {
		var v any
		if err := json.Unmarshal(resp.Body, &v); err == nil {
			t.RawSetString("json", goToLua(L, v))
		}
	}
	return t
}

// installApps adds the apps module. It is only called for applications that
// hold at least one grant; every other application has no `apps` global at all.
//
//	apps.call(name, method, path [, opts]) -> {status, headers, body, json}
//
// The call blocks this state until the target answers. It runs the target's
// normal pipeline (routes, document root, middleware, error pages) under the
// caller's remaining deadline. A refused call raises a Lua error; a target
// that fails answers with a status such as 500, which is a normal result.
//
//	apps.call_async(name, method, path [, opts]) -> future
//
// call_async takes the same arguments and checks them at once, then makes the
// call on its own goroutine; future:await() (or parallel.all) returns exactly
// what apps.call returns, and raises the same errors. See future.go. fs may be
// nil, in which case call_async does not exist.
func installApps(L *lua.LState, reg *Registry, caller AppCaller, fs *futureSet) {
	// prepare checks and converts the arguments. It needs the Lua state; the
	// call itself (run) does not.
	prepare := func(L *lua.LState, fn string) (string, CallRequest) {
		if !reg.sealed {
			L.RaiseError("%s: can only be called while handling a request", fn)
		}
		name := L.CheckString(1)
		method := strings.ToUpper(L.CheckString(2))
		path := L.CheckString(3)
		var opts *lua.LTable
		if L.Get(4) != lua.LNil {
			opts = L.CheckTable(4)
		}
		if L.Context() == nil {
			L.RaiseError("%s: no request in progress", fn)
		}
		req, err := buildCallRequest(method, path, opts)
		if err != nil {
			L.RaiseError("%s: %v", fn, err)
		}
		return name, req
	}
	// run makes the call. It never touches Lua values, so any goroutine will do.
	run := func(ctx context.Context, name string, req CallRequest) (any, error) {
		resp, err := caller.CallApp(ctx, name, req)
		if err != nil {
			return nil, err
		}
		return resp, nil
	}
	// finish turns the outcome into the result table, or raises. It runs on the
	// state's own goroutine.
	finish := func(L *lua.LState, fn string, out any, err error) int {
		switch {
		case err == nil:
		case errors.Is(err, ErrNotPermitted):
			L.RaiseError("%s: not permitted", fn)
		case errors.Is(err, ErrCallDepth):
			L.RaiseError("%s: call depth limit reached", fn)
		case L.Context() != nil && L.Context().Err() != nil:
			L.RaiseError("%s: request deadline exceeded", fn)
		default:
			L.RaiseError("%s: call failed", fn)
		}
		resp, _ := out.(*Response)
		if resp == nil {
			L.RaiseError("%s: call failed", fn)
		}
		L.Push(callResultTable(L, resp))
		return 1
	}

	mod := L.NewTable()
	mod.RawSetString("call", L.NewFunction(func(L *lua.LState) int {
		name, req := prepare(L, "apps.call")
		out, err := run(L.Context(), name, req)
		return finish(L, "apps.call", out, err)
	}))
	if fs != nil {
		mod.RawSetString("call_async", L.NewFunction(func(L *lua.LState) int {
			const fn = "apps.call_async"
			name, req := prepare(L, fn)
			L.Push(fs.start(L, fn,
				func(ctx context.Context) (any, error) { return run(ctx, name, req) },
				func(L *lua.LState, out any, err error) int { return finish(L, fn, out, err) }))
			return 1
		}))
	}
	L.SetGlobal("apps", mod)
}
