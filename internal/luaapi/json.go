package luaapi

import (
	"encoding/json"
	"fmt"
	"math"

	lua "github.com/yuin/gopher-lua"
)

const maxJSONDepth = 100

// luaToGo converts a Lua value into something encoding/json can marshal.
// Tables with exactly the keys 1..n become arrays; every other table becomes
// an object. An empty table becomes {}.
func luaToGo(v lua.LValue, depth int) (any, error) {
	if depth > maxJSONDepth {
		return nil, fmt.Errorf("value nested too deeply (cyclic table?)")
	}
	switch val := v.(type) {
	case *lua.LNilType:
		return nil, nil
	case lua.LBool:
		return bool(val), nil
	case lua.LNumber:
		f := float64(val)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("NaN and Inf cannot be encoded")
		}
		return f, nil
	case lua.LString:
		return string(val), nil
	case *lua.LTable:
		n := val.Len()
		count := 0
		val.ForEach(func(_, _ lua.LValue) { count++ })
		if count == 0 {
			return map[string]any{}, nil
		}
		if n == count {
			arr := make([]any, n)
			for i := 1; i <= n; i++ {
				g, err := luaToGo(val.RawGetInt(i), depth+1)
				if err != nil {
					return nil, err
				}
				arr[i-1] = g
			}
			return arr, nil
		}
		obj := make(map[string]any, count)
		var ferr error
		val.ForEach(func(k, e lua.LValue) {
			if ferr != nil {
				return
			}
			var key string
			switch kk := k.(type) {
			case lua.LString:
				key = string(kk)
			case lua.LNumber:
				key = kk.String()
			default:
				ferr = fmt.Errorf("unsupported key type %s", k.Type())
				return
			}
			g, err := luaToGo(e, depth+1)
			if err != nil {
				ferr = err
				return
			}
			obj[key] = g
		})
		if ferr != nil {
			return nil, ferr
		}
		return obj, nil
	default:
		return nil, fmt.Errorf("unsupported type %s", v.Type())
	}
}

func goToLua(L *lua.LState, v any) lua.LValue {
	switch val := v.(type) {
	case nil:
		return lua.LNil
	case bool:
		return lua.LBool(val)
	case float64:
		return lua.LNumber(val)
	case string:
		return lua.LString(val)
	case []any:
		t := L.CreateTable(len(val), 0)
		for _, e := range val {
			t.Append(goToLua(L, e))
		}
		return t
	case map[string]any:
		t := L.CreateTable(0, len(val))
		for k, e := range val {
			t.RawSetString(k, goToLua(L, e))
		}
		return t
	default:
		return lua.LNil
	}
}

func encodeJSON(v lua.LValue) ([]byte, error) {
	g, err := luaToGo(v, 0)
	if err != nil {
		return nil, err
	}
	return json.Marshal(g)
}

func jsonEncode(L *lua.LState) int {
	b, err := encodeJSON(L.Get(1))
	if err != nil {
		L.RaiseError("json.encode: %v", err)
	}
	L.Push(lua.LString(string(b)))
	return 1
}

// jsonDecode returns the decoded value, or nil plus a generic error message.
// JSON null decodes to nil, so null object members are simply absent.
func jsonDecode(L *lua.LState) int {
	s := L.CheckString(1)
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		L.Push(lua.LNil)
		L.Push(lua.LString("invalid JSON"))
		return 2
	}
	L.Push(goToLua(L, v))
	return 1
}

func installJSON(L *lua.LState) {
	mod := L.NewTable()
	L.SetFuncs(mod, map[string]lua.LGFunction{
		"encode": jsonEncode,
		"decode": jsonDecode,
	})
	meta := L.NewTable()
	// json(value [, status]) builds a JSON response.
	meta.RawSetString("__call", L.NewFunction(func(L *lua.LState) int {
		b, err := encodeJSON(L.Get(2))
		if err != nil {
			L.RaiseError("json: %v", err)
		}
		status := checkStatus(L, 3, 200)
		L.Push(newResponseUD(L, status, jsonContentType, b))
		return 1
	}))
	meta.RawSetString("__metatable", lua.LString("locked"))
	L.SetMetatable(mod, meta)
	L.SetGlobal("json", mod)
}
