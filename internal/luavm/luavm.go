// Package luavm builds sandboxed gopher-lua states.
//
// The sandbox is a whitelist: only base, table, string, math and coroutine
// are opened, then dangerous base functions are removed. There is no io, os,
// debug or package library, and no way to load code from outside the
// application directory.
//
// Limits (gopher-lua has no hard memory cap, see docs/ARCHITECTURE.md):
//   - call stack depth and register growth are capped via Options
//   - string.rep results are capped
//   - callers should use L.SetContext for a deadline
package luavm

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/safepath"
)

const (
	// MaxSourceBytes is the largest Lua source file that will be loaded.
	MaxSourceBytes = 1 << 20
	// MaxStringBytes caps the size of strings built by string.rep.
	MaxStringBytes = 16 << 20
)

var moduleNameRE = regexp.MustCompile(`^[A-Za-z0-9_]+(\.[A-Za-z0-9_]+)*$`)

// removedGlobals are base-library functions that are deleted from every state.
var removedGlobals = []string{
	"dofile", "loadfile", "load", "loadstring", // arbitrary code loading
	"getfenv", "setfenv", // environment tampering
	"collectgarbage", "newproxy", "module", "print",
}

func openLib(L *lua.LState, name string, fn lua.LGFunction) {
	L.Push(L.NewFunction(fn))
	L.Push(lua.LString(name))
	L.Call(1, 0)
}

// New returns a sandboxed state whose require() is confined to root.
// root must come from safepath.ResolveRoot. The caller must Close the state.
func New(root string) *lua.LState {
	L := lua.NewState(lua.Options{
		SkipOpenLibs:     true,
		CallStackSize:    256,
		RegistrySize:     20 * 1024,
		RegistryMaxSize:  1024 * 1024,
		RegistryGrowStep: 32,
	})
	openLib(L, lua.BaseLibName, lua.OpenBase)
	openLib(L, lua.TabLibName, lua.OpenTable)
	openLib(L, lua.StringLibName, lua.OpenString)
	openLib(L, lua.MathLibName, lua.OpenMath)
	openLib(L, lua.CoroutineLibName, lua.OpenCoroutine)
	for _, name := range removedGlobals {
		L.SetGlobal(name, lua.LNil)
	}
	limitStringRep(L)
	installRequire(L, root)
	return L
}

func limitStringRep(L *lua.LState) {
	str, ok := L.GetGlobal("string").(*lua.LTable)
	if !ok {
		return
	}
	str.RawSetString("rep", L.NewFunction(func(L *lua.LState) int {
		s := L.CheckString(1)
		n := L.CheckInt(2)
		if n <= 0 || len(s) == 0 {
			L.Push(lua.LString(""))
			return 1
		}
		if n > MaxStringBytes/len(s) {
			L.RaiseError("string.rep: result too large")
		}
		L.Push(lua.LString(strings.Repeat(s, n)))
		return 1
	}))
}

func loadFile(L *lua.LState, root, rel string) (*lua.LFunction, error) {
	p, err := safepath.Resolve(root, rel)
	if err != nil {
		return nil, err
	}
	src, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	if len(src) > MaxSourceBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", rel, MaxSourceBytes)
	}
	return L.Load(bytes.NewReader(src), rel)
}

// RunFile loads and runs rel (slash-separated, relative to root) in L.
func RunFile(L *lua.LState, root, rel string) error {
	fn, err := loadFile(L, root, rel)
	if err != nil {
		return err
	}
	return L.CallByParam(lua.P{Fn: fn, NRet: 0, Protect: true})
}

// LoadHandler compiles the Lua file rel (relative to root, for example a file
// in a document root) as a request handler: the request table is the local
// variable `req`, and whatever the file returns is the response. The prefix
// that declares `req` sits on the file's first line, so line numbers in error
// messages are unchanged. root must come from safepath.ResolveRoot; root does
// not have to be the application directory (require() stays confined to that).
func LoadHandler(L *lua.LState, root, rel string) (*lua.LFunction, error) {
	p, err := safepath.Resolve(root, rel)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	src, err := io.ReadAll(io.LimitReader(f, MaxSourceBytes+1))
	if err != nil {
		return nil, err
	}
	if len(src) > MaxSourceBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", rel, MaxSourceBytes)
	}
	var buf bytes.Buffer
	buf.WriteString("local req = ...; ")
	buf.Write(src)
	return L.Load(&buf, rel)
}

func installRequire(L *lua.LState, root string) {
	loaded := L.NewTable()
	loading := map[string]bool{}
	L.SetGlobal("require", L.NewFunction(func(L *lua.LState) int {
		name := L.CheckString(1)
		if !moduleNameRE.MatchString(name) {
			L.ArgError(1, "invalid module name")
		}
		if v := loaded.RawGetString(name); v != lua.LNil {
			L.Push(v)
			return 1
		}
		if loading[name] {
			L.RaiseError("require: circular dependency on module %q", name)
		}
		rel := strings.ReplaceAll(name, ".", "/") + ".lua"
		fn, err := loadFile(L, root, rel)
		if err != nil {
			L.RaiseError("require: cannot load module %q: %v", name, err)
		}
		loading[name] = true
		defer delete(loading, name)
		L.Push(fn)
		L.Push(lua.LString(name))
		L.Call(1, 1)
		ret := L.Get(-1)
		L.Pop(1)
		if ret == lua.LNil {
			ret = lua.LTrue
		}
		loaded.RawSetString(name, ret)
		L.Push(ret)
		return 1
	}))
}

// Freeze stops code from creating new globals. Call it after the application
// has loaded: pooled states must not diverge, so shared state belongs in
// cache/db/session, never in globals set during a request.
func Freeze(L *lua.LState) {
	mt := L.NewTable()
	mt.RawSetString("__newindex", L.NewFunction(func(L *lua.LState) int {
		L.RaiseError("cannot create global %q after the application has loaded; use a local variable", L.Get(2).String())
		return 0
	}))
	mt.RawSetString("__metatable", lua.LString("locked"))
	L.SetMetatable(L.G.Global, mt)
}
