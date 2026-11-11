package luaapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	lua "github.com/yuin/gopher-lua"
	"golang.org/x/crypto/argon2"

	"git.initstack.org/initstack/Hoosier/internal/cpupool"
)

const (
	maxPasswordBytes = 1024 // longest password a script may hash or check
	passwordSaltLen  = 16
	passwordKeyLen   = 32

	// What verify accepts from a stored hash. The parameters in a hash are
	// untrusted (they come from a database), and memory is allocated from
	// them, so they are bounded. Weak hashes are accepted on purpose: verify
	// reports them as stale so the application can replace them.
	acceptMinMemKiB = 64
	acceptMaxMemKiB = 256 << 10 // 256 MiB
	acceptMaxTime   = 10
	acceptMaxLanes  = 4
	acceptMinSalt   = 8
	acceptMaxSalt   = 64
	acceptMinKey    = 16
	acceptMaxKey    = 64
	maxHashStrLen   = 512

	// The least memory an operator may configure for new hashes (OWASP's
	// minimum for argon2id).
	configMinMemKiB = 19 << 10
)

// PasswordParams are the argon2id costs used for new hashes.
type PasswordParams struct {
	MemoryKiB uint32
	Time      uint32
	Threads   uint8
}

// DefaultPasswordParams is the second recommended option of RFC 9106 with one
// lane: 64 MiB, 3 passes. The number of lanes does not change what a guess
// costs an attacker (memory times passes does); it only lets a defender spend
// more cores per hash, and the CPU pool already runs one hash per core.
var DefaultPasswordParams = PasswordParams{MemoryKiB: 64 << 10, Time: 3, Threads: 1}

// Validate checks parameters an operator configured. (Tests may hand Install
// smaller ones directly; Install does not call Validate.)
func (p PasswordParams) Validate() error {
	switch {
	case p.MemoryKiB < configMinMemKiB || p.MemoryKiB > acceptMaxMemKiB:
		return fmt.Errorf("password memory must be between %d and %d MiB", configMinMemKiB>>10, acceptMaxMemKiB>>10)
	case p.Time < 1 || p.Time > acceptMaxTime:
		return fmt.Errorf("password time must be between 1 and %d", acceptMaxTime)
	case p.Threads < 1 || p.Threads > acceptMaxLanes:
		return fmt.Errorf("password threads must be between 1 and %d", acceptMaxLanes)
	}
	return nil
}

func (p PasswordParams) encode(salt, key []byte) string {
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, p.MemoryKiB, p.Time, p.Threads, b64.EncodeToString(salt), b64.EncodeToString(key))
}

type parsedHash struct {
	params PasswordParams
	salt   []byte
	key    []byte
}

func paramUint(s, prefix string) (uint64, bool) {
	if !strings.HasPrefix(s, prefix) {
		return 0, false
	}
	v, err := strconv.ParseUint(s[len(prefix):], 10, 32)
	return v, err == nil
}

// parsePasswordHash reads a stored hash. It returns false for anything that is
// not a well-formed argon2id hash within the accepted bounds.
func parsePasswordHash(s string) (*parsedHash, bool) {
	if len(s) > maxHashStrLen {
		return nil, false
	}
	parts := strings.Split(s, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return nil, false
	}
	kv := strings.Split(parts[3], ",")
	if len(kv) != 3 {
		return nil, false
	}
	m, ok1 := paramUint(kv[0], "m=")
	t, ok2 := paramUint(kv[1], "t=")
	p, ok3 := paramUint(kv[2], "p=")
	if !ok1 || !ok2 || !ok3 {
		return nil, false
	}
	if m < acceptMinMemKiB || m > acceptMaxMemKiB || t < 1 || t > acceptMaxTime ||
		p < 1 || p > acceptMaxLanes || m < 8*p {
		return nil, false
	}
	enc := base64.RawStdEncoding.Strict()
	salt, err := enc.DecodeString(parts[4])
	if err != nil || len(salt) < acceptMinSalt || len(salt) > acceptMaxSalt {
		return nil, false
	}
	key, err := enc.DecodeString(parts[5])
	if err != nil || len(key) < acceptMinKey || len(key) > acceptMaxKey {
		return nil, false
	}
	return &parsedHash{params: PasswordParams{MemoryKiB: uint32(m), Time: uint32(t), Threads: uint8(p)}, salt: salt, key: key}, true
}

// staleAgainst reports whether the hash is weaker than the current settings.
func (h *parsedHash) staleAgainst(cur PasswordParams) bool {
	return h.params.MemoryKiB < cur.MemoryKiB || h.params.Time < cur.Time || h.params.Threads < cur.Threads ||
		len(h.salt) < passwordSaltLen || len(h.key) < passwordKeyLen
}

// dummySalt is used for the dummy verification, which only has to cost the
// same as a real one.
var dummySalt = make([]byte, passwordSaltLen)

// passwordJob is a hash or verify that has been checked and converted. Running
// it needs no Lua state, so it can run on another goroutine.
type passwordJob struct {
	hash bool
	pw   []byte
	ph   *parsedHash // verify only; nil means a dummy verification
}

type passwordResult struct {
	encoded   string
	ok, stale bool
}

type passwordModule struct {
	reg     *Registry
	pool    *cpupool.Pool
	params  PasswordParams
	log     *slog.Logger
	futures *futureSet
}

// installPassword adds the password module. It works only on values inside the
// application, so every application has it; the pool is what keeps it from
// being abused.
//
//	password.hash(pw)              -> "$argon2id$v=19$m=...,t=...,p=...$salt$hash"
//	password.verify(pw, hash)      -> ok, stale
//	password.hash_async(pw)        -> future (await returns what hash returns)
//	password.verify_async(pw, hash)-> future (await returns ok, stale)
//
// verify returns false, false, after the same amount of work, when hash is nil
// or not a valid hash within the accepted bounds, so a missing user and a wrong
// password cannot be told apart by timing. stale is true when the password is
// right but the hash is weaker than the current settings.
func installPassword(L *lua.LState, reg *Registry, pool *cpupool.Pool, params PasswordParams, lg *slog.Logger, fs *futureSet) {
	if lg == nil {
		lg = slog.Default()
	}
	m := &passwordModule{reg: reg, pool: pool, params: params, log: lg, futures: fs}

	syncFn := func(name string, hash bool) lua.LGFunction {
		return func(L *lua.LState) int {
			j := m.prepare(L, name, hash)
			out, err := m.run(L.Context(), j)
			return m.finish(L, name, j, out, err)
		}
	}
	asyncFn := func(name string, hash bool) lua.LGFunction {
		return func(L *lua.LState) int {
			j := m.prepare(L, name, hash)
			L.Push(m.futures.start(L, name,
				func(ctx context.Context) (any, error) { return m.run(ctx, j) },
				func(L *lua.LState, out any, err error) int { return m.finish(L, name, j, out, err) }))
			return 1
		}
	}

	mod := L.NewTable()
	mod.RawSetString("hash", L.NewFunction(syncFn("password.hash", true)))
	mod.RawSetString("verify", L.NewFunction(syncFn("password.verify", false)))
	mod.RawSetString("hash_async", L.NewFunction(asyncFn("password.hash_async", true)))
	mod.RawSetString("verify_async", L.NewFunction(asyncFn("password.verify_async", false)))
	L.SetGlobal("password", mod)
}

// prepare checks the arguments. It needs the Lua state; the work (run) does not.
func (m *passwordModule) prepare(L *lua.LState, name string, hash bool) *passwordJob {
	if !m.reg.sealed {
		L.RaiseError("%s: can only be called while handling a request", name)
	}
	if L.Context() == nil {
		L.RaiseError("%s: no request in progress", name)
	}
	pw := L.CheckString(1)
	if pw == "" {
		L.ArgError(1, "password is empty")
	}
	if len(pw) > maxPasswordBytes {
		L.ArgError(1, fmt.Sprintf("password is longer than %d bytes", maxPasswordBytes))
	}
	j := &passwordJob{hash: hash, pw: []byte(pw)}
	if !hash {
		switch v := L.Get(2); {
		case v == lua.LNil:
		default:
			s, ok := v.(lua.LString)
			if !ok {
				L.ArgError(2, "hash must be a string or nil")
			}
			if ph, ok := parsePasswordHash(string(s)); ok {
				j.ph = ph
			}
		}
	}
	return j
}

// run does the work under the pool's limits. It never touches Lua values.
func (m *passwordModule) run(ctx context.Context, j *passwordJob) (any, error) {
	var res passwordResult
	err := m.pool.Do(ctx, func() error {
		switch {
		case j.hash:
			salt := make([]byte, passwordSaltLen)
			if _, err := rand.Read(salt); err != nil {
				return err
			}
			key := argon2.IDKey(j.pw, salt, m.params.Time, m.params.MemoryKiB, m.params.Threads, passwordKeyLen)
			res.encoded = m.params.encode(salt, key)
		case j.ph == nil:
			// No usable hash: do the work a real check would, answer false.
			argon2.IDKey(j.pw, dummySalt, m.params.Time, m.params.MemoryKiB, m.params.Threads, passwordKeyLen)
		default:
			p := j.ph.params
			got := argon2.IDKey(j.pw, j.ph.salt, p.Time, p.MemoryKiB, p.Threads, uint32(len(j.ph.key)))
			res.ok = subtle.ConstantTimeCompare(got, j.ph.key) == 1
			res.stale = res.ok && j.ph.staleAgainst(m.params)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// finish turns the outcome into Lua values, or raises. It must run on the
// state's own goroutine.
func (m *passwordModule) finish(L *lua.LState, name string, j *passwordJob, out any, err error) int {
	if err != nil {
		switch {
		case errors.Is(err, cpupool.ErrBusy):
			L.RaiseError("%s: busy, too many password operations in progress", name)
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
			L.Context() != nil && L.Context().Err() != nil:
			L.RaiseError("%s: request deadline exceeded", name)
		default:
			m.log.Error("password operation failed", "op", name, "error", err.Error())
			L.RaiseError("%s: failed", name)
		}
	}
	res, _ := out.(passwordResult)
	if j.hash {
		L.Push(lua.LString(res.encoded))
		return 1
	}
	L.Push(lua.LBool(res.ok))
	L.Push(lua.LBool(res.stale))
	return 2
}
