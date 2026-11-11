package luavm_test

import (
	"fmt"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/luavm"
)

// callHandler runs a compiled handler with req as its argument and returns
// its first result.
func callHandler(t *testing.T, L *lua.LState, fn *lua.LFunction, req lua.LValue) (lua.LValue, error) {
	t.Helper()
	if err := L.CallByParam(lua.P{Fn: fn, NRet: 1, Protect: true}, req); err != nil {
		return nil, err
	}
	v := L.Get(-1)
	L.Pop(1)
	return v, nil
}

// paddedSource returns Lua source of exactly n bytes that returns 1.
func paddedSource(n int) string {
	const head = "return 1"
	return head + strings.Repeat(" ", n-len(head))
}

func TestLoadHandlerPassesReqAsLocal(t *testing.T) {
	root := newRoot(t, map[string]string{"h.lua": `return req.name .. "!"`})
	L := newState(t, root)
	fn, err := luavm.LoadHandler(L, root, "h.lua")
	if err != nil {
		t.Fatal(err)
	}
	req := L.NewTable()
	req.RawSetString("name", lua.LString("bob"))
	got, err := callHandler(t, L, fn, req)
	if err != nil {
		t.Fatal(err)
	}
	if got != lua.LString("bob!") {
		t.Errorf("handler returned %v, want bob!", got)
	}
	if L.GetGlobal("req") != lua.LNil {
		t.Error("req must be a local of the handler, not a global")
	}
}

func TestLoadHandlerKeepsLineNumbers(t *testing.T) {
	root := newRoot(t, map[string]string{"h.lua": "\n\nerror('boom')"})
	L := newState(t, root)
	fn, err := luavm.LoadHandler(L, root, "h.lua")
	if err != nil {
		t.Fatal(err)
	}
	_, err = callHandler(t, L, fn, L.NewTable())
	if err == nil || !strings.Contains(err.Error(), ":3:") {
		t.Errorf("error = %v, want it to point at line 3", err)
	}
}

func TestLoadHandlerSyntaxError(t *testing.T) {
	root := newRoot(t, map[string]string{"bad.lua": "return +"})
	L := newState(t, root)
	if _, err := luavm.LoadHandler(L, root, "bad.lua"); err == nil {
		t.Error("a file with a syntax error was compiled")
	}
}

func TestLoadHandlerRefusesBadPaths(t *testing.T) {
	root := newRoot(t, map[string]string{"ok.lua": "return 1", ".hidden.lua": "return 1"})
	L := newState(t, root)
	for _, rel := range []string{"", "../ok.lua", "missing.lua", ".hidden.lua", "sub//ok.lua", "a\x00b.lua"} {
		if _, err := luavm.LoadHandler(L, root, rel); err == nil {
			t.Errorf("LoadHandler(%q) succeeded, want error", rel)
		}
	}
}

func TestLoadHandlerSourceSizeLimit(t *testing.T) {
	root := newRoot(t, map[string]string{
		"exact.lua": paddedSource(luavm.MaxSourceBytes),
		"big.lua":   paddedSource(luavm.MaxSourceBytes + 1),
	})
	L := newState(t, root)
	if _, err := luavm.LoadHandler(L, root, "exact.lua"); err != nil {
		t.Errorf("a file of exactly MaxSourceBytes was refused: %v", err)
	}
	_, err := luavm.LoadHandler(L, root, "big.lua")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("a file over MaxSourceBytes: err = %v, want 'exceeds'", err)
	}
}

func TestRequireSourceSizeLimit(t *testing.T) {
	root := newRoot(t, map[string]string{
		"exact.lua": paddedSource(luavm.MaxSourceBytes),
		"big.lua":   paddedSource(luavm.MaxSourceBytes + 1),
	})
	L := newState(t, root)
	if err := L.DoString(`assert(require("exact") == 1)`); err != nil {
		t.Errorf("a module of exactly MaxSourceBytes was refused: %v", err)
	}
	err := L.DoString(`return require("big")`)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("a module over MaxSourceBytes: err = %v, want 'exceeds'", err)
	}
}

func TestRunFileSourceSizeLimit(t *testing.T) {
	root := newRoot(t, map[string]string{"big.lua": paddedSource(luavm.MaxSourceBytes + 1)})
	L := newState(t, root)
	if err := luavm.RunFile(L, root, "big.lua"); err == nil {
		t.Error("RunFile ran a file over MaxSourceBytes")
	}
}

func TestStringRepEdgeCases(t *testing.T) {
	L := newState(t, newRoot(t, nil))
	err := L.DoString(`
		assert(string.rep("x", 0) == "")
		assert(string.rep("x", -3) == "")
		assert(string.rep("", 1000000) == "")
		assert(string.rep("ab", 1) == "ab")
	`)
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{`string.rep()`, `string.rep("x")`, `string.rep("x", "y")`, `string.rep({}, 2)`} {
		if err := L.DoString(code); err == nil {
			t.Errorf("%s was accepted", code)
		}
	}
}

func TestStringRepCapBoundary(t *testing.T) {
	L := newState(t, newRoot(t, nil))
	if err := L.DoString(fmt.Sprintf(`return #string.rep("x", %d)`, luavm.MaxStringBytes)); err != nil {
		t.Fatalf("a result of exactly MaxStringBytes was refused: %v", err)
	}
	n, _ := L.Get(-1).(lua.LNumber)
	L.Pop(1)
	if int(n) != luavm.MaxStringBytes {
		t.Errorf("length = %v, want %d", n, luavm.MaxStringBytes)
	}
	for _, code := range []string{
		fmt.Sprintf(`return string.rep("x", %d)`, luavm.MaxStringBytes+1),
		fmt.Sprintf(`return string.rep("ab", %d)`, luavm.MaxStringBytes/2+1),
	} {
		err := L.DoString(code)
		if err == nil || !strings.Contains(err.Error(), "too large") {
			t.Errorf("%s: err = %v, want 'too large'", code, err)
		}
	}
}
