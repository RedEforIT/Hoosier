# Password hashing and the CPU worker pool (Milestone 3)

Status: **written, not yet run** (see `progress.md`). Decisions below were
settled as "whatever is most secure"; where the build differs from the first
draft, the section says so.

Per the roadmap rule on grants, `password` works only on values inside the app,
so it is a standard module: present in every app, no grant needed. The pool is
what keeps it from being abused.

## Algorithm

argon2id from `golang.org/x/crypto/argon2` (pure Go, no cgo). It is a new
dependency; the standard library has no password hash. `golang.org/x/crypto`
also pulls in `golang.org/x/sys`.

## Lua API

```lua
local hash = password.hash(pw)                 -- string, PHC format
local ok, stale = password.verify(pw, hash)    -- ok: boolean, stale: boolean
local f = password.hash_async(pw)              -- futures, same rules as db.*_async
local f = password.verify_async(pw, hash)      -- f:await() -> ok, stale
```

- `hash` returns a self-describing string:
  `$argon2id$v=19$m=65536,t=3,p=1$<salt>$<hash>` (base64 without padding, as in
  the reference implementation). A random 16-byte salt from `crypto/rand`, a
  32-byte output. The parameters travel with the hash, so they can be raised
  later and old hashes still verify.
- `verify` compares in constant time (`crypto/subtle`). `stale` is true when
  the hash was made with weaker parameters than the current ones, so a login
  handler can re-hash and store the new value after a successful check:

  ```lua
  local ok, stale = password.verify(req.form.password, user.hash)
  if ok and stale then
      db.exec("UPDATE users SET hash = ? WHERE id = ?", { password.hash(req.form.password), user.id })
  end
  ```
- `password.verify(pw, nil)` (no such user) runs a dummy verification with the
  current parameters and returns `false, false`, so "unknown user" and "wrong
  password" cost the same time.
- A malformed hash, or one outside the bounds below, makes `verify` run a dummy
  verification and return `false, false`, never raise (a bad value in a database
  must not be able to produce a 500 for a login form, and it must not be
  distinguishable by timing from a wrong password).
- Errors (raised): `pw` not a string; empty `pw`; `pw` longer than 1024 bytes
  (the limit keeps a request body from becoming a CPU and memory cost);
  `password: busy` when the queue is full; `password: request deadline
  exceeded` when the deadline passes while waiting.

## Hostile hashes

The parameters in a stored hash are untrusted input: a crafted value such as
`m=4194304` would make `verify` allocate 4 GiB. `verify` therefore parses the
string and refuses, as "malformed", any hash outside fixed bounds: `m` between
64 KiB and 256 MiB, `t` between 1 and 10, `p` between 1 and 4, salt 8 to 64
bytes, output 16 to 64 bytes, string at most 512 bytes. Weak hashes are
accepted on purpose and reported as `stale`. The bounds are constants, not
flags. Operators' configured costs for *new* hashes are checked separately by
`PasswordParams.Validate`: memory 19 MiB to 256 MiB (19 MiB is OWASP's minimum
for argon2id), `t` 1 to 10, `p` 1 to 4.

Known limit: a stored hash with `m` = 256 MiB is accepted, so in the worst case
the pool's slots use up to four times the configured memory budget. Hashes come
from the application's own database, which is inside its trust boundary.

## Parameters

Defaults: **m = 64 MiB, t = 3, p = 1.** This is the second recommended option
of RFC 9106 with one lane instead of four. `p = 1` because the pool already
runs one hash per core; extra lanes would compete with the other slots for the
same cores. Flags: `-password-memory-mib` and `-password-time` (bounded by the
same limits as above). Tests use tiny parameters so the suite stays fast.

The time per hash is not measured yet. Expect tens of milliseconds to roughly
a hundred on one modern core; I will measure it and record it in `progress.md`
rather than guess.

## The worker pool (`internal/cpupool`)

One pool per server, shared by all apps and all Lua states, and separate from
the Lua state pool.

- **Slots are chosen by memory, not only by cores:**
  `slots = min(GOMAXPROCS, budget / memory per hash)`, at least 1. Budget flag
  `-cpu-memory-budget-mib`, default 256. With the default hash (64 MiB) that
  is 4 concurrent hashes on a machine with 4 or more cores, so peak hashing
  memory is about 256 MiB however many requests arrive.
- **Bounded waiting.** `Do(ctx, fn)` takes a slot or waits for one. At most
  `4 × slots` callers may wait; beyond that it fails at once with `busy`
  (surfaced as `password: busy`), so a flood cannot pile up requests that each
  hold a Lua state. A waiter gives up when its context ends.
- **No mid-run cancellation.** argon2 cannot be interrupted. The context is
  checked before the work starts; once running, it finishes (about a tenth of
  a second) and the result is discarded if nobody is waiting. A canceled
  future therefore frees its slot a moment later, not instantly.
- **Panics** inside `fn` are recovered and returned as an error.
- The synchronous `password.hash` and `verify` also go through the pool, so the
  slot and queue limits hold for them too; they just block the calling state
  while they wait. `*_async` return futures from `luaapi/future.go`, counting
  toward the same limit of 16 per request.
- `luaapi.Deps` gets a `CPU *cpupool.Pool` and the password parameters.
  `cmd/hoosier` builds one pool and passes it to every app. If it is nil
  (tests, embedding), `Install` makes a private small pool, so the module
  always exists.

## Not in this step

- Secure random tokens (`random.token(n)`): a separate, tiny module, also
  standard. Listed on the roadmap next to password hashing.
- Other CPU functions on the pool (markdown, thumbnails): they reuse
  `cpupool.Do` later.
- Peppering and hash migration from other formats.

## Tests (planned)

Round trip; wrong password; `stale` after changing parameters; the bounds
(oversized `m`, `t`, `p`, truncated or garbled strings all give
`false, false`); hash differs for the same password (salt); `verify(pw, nil)`;
length limits; pool never runs more than `slots` at once (counted with an
atomic); queue limit gives `busy`; waiting caller leaves on context cancel;
panic in `fn`; futures: `hash_async` / `verify_async` through `parallel.all`,
limit shared with `db.*_async`; `-race`.

## Decisions (settled: most secure)

1. Defaults m = 64 MiB, t = 3, p = 1, pool budget 256 MiB: kept. 64 MiB / t = 3
   is the second recommended option in RFC 9106; higher `m` or `t` can be
   configured up to the bounds. `p = 1` costs an attacker the same as more
   lanes, since guess cost is memory times passes.
2. Maximum password length 1024 bytes: kept (argon2 has no 72-byte truncation).
3. `password.verify(pw, nil)` as the dummy-verify convention: kept, and extended
   to malformed or out-of-bounds stored hashes.

Built as: `internal/cpupool` (a semaphore with a bounded wait queue that runs the
job on the caller's goroutine, not a set of worker goroutines), `luaapi/password.go`.
The flags `-password-memory-mib`, `-password-time` and `-cpu-memory-budget-mib`
in `cmd/hoosier` set the costs and the pool for the whole process.

## Measured (2026-11-10)

Apple M1 Pro, darwin/arm64, Go 1.27.3, defaults (64 MiB, t = 3, p = 1, pool of 4
slots). `go test -run '^$' -bench Password -benchmem -cpu 1,4,8 ./internal/luaapi/`;
argon2id plus the pool, no Lua. Eight to thirty iterations per case, so expect
run-to-run noise.

| Case | Time per op | Memory per op |
|---|---|---|
| hash, one at a time | 132 to 145 ms | 67 MB |
| verify, one at a time | 132 to 145 ms | 67 MB |
| hash, many callers, 1 core | 143 ms | 67 MB |
| hash, many callers, 4 cores | 37 ms (about 3.8x) | 67 MB |
| hash, many callers, 8 cores | 38 ms | 67 MB |

Readings: one hash costs about 135 ms, and the server as a whole does about 26
per second with the default pool. Eight cores are no faster than four because
the default budget (256 MiB / 64 MiB) allows four hashes at once; that is the
limit working as designed. More throughput costs memory: 64 MiB per extra slot,
through `-cpu-memory-budget-mib`. Not measured: a Lua handler end to end, and
the cost of a request that has to wait in the queue.
