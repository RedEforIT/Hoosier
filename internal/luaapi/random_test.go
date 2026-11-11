package luaapi_test

import (
	"context"
	"testing"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/luavm"
)

func newRandomState(t *testing.T) *lua.LState {
	t.Helper()
	L := luavm.New(t.TempDir())
	reg := luaapi.Install(L, luaapi.Deps{})
	reg.Seal()
	L.SetContext(context.Background())
	t.Cleanup(L.Close)
	return L
}

func TestRandomModuleIsStandard(t *testing.T) {
	L := newState(t) // no grants at all
	doLua(t, L, `
		assert(type(random) == "table", "random global")
		for _, f in ipairs{"token", "hex", "bytes", "int", "equal"} do
			assert(type(random[f]) == "function", f)
		end
	`)
}

func TestRandomTokenAndHex(t *testing.T) {
	L := newRandomState(t)
	doLua(t, L, `
		local t = random.token()
		assert(#t == 43, "32 bytes are 43 URL-safe characters, got " .. #t)
		assert(not t:find("[^%w_%-]"), "only A-Z a-z 0-9 - _: " .. t)
		assert(#random.token(16) == 22 and #random.token(1024) == 1366)

		local h = random.hex()
		assert(#h == 64 and not h:find("[^0-9a-f]"), h)
		assert(#random.hex(16) == 32)

		local seen = {}
		for i = 1, 200 do
			local x = random.token()
			assert(not seen[x], "repeated token")
			seen[x] = true
		end
	`)
}

func TestRandomBytes(t *testing.T) {
	L := newRandomState(t)
	doLua(t, L, `
		assert(#random.bytes(1) == 1 and #random.bytes(1024) == 1024)
		assert(random.bytes(32) ~= random.bytes(32))
		-- 8192 random bytes contain every byte value (the chance of missing one is about 1e-11)
		local seen, n = {}, 0
		for i = 1, 8 do
			local s = random.bytes(1024)
			for j = 1, #s do
				local c = s:byte(j)
				if not seen[c] then seen[c] = true; n = n + 1 end
			end
		end
		assert(n == 256, "saw " .. n .. " distinct byte values")
	`)
}

func TestRandomIntRangeAndSpread(t *testing.T) {
	L := newRandomState(t)
	doLua(t, L, `
		assert(random.int(5, 5) == 5, "a single value")
		local counts = {0, 0, 0, 0, 0, 0}
		for i = 1, 6000 do
			local d = random.int(1, 6)
			assert(d >= 1 and d <= 6 and d == math.floor(d), d)
			counts[d] = counts[d] + 1
		end
		for d = 1, 6 do
			-- expected 1000 each; 700 to 1300 is about 10 standard deviations
			assert(counts[d] > 700 and counts[d] < 1300, "face " .. d .. " came up " .. counts[d] .. " times")
		end
		for i = 1, 200 do
			local x = random.int(-3, 3)
			assert(x >= -3 and x <= 3)
		end
		local big = random.int(0, 2^53)
		assert(big >= 0 and big <= 2^53)
		local lowest = random.int(-2^53, 2^53)
		assert(lowest >= -2^53 and lowest <= 2^53)
	`)
}

func TestRandomEqual(t *testing.T) {
	L := newRandomState(t)
	doLua(t, L, `
		assert(random.equal("abc", "abc") == true)
		assert(random.equal("abc", "abd") == false)
		assert(random.equal("abc", "ab") == false)
		assert(random.equal("", "") == true)
		assert(random.equal("a\0b", "a\0c") == false, "binary strings")
		assert(not pcall(random.equal, "a"), "two arguments required")
		assert(not pcall(random.equal, "a", 1 == 1), "strings only")
	`)
}

func TestRandomArgumentChecks(t *testing.T) {
	L := newRandomState(t)
	doLua(t, L, `
		local function fails(f, ...)
			local ok, err = pcall(f, ...)
			assert(not ok, "expected an error")
			return tostring(err)
		end
		fails(random.token, 15)       -- weaker than 128 bits
		fails(random.token, 1025)
		fails(random.token, 0)
		fails(random.token, -1)
		fails(random.token, 16.5)
		fails(random.token, 0/0)
		fails(random.token, 1/0)
		fails(random.token, "many")
		fails(random.hex, 8)
		fails(random.bytes)
		fails(random.bytes, 0)
		fails(random.bytes, 1025)
		fails(random.int)
		fails(random.int, 1)
		fails(random.int, 2, 1)       -- minimum above maximum
		fails(random.int, 0.5, 3)
		fails(random.int, 0, 2.5)
		fails(random.int, 0, 2^54)
		fails(random.int, -2^54, 0)
		fails(random.int, 0, 0/0)
		fails(random.int, 0, 1/0)
	`)
}

// A value made while app.lua loads would differ in every pooled state, so the
// generator is closed until the application is sealed.
func TestRandomRefusedWhileLoading(t *testing.T) {
	L := luavm.New(t.TempDir())
	luaapi.Install(L, luaapi.Deps{}) // not sealed
	L.SetContext(context.Background())
	t.Cleanup(L.Close)
	doLua(t, L, `
		for _, name in ipairs{"token", "hex"} do
			local ok, err = pcall(random[name])
			assert(not ok and tostring(err):find("while handling a request"), name .. ": " .. tostring(err))
		end
		assert(not pcall(random.bytes, 16))
		assert(not pcall(random.int, 1, 2))
		assert(random.equal("a", "a"), "equal needs no randomness, so it still works")
	`)
}
