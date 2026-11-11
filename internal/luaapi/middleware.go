package luaapi

import (
	lua "github.com/yuin/gopher-lua"
)

// wrapResponse puts an existing Response back into a Lua userdata so that
// middleware can use res.header on whatever the rest of the chain produced.
func wrapResponse(L *lua.LState, r *Response) *lua.LUserData {
	ud := L.NewUserData()
	ud.Value = r
	L.SetMetatable(ud, L.GetTypeMetatable(responseTypeName))
	return ud
}

// Dispatch runs the middleware chain and then handler, all in L, and returns
// the value the outermost layer returned. The returned error is whatever
// CallByParam reports (a *lua.ApiError for Lua errors).
//
// A middleware is called as fn(req, next). next(req) runs the rest of the
// chain and always returns a response object (the handler's string or html
// node is normalised first). A middleware may skip next to answer by itself.
func (r *Registry) Dispatch(L *lua.LState, handler *lua.LFunction, req *lua.LTable) (lua.LValue, error) {
	entry := L.NewFunction(func(L *lua.LState) int {
		L.Push(r.callLevel(L, 0, handler, L.Get(1)))
		return 1
	})
	if err := L.CallByParam(lua.P{Fn: entry, NRet: 1, Protect: true}, req); err != nil {
		return nil, err
	}
	ret := L.Get(-1)
	L.Pop(1)
	return ret, nil
}

// callLevel calls middleware number i, or the handler once the middleware run out.
// It must only be called from inside a Go function running in L, so that Lua
// errors unwind to the protected call in Dispatch.
func (r *Registry) callLevel(L *lua.LState, i int, handler *lua.LFunction, req lua.LValue) lua.LValue {
	if i >= len(r.Middleware) {
		L.Push(handler)
		L.Push(req)
		L.Call(1, 1)
	} else {
		L.Push(r.Middleware[i])
		L.Push(req)
		L.Push(r.makeNext(L, i+1, handler, req))
		L.Call(2, 1)
	}
	ret := L.Get(-1)
	L.Pop(1)
	return ret
}

func (r *Registry) makeNext(L *lua.LState, level int, handler *lua.LFunction, orig lua.LValue) *lua.LFunction {
	called := false
	return L.NewFunction(func(L *lua.LState) int {
		if called {
			L.RaiseError("next() was already called by this middleware")
		}
		called = true
		req := orig
		if v := L.Get(1); v != lua.LNil {
			req = v
		}
		if _, ok := req.(*lua.LTable); !ok {
			L.ArgError(1, "request table expected")
		}
		resp, err := ToResponse(r.callLevel(L, level, handler, req))
		if err != nil {
			L.RaiseError("%v", err)
		}
		L.Push(wrapResponse(L, resp))
		return 1
	})
}
