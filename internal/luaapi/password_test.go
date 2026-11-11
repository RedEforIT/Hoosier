package luaapi_test

import (
	"context"
	"strings"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/cpupool"
	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/luavm"
)

// Tiny costs keep the tests fast; Install does not validate them.
var testPasswordParams = luaapi.PasswordParams{MemoryKiB: 64, Time: 1, Threads: 1}

func newPasswordState(t *testing.T, pool *cpupool.Pool, params luaapi.PasswordParams) *lua.LState {
	t.Helper()
	L := luavm.New(t.TempDir())
	reg := luaapi.Install(L, luaapi.Deps{CPU: pool, Password: params})
	reg.Seal()
	L.SetContext(context.Background())
	t.Cleanup(L.Close)
	return L
}

func TestPasswordModuleIsStandard(t *testing.T) {
	L := newState(t) // no grants at all
	doLua(t, L, `
		assert(type(password) == "table", "password global")
		assert(type(password.hash) == "function" and type(password.verify) == "function")
		assert(type(password.hash_async) == "function" and type(password.verify_async) == "function")
	`)
}

func TestPasswordHashAndVerify(t *testing.T) {
	L := newPasswordState(t, cpupool.New(2, 4), testPasswordParams)
	doLua(t, L, `
		local h = password.hash("correct horse")
		assert(h:find("^%$argon2id%$v=19%$m=64,t=1,p=1%$"), h)
		local ok, stale = password.verify("correct horse", h)
		assert(ok == true and stale == false, "right password")
		local ok2, stale2 = password.verify("wrong horse", h)
		assert(ok2 == false and stale2 == false, "wrong password")
		assert(password.hash("correct horse") ~= h, "a fresh salt gives a different hash")
		assert(select("#", password.verify("x", h)) == 2, "two results")
	`)
}

func TestPasswordStaleWhenCostsWereRaised(t *testing.T) {
	old := newPasswordState(t, cpupool.New(1, 1), luaapi.PasswordParams{MemoryKiB: 64, Time: 1, Threads: 1})
	doLua(t, old, `hash = password.hash("pw")`)
	hash := old.GetGlobal("hash").String()

	stronger := newPasswordState(t, cpupool.New(1, 1), luaapi.PasswordParams{MemoryKiB: 128, Time: 2, Threads: 1})
	stronger.SetGlobal("hash", lua.LString(hash))
	doLua(t, stronger, `
		local ok, stale = password.verify("pw", hash)
		assert(ok == true and stale == true, "an older, weaker hash is stale")
		local ok2, stale2 = password.verify("nope", hash)
		assert(ok2 == false and stale2 == false, "a wrong password is never stale")
		local fresh = password.hash("pw")
		local ok3, stale3 = password.verify("pw", fresh)
		assert(ok3 and not stale3, "a hash made with the current costs is not stale")
	`)

	// And the other way round: a stronger hash is fine under weaker settings.
	doLua(t, stronger, `strong = password.hash("pw")`)
	weaker := newPasswordState(t, cpupool.New(1, 1), testPasswordParams)
	weaker.SetGlobal("strong", stronger.GetGlobal("strong"))
	doLua(t, weaker, `
		local ok, stale = password.verify("pw", strong)
		assert(ok and not stale, "stronger than needed is not stale")
	`)
}

// A stored hash is untrusted. None of these may raise, allocate what their
// parameters ask for, or come back true; each costs one dummy verification.
func TestPasswordVerifyRejectsMalformedAndHostileHashes(t *testing.T) {
	L := newPasswordState(t, cpupool.New(2, 8), testPasswordParams)
	good := "AAAAAAAAAAAAAAAAAAAAAA"                     // 16 bytes of salt, base64 without padding
	key := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" // 32 bytes
	bad := []string{
		"",
		"x",
		"plaintext-password",
		"$argon2id$v=19$m=65536,t=3,p=1$" + good, // missing key
		"$argon2id$v=19$m=4194304,t=3,p=1$" + good + "$" + key,        // 4 GiB
		"$argon2id$v=19$m=65536,t=4000000000,p=1$" + good + "$" + key, // endless passes
		"$argon2id$v=19$m=65536,t=3,p=200$" + good + "$" + key,        // too many lanes
		"$argon2id$v=19$m=65536,t=3,p=0$" + good + "$" + key,
		"$argon2id$v=19$m=0,t=3,p=1$" + good + "$" + key,
		"$argon2id$v=16$m=65536,t=3,p=1$" + good + "$" + key, // old version
		"$argon2i$v=19$m=65536,t=3,p=1$" + good + "$" + key,  // wrong variant
		"$argon2id$v=19$m=65536,t=3$" + good + "$" + key,     // missing p
		"$argon2id$v=19$t=3,m=65536,p=1$" + good + "$" + key, // wrong order
		"$argon2id$v=19$m=65536,t=3,p=1$!!!!$" + key,         // not base64
		"$argon2id$v=19$m=65536,t=3,p=1$AAAA$" + key,         // salt too short
		"$argon2id$v=19$m=65536,t=3,p=1$" + good + "$AAAA",   // key too short
		"$argon2id$v=19$m=65536,t=3,p=1$" + good + "$" + key + "$extra",
		"$argon2id$v=19$m=-5,t=3,p=1$" + good + "$" + key,
		"$argon2id$v=19$m=+65536,t=3,p=1$" + good + "$" + key,
		"$argon2id$v=19$m=65536,t=3,p=1$" + good + "$" + strings.Repeat("A", 2000),
	}
	L.SetGlobal("hashes", sliceToTable(L, bad))
	done := make(chan struct{})
	go func() {
		defer close(done)
		doLua(t, L, `
			for i, h in ipairs(hashes) do
				local ok, stale = password.verify("pw", h)
				assert(ok == false and stale == false, "hash #" .. i .. " must be refused")
			end
		`)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("rejecting hostile hashes took too long: a parameter was probably honored")
	}
}

func sliceToTable(L *lua.LState, items []string) *lua.LTable {
	t := L.CreateTable(len(items), 0)
	for _, s := range items {
		t.Append(lua.LString(s))
	}
	return t
}

func TestPasswordVerifyWithNilHashIsAFalseAnswer(t *testing.T) {
	L := newPasswordState(t, cpupool.New(1, 1), testPasswordParams)
	doLua(t, L, `
		local ok, stale = password.verify("pw", nil)
		assert(ok == false and stale == false)
		local ok2, stale2 = password.verify("pw")   -- no second argument
		assert(ok2 == false and stale2 == false)
	`)
	mustFail(t, L, `password.verify("pw", 5)`, "string or nil")
	mustFail(t, L, `password.verify("pw", {})`, "string or nil")
}

func TestPasswordArgumentChecks(t *testing.T) {
	L := newPasswordState(t, cpupool.New(1, 1), testPasswordParams)
	mustFail(t, L, `password.hash("")`, "password is empty")
	mustFail(t, L, `password.hash(nil)`, "string expected")
	mustFail(t, L, `password.hash({})`, "string expected")
	mustFail(t, L, `password.verify("", "x")`, "password is empty")
	mustFail(t, L, `password.hash(string.rep("a", 1025))`, "longer than 1024")
	mustFail(t, L, `password.hash_async(string.rep("a", 1025))`, "longer than 1024")
	doLua(t, L, `
		assert(password.hash(string.rep("a", 1024)):find("^%$argon2id"), "1024 bytes is allowed")
		assert(password.hash("pässwörd 🔑 日本語"):find("^%$argon2id"), "non-ASCII is allowed")
	`)
}

func TestPasswordFuturesThroughParallelAll(t *testing.T) {
	L := newPasswordState(t, cpupool.New(2, 8), testPasswordParams)
	doLua(t, L, `
		local h = password.hash("pw")
		local a = password.verify_async("pw", h)
		local b = password.verify_async("other", h)
		local c = password.hash_async("new")
		local ra, rb, rc = parallel.all(a, b, c)
		assert(ra == true, "first")
		assert(rb == false, "second")
		assert(type(rc) == "string" and rc:find("^%$argon2id"), "third")

		local ok, stale = password.verify_async("pw", h):await()
		assert(ok == true and stale == false, "await returns both values")
		assert(password.verify("new", rc), "the async hash verifies")
	`)
}

func TestPasswordIsBusyWhenThePoolHasNoRoom(t *testing.T) {
	pool := cpupool.New(1, 0)
	hold := make(chan struct{})
	started := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_ = pool.Do(context.Background(), func() error {
			close(started)
			<-hold
			return nil
		})
	}()
	waitFor(t, started, "the pool to be occupied")
	defer func() { close(hold); <-finished }()

	L := newPasswordState(t, pool, testPasswordParams)
	mustFail(t, L, `password.hash("pw")`, "busy")
	mustFail(t, L, `password.verify("pw", nil)`, "busy")
	doLua(t, L, `
		local f = password.hash_async("pw") -- starting is fine; the failure comes at await
		local ok, e = pcall(f.await, f)
		assert(not ok and tostring(e):find("busy"), tostring(e))
	`)
}

func TestPasswordWaitEndsWithTheRequestDeadline(t *testing.T) {
	pool := cpupool.New(1, 4)
	hold := make(chan struct{})
	started := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_ = pool.Do(context.Background(), func() error {
			close(started)
			<-hold
			return nil
		})
	}()
	waitFor(t, started, "the pool to be occupied")
	defer func() { close(hold); <-finished }()

	L := newPasswordState(t, pool, testPasswordParams)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	L.SetContext(ctx)
	mustFail(t, L, `password.hash("pw")`, "request deadline exceeded")
}

func TestPasswordOnlyWhileHandlingARequest(t *testing.T) {
	L := luavm.New(t.TempDir())
	t.Cleanup(L.Close)
	reg := luaapi.Install(L, luaapi.Deps{CPU: cpupool.New(1, 1), Password: testPasswordParams})
	// Not sealed yet: this is what app.lua sees while the application loads.
	mustFail(t, L, `password.hash("pw")`, "while handling a request")
	reg.Seal()
	mustFail(t, L, `password.hash("pw")`, "no request in progress")
}

func TestPasswordParamsValidate(t *testing.T) {
	if err := luaapi.DefaultPasswordParams.Validate(); err != nil {
		t.Errorf("the defaults must be valid: %v", err)
	}
	bad := []luaapi.PasswordParams{
		{MemoryKiB: 1024, Time: 3, Threads: 1},      // under the 19 MiB floor
		{MemoryKiB: 512 << 10, Time: 3, Threads: 1}, // over the 256 MiB ceiling
		{MemoryKiB: 64 << 10, Time: 0, Threads: 1},
		{MemoryKiB: 64 << 10, Time: 11, Threads: 1},
		{MemoryKiB: 64 << 10, Time: 3, Threads: 0},
		{MemoryKiB: 64 << 10, Time: 3, Threads: 9},
	}
	for _, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("%+v passed Validate, want an error", p)
		}
	}
}
