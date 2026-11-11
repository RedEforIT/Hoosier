# Concurrency design (Milestone 3)

Status: **part A (futures) is built and verified** (`db.*_async`,
`apps.call_async`, `parallel.all`; `go test -race ./...` green 2026-11-10). Part
B1 (CPU worker pool, Go-native functions) is the next piece; B2 (named Lua
tasks) and C (background jobs) are deferred. The roadmap's earlier decision was
"coroutine-based async I/O inside one Lua state, plus named CPU tasks"; this
design replaced the first half, see "Why futures instead of coroutines".
The text below is the original proposal, kept as written.

## What problem this solves

Every request already runs on its own Lua state, and the pool has
`GOMAXPROCS` states, so independent requests use all cores. What a single
request cannot do today is wait for several things at once:

```lua
local user  = db.one("SELECT ...", { id })          -- 4 ms
local posts = db.query("SELECT ...", { id })        -- 6 ms
local stats = apps.call("stats", "GET", "/u/" .. id) -- 8 ms
-- sequential: 18 ms. Concurrent: about 8 ms.
```

That is I/O fan-out, and it is the case worth solving first. CPU parallelism
inside one request is a smaller win than it looks (see "CPU work").

## A. I/O fan-out: futures

### API

```lua
local q1 = db.query_async("SELECT ...", { id })     -- returns a future immediately
local q2 = db.one_async("SELECT ...", { id })
local s  = apps.call_async("stats", "GET", "/u/" .. id)

local posts, cols = q1:await()      -- same results as db.query
local user        = q2:await()
local stats       = s:await()

-- or collect several at once, results in argument order:
local posts_r, user, stats = parallel.all(q1, q2, s)
```

- `*_async` variants exist for `db.query`, `db.one`, `db.exec`, `apps.call`.
  They validate arguments and convert them on the Lua side, then start the Go
  operation on a goroutine and return a future.
- `future:await()` waits (the Lua state is idle anyway), converts the result to
  Lua values on the state's own goroutine, and returns exactly what the
  synchronous call returns. A failed operation raises the same sanitized error
  table as today, so `pcall(f.await, f)` works unchanged.
- `parallel.all(f1, f2, ...)` awaits in argument order and returns one value per
  future (the first value of each; call `:await()` yourself for multi-value
  results such as `db.query`'s column list). If one raises, the rest are
  canceled and the error propagates.
- A future can be awaited once. A second `await` raises.

### Rules

- **Lua values never leave the state's goroutine.** `prepare` (Lua side:
  check args, build Go values) -> `run` (any goroutine: pure Go, takes a
  `context.Context`) -> `finish` (Lua side, inside `await`: build Lua values or
  raise). The db module already has this shape (`args` / `Query` / `rows`);
  the work is splitting `op` along it.
- **Bounded.** At most 16 un-awaited futures per request (configurable, error
  beyond). Real concurrency is further capped by the db pool and
  `-workers`-sized limits on `apps.call`; waiting for a pool connection is
  bounded by the request deadline.
- **Cancellation.** Each future runs under a child of the request context. When
  the handler returns, errors out or times out, the context is canceled, so
  unawaited statements are canceled at the driver. A future that fails while
  nobody awaits it is logged, not raised.
- **Futures die with the request.** They are tied to the Lua state's use;
  `release` cancels and drains any that remain before the state returns to the
  pool, so a future can never be awaited by a later request.
- **No transactions.** `tx.*_async` does not exist. `db.*_async` inside
  `db.transaction` is refused (same reason as today's rule for pool statements:
  a different connection). A transaction's statements run in order on one
  connection.
- **`apps.call_async` keeps all `apps.call` guarantees** (permissions, depth
  limit, caller's deadline), because it calls the same `Hub.Call`.
- **Not general parallel Lua.** Only I/O runs concurrently. Lua code between
  `start` and `await` runs on the one state as usual.

### Why futures instead of coroutines

Coroutine-based fan-out (`parallel.run(fn1, fn2)`) needs I/O functions to
*yield* to a scheduler instead of blocking. That depends on three gopher-lua
behaviours. They were checked with `internal/luavm/coroutine_spike_test.go`
(2026-11-10, gopher-lua v1.1.1):

1. yielding from inside `pcall` (our documented error pattern is
   `pcall(db.exec, ...)`): **fails.** Resuming such a coroutine hits a nil
   pointer dereference inside gopher-lua, surfaced as a Lua error. This alone
   rules out yielding I/O.
2. `L.Context()` being the request context inside a coroutine: **holds**, so
   `db.*` and `apps.call` already work inside coroutines.
3. the request deadline stopping a busy loop inside a coroutine: **holds**, so
   `coroutine.wrap` is not a way around the request timeout.

Futures need none of this: no scheduler, no yield, no change to how errors are
caught, and the same parallelism for I/O. Their cost is a slightly less pretty
call shape (`_async` + `await`) and that arbitrary Lua cannot run concurrently,
which the sandbox cannot offer safely anyway (shared state `G`). If a later
gopher-lua fixes yield-across-pcall (the spike test will then fail and say so),
a `parallel.run(fn, ...)` sugar can be added on top of the same
prepare/run/finish split.

## B. CPU work

Honest framing: a pool of `GOMAXPROCS` states already keeps all cores busy
under load. Moving work to another state helps latency only when cores are
idle, and costs a copy of the arguments and result. Its real value is
isolation (heavy work cannot hold a request state) and later, background jobs.

### B1. Go-native CPU functions (recommended first)

Things the roadmap already needs in Go (password hashing, safe markdown,
later image/thumbnail work) are plain module functions. They get:

- a shared **CPU worker pool** (`GOMAXPROCS` slots, separate from the Lua state
  pool), so hashing 64 passwords at once cannot starve everything else;
- the same `*_async` / future shape as above, e.g. `password.hash_async(pw)`.

No new concept for application authors.

### B2. Named Lua tasks (`task.run`) — defer

```lua
-- app.lua
task.define("render_report", function(args) ... return result end)
-- in a handler
local out = task.run("render_report", { id = 7 })     -- start + await
local f   = task.start("render_report", { id = 7 })   -- future
```

Design if/when built: tasks run in a **separate bounded pool of states** of the
same generation (never the request pool), with arguments and results
serialized (nil, boolean, number, string, list, string-keyed map; depth and
size caps; no functions, userdata or cycles), their own deadline (default
30 s), and cancellation through the same context. A task state has no `req`.
Whether tasks get `db` is a permissions question to settle then.

Recommendation: do not build B2 until a concrete workload needs it. It adds a
second pool, a serialization format and reload interactions (tasks pinned to a
generation) for a gain that B1 and futures mostly cover.

## C. Background jobs

Out of scope here. They would sit on B2's task pool plus a queue; design after
B2 has a user.

## Build order

1. Run the spike tests and record the results here (done; see "Why futures instead of coroutines").
2. Split `luaapi/db.go` `op` into prepare/run/finish (no behaviour change,
   existing tests must stay green).
3. Futures: `future` type, `db.*_async`, `await`, `parallel.all`, limits,
   release-time cancel and drain. Tests: concurrency (timing with a fake driver
   that sleeps), error and pcall behaviour, cancel on handler return, deadline,
   no cross-request leakage, refusal inside transactions, `-race`.
4. `apps.call_async` on the same type.
5. CPU worker pool + first Go-native function (password hashing, which the
   forum list also needs).
6. Docs; benchmark an N-query handler sequential vs concurrent.

## Decisions

1. Futures (A) instead of coroutine `parallel.run`: settled by the spike
   (yield across pcall fails), roadmap updated.
2. Limit of 16 un-awaited futures per request: built as written
   (`maxPendingFutures`), shared by `db.*_async` and `apps.call_async`.
3. B2 (named Lua tasks) deferred until a real need.

Decisions 2 and 3 were not explicitly answered; the code and roadmap follow the
recommendation. Change them here if that is not what was meant.
