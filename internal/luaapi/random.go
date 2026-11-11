package luaapi

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"math"
	"math/big"
	"strconv"

	lua "github.com/yuin/gopher-lua"
)

const (
	defaultTokenBytes = 32   // 256 bits
	minTokenBytes     = 16   // 128 bits: nothing weaker is worth handing out
	maxRandomBytes    = 1024 // most one call may return
)

// installRandom adds the random module: values from the operating system's
// cryptographically secure generator, for session ids, CSRF and reset tokens,
// keys and unbiased choices. It works only on values inside the application, so
// every application has it.
//
//	random.token([n])   -> URL-safe string (A-Z a-z 0-9 - _) of n random bytes, default 32, 16 to 1024
//	random.hex([n])     -> lower-case hex string of n random bytes, same bounds
//	random.bytes(n)     -> binary string of n random bytes, 1 to 1024
//	random.int(a, b)    -> uniformly distributed integer, a <= x <= b (|a|, |b| <= 2^53)
//	random.equal(x, y)  -> boolean; compares two strings in constant time
//
// None of them can be called while app.lua is loading: every pooled state runs
// app.lua, so a value made there (a "secret" in a module-level variable) would
// be different in each state.
func installRandom(L *lua.LState, reg *Registry) {
	needRequest := func(L *lua.LState, name string) {
		if !reg.sealed {
			L.RaiseError("%s: can only be called while handling a request", name)
		}
	}
	// read returns n random bytes, or raises. Go's reader does not fail on
	// supported systems; if it ever does, nothing weaker may be returned.
	read := func(L *lua.LState, name string, n int) []byte {
		b := make([]byte, n)
		if _, err := rand.Read(b); err != nil {
			L.RaiseError("%s: failed", name)
		}
		return b
	}
	// size reads the optional or required byte count in argument 1. def > 0
	// makes the argument optional.
	size := func(L *lua.LState, def, minBytes int) int {
		if def > 0 && L.Get(1) == lua.LNil {
			return def
		}
		f := float64(L.CheckNumber(1))
		if f != math.Trunc(f) || f < float64(minBytes) || f > maxRandomBytes {
			L.ArgError(1, "size must be a whole number of bytes between "+strconv.Itoa(minBytes)+" and "+strconv.Itoa(maxRandomBytes))
		}
		return int(f)
	}

	mod := L.NewTable()

	mod.RawSetString("token", L.NewFunction(func(L *lua.LState) int {
		needRequest(L, "random.token")
		n := size(L, defaultTokenBytes, minTokenBytes)
		L.Push(lua.LString(base64.RawURLEncoding.EncodeToString(read(L, "random.token", n))))
		return 1
	}))

	mod.RawSetString("hex", L.NewFunction(func(L *lua.LState) int {
		needRequest(L, "random.hex")
		n := size(L, defaultTokenBytes, minTokenBytes)
		L.Push(lua.LString(hex.EncodeToString(read(L, "random.hex", n))))
		return 1
	}))

	mod.RawSetString("bytes", L.NewFunction(func(L *lua.LState) int {
		needRequest(L, "random.bytes")
		n := size(L, 0, 1)
		L.Push(lua.LString(string(read(L, "random.bytes", n))))
		return 1
	}))

	mod.RawSetString("int", L.NewFunction(func(L *lua.LState) int {
		needRequest(L, "random.int")
		lo, hi := checkExactInt(L, 1), checkExactInt(L, 2)
		if lo > hi {
			L.ArgError(1, "minimum is greater than maximum")
		}
		// rand.Int draws uniformly below its argument without modulo bias.
		n, err := rand.Int(rand.Reader, big.NewInt(hi-lo+1))
		if err != nil {
			L.RaiseError("random.int: failed")
		}
		L.Push(lua.LNumber(lo + n.Int64()))
		return 1
	}))

	mod.RawSetString("equal", L.NewFunction(func(L *lua.LState) int {
		a, b := L.CheckString(1), L.CheckString(2)
		// ConstantTimeCompare returns at once when the lengths differ, which
		// leaks only the length; token lengths are not secret.
		L.Push(lua.LBool(subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1))
		return 1
	}))

	L.SetGlobal("random", mod)
}

// checkExactInt reads argument n as a whole number a Lua number holds exactly.
func checkExactInt(L *lua.LState, n int) int64 {
	f := float64(L.CheckNumber(n))
	if f != math.Trunc(f) || math.IsNaN(f) || f < -maxExactInt || f > maxExactInt {
		L.ArgError(n, "expected a whole number between -2^53 and 2^53")
	}
	return int64(f)
}
