# Rate limiting

Status: **approved (recommendations taken). Step 1, `internal/ratelimit`, is written but not yet run; steps 2 to 4 are not started.**

## Why

`apps/login` accepts as many password guesses as a client can send. Argon2 makes
each guess cost the server about 135 ms and 64 MiB, so unlimited guesses are also
a way to exhaust the CPU pool. A forum needs the same tool for posting, search and
sign-ups. The runtime owns the counters (Go, shared by every Lua state and
application, bounded memory); Lua decides what to count and what to do about it.

## API

A limiter is declared while `app.lua` loads, like a route:

```lua
local login_by_ip   = ratelimit.new { name = "login-ip",   limit = 20, per = 600 }  -- 20 failures per 10 minutes
local login_by_name = ratelimit.new { name = "login-name", limit = 5,  per = 900 }

app.post("/login", function(req)
    local name = req.form.name or ""
    local ip_key, name_key = req.remote_addr, name:lower()

    local ok1, wait1 = login_by_ip:allowed(ip_key)
    local ok2, wait2 = login_by_name:allowed(name_key)
    if not (ok1 and ok2) then
        return res.header(res.text("Too many attempts. Try again later.", 429),
                          "Retry-After", tostring(math.max(wait1 or 0, wait2 or 0)))
    end

    if not password.verify(...) then
        login_by_ip:hit(ip_key)
        login_by_name:hit(name_key)
        return ...401...
    end
    login_by_name:reset(name_key)
    ...
end)
```

- `ratelimit.new{ name, limit, per }`: `limit` events per `per` seconds, with a
  burst of up to `limit`. Whole numbers, `limit` 1 to 1,000,000, `per` 1 to
  86,400. `name` is a short token, unique within the application. Only while the
  application loads. Unknown options are errors.
- `l:hit(key)` records one event and returns `allowed, retry_after`
  (`retry_after` is whole seconds, rounded up, or `nil` when allowed). Use it
  when every attempt counts (posting, sign-up, search).
- `l:allowed(key)` asks the same question without recording anything. Pair it
  with `hit` after a *failure* so that counting failures only is possible: a
  correct login does not use up the allowance, and (see below) an attacker cannot
  lock a victim out of the correct password by spending the victim's allowance
  on successful-looking requests.
- `l:reset(key)` forgets a key (after a successful login).
- Keys are strings of at most 256 bytes; anything else is an error. The runtime
  hashes `application + limiter + key` (SHA-256, 16 bytes kept), so memory per
  entry does not depend on the key and one application cannot touch another's
  counters.
- A refused `hit` does not push the allowance further away: a client that keeps
  hammering is not punished for longer than the window.

`ratelimit` needs no grant: like `password` and `random` it works on values in
the process. No `Set-Cookie`, no network, no files.

## Algorithm

GCRA (generic cell rate algorithm): one number per key, the "theoretical arrival
time" `tat`. Emission interval `T = per / limit`; an event at `now` is allowed
when `max(tat, now) - now <= per - T`, and then `tat = max(tat, now) + T`.
Exact, no sliding-window bookkeeping, a burst of `limit` then a steady rate of
`limit` per `per`. An entry whose `tat <= now` is equal to no entry, so it can be
dropped at any time.

## Store

- One process-wide store (like the session store), sharded (16 shards, a mutex
  each), entries `{key [16]byte, tat int64}` plus map overhead, charged at 128
  bytes each.
- Bound: `-ratelimit-memory-mib` (default 16, which is about 130,000 keys).
  Expired entries are swept every minute and whenever a shard is full.
- When it is full of live entries, the entries closest to expiry are evicted
  first (they are the ones a client has nearly earned back). Known limit, written
  down rather than hidden: an attacker with more distinct keys than the store
  holds (a botnet against a per-IP limiter) can push real entries out. A
  per-account limiter keyed on the account name is the second line for exactly
  that reason, and a reverse proxy or firewall is the first.
- In memory, per process: lost on restart, not shared between servers.
- Limiter parameters are part of the store key, so a reload that changes `limit`
  or `per` starts that limiter from zero instead of misreading old counters.
- The clock comes from `Deps.Clock` (as `time` and sessions do), so tests are
  deterministic.

## Behind a reverse proxy

`req.remote_addr` is the address of whoever opened the connection. Behind a
proxy it is the proxy's, and an IP limiter would throttle every visitor
together. Trusting `X-Forwarded-For` safely needs a list of trusted proxies
(`-trusted-proxy` flag, taking the rightmost address that is not trusted).
That is the "`req.secure` / proxy trust" item already on the list and is a
prerequisite for deploying behind nginx; it is **not** part of this step. Until
it exists, key by `req.remote_addr` only when Hoosier faces clients directly,
and say so in the docs.

## Failure modes

- A store error cannot happen (in memory); a full store evicts, it does not refuse.
- If the limiter is misused (bad key, bad options) it raises a Lua error, which
  is a 500 and a log line. It never fails open silently.

## Build order

1. `internal/ratelimit`: store and GCRA, tests (burst, steady rate, retry_after,
   `allowed` does not charge, refused `hit` does not extend, reset, expiry and
   sweep, byte budget, eviction order, separate applications and limiters,
   concurrency under `-race`).
2. `luaapi/ratelimit.go`: `ratelimit.new`, the limiter methods, validation,
   `Deps.RateLimits`, `appmgr.Config.RateLimits`, `-ratelimit-memory-mib`.
3. Use it in `apps/login` (per IP and per name, failures only), test the 429
   and `Retry-After` through `ServeHTTP`.
4. Docs: LUA_API `ratelimit` section, README.

## Decisions needed

1. **API and counting.** `new` / `hit` / `allowed` / `reset` with GCRA, as above
   (recommended), instead of a single `ratelimit.check(name, key, limit, per)`
   call. The declared object makes limits visible in one place and lets the
   runtime validate them once.
2. **Storage.** In memory, bounded by `-ratelimit-memory-mib` (default 16),
   evicting the entries closest to expiry, lost on restart (recommended). A
   MariaDB-backed limiter for several servers is a later step.
3. **Grant.** Standard module, no grant (recommended).
4. **Proxy trust.** Leave it for its own step and document that IP limits are
   only right without a proxy (recommended), or build `-trusted-proxy` first.
