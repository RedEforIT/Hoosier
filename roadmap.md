# Hoosier Roadmap

Legend: `[ ]` not started, `[~]` in progress, `[x]` done. "Done" means written AND verified by `go test`, unless noted.

## Decisions (agreed)

- **Language split:** Go owns infrastructure, Lua owns application code.
- **Lua VM:** gopher-lua (Lua 5.1 semantics, pure Go, no cgo). Revisit with a benchmark spike against golua before M3 relies on it.
- **Parallelism:** I/O fan-out through futures (`*_async`, `future:await`, `parallel.all`), not coroutines: gopher-lua cannot resume a coroutine that yielded inside `pcall` (spike, 2026-11-10). CPU work first as Go-native functions on a shared worker pool; named Lua tasks (`task.run`, serialized args, no closures sent across states) deferred until a workload needs them. See `docs/CONCURRENCY_DESIGN.md`.
- **Isolation:** in-process first for trusted apps. APIs are written against a `Backend` interface so untrusted extensions can move out-of-process later (M4).
- **Database:** MariaDB first (via `go-sql-driver/mysql`, parameterized SQL only, no query builder yet).
- **Files and data:** raw files (uploads, generated documents) live in S3-compatible object storage and nowhere else; MariaDB holds the database records, including file metadata. The runtime never writes application data to local disk (no temp files, no spool, no cache directory). Application source, static assets, TLS files and configuration are deployment content and stay on disk. Design in `docs/STORAGE_DESIGN.md`.
- **Reload:** generation-based. New pool is built and swapped atomically, old pool drains by refcount, failed reload keeps old generation serving.
- **Sandbox:** whitelist of Lua libs, never a blacklist. Capabilities enforced by *not injecting* modules an app has no right to.
- **What needs a grant:** a module is injected without a grant only if it works purely on values inside the app (`html`, `json`, `time`, `log`, `password`, ...). Anything that reaches the OS, the network, the filesystem or a database (`db`, `apps`, later outbound HTTP, email, file writes) needs a default-deny grant in a global file, otherwise its global does not exist.

## Milestone 1: Minimal runtime

- [x] Project scaffold, `go.mod`, directory layout
- [x] `safepath`: root resolution, traversal and symlink-escape protection
- [x] `router`: patterns (`:param`, `*wildcard`), 404/405, HEAD to GET
- [x] `luavm`: sandboxed gopher-lua state (whitelisted libs, confined `require`, `string.rep` cap, global freeze, context deadline)
- [x] `luaapi`: `app.get/post/put/patch/delete`
- [x] `luaapi`: `html` builder (escaping, attribute rules, URL scheme checks, `html.raw`, `html.page`)
- [x] `luaapi`: `json` (encode/decode/call), `res` helpers, `log`
- [x] `luaapi`: request table (`req.params/query/headers/form/body`)
- [x] `appmgr`: bounded state pool, route table, timeouts, error handling, no internal leaks
- [x] `server`: HTTP(S) server, request IDs, static files (ETag, nosniff, no dotfiles), graceful shutdown (shutdown path itself is not covered by a test)
- [x] `cmd/hoosier`: `serve` command and flags (flag errors tested; a live start/stop is not)
- [x] Example app (`apps/example`), covered by `server/example_test.go`
- [x] Tests: router, safepath, sandbox, html escaping, json, server integration
- [x] Docs: README, ARCHITECTURE, LUA_API
- [x] **Verified by running `go test -race ./...`** (2026-11-09, Go 1.27.3, darwin/arm64; all packages pass)

## Milestone 2: Application environment

- [x] Multiple applications (directory per app, host/prefix mounting): `server.Sites`, repeatable `-app`, mounts from `hoosier.toml`; verified (`go test -race ./...`). Gap: apps have no helper to learn their own prefix for building links
- [x] Per-app configuration file (TOML, `hoosier.toml`): `internal/config` verified; entry, name, limits, mount, docroot and index wired into `cmd serve`
- [x] Application isolation: apps cannot reach each other unless the global permissions file (TOML, default-deny) grants it; the cross-app module (`apps.call`) is only injected into apps that have a grant. Verified 2026-11-09 (`gofmt`, `go vet`, `go test -race ./...` green): `luaapi/apps.go`, `appmgr/call.go`, `internal/hub`, `serve -permissions`. Gap: the aux (404/500) handler of a callee runs under a fresh deadline, not the caller's remainder
- [x] Global permissions file parser (`config.Permissions`): verified with tests; wired into `serve -permissions` and `hub`, verified
- [x] nginx-style document root: `<app>/public/` (configurable `docroot`), `index` directive (default `index.lua`, `index.html`), `.lua` files run as handlers at their URL, whitelisted static types served as-is, directory redirect, explicit `app.lua` routes win over files; verified (`go test -race ./...`). Gaps: no gzip yet, Lua source is recompiled on every request (no per-state cache), docroot directory resolved once at load
- [x] (verified: `gofmt`, `go vet`, `go test -race ./...` green) Raw embedding plus Lua builders for all three: `css` and `js` modules next to `html` (`css.raw`/`js.raw` for verbatim text, Lua-table builders for stylesheets, `js.data(v)` for safely embedding JSON), `html.style`/`html.script` accepting them
- [x] Middleware (`app.use`)
- [x] Custom 404/500 handlers (`app.not_found`, `app.on_error`)
- [x] Generation-based hot reload with drain: `appmgr.App.Reload` / `Watch`, `serve -watch`, SIGHUP; verified (tests green under `-race`, hand-tested)
- [x] Reload failure keeps old generation: covered by `reload_test.go`; verified
- [x] Gzip for static assets (`internal/staticfile`: used by `static/` and the document root; text-like types, 1 KiB to 4 MiB, bounded in-memory cache, own weak ETag, `Vary`, never for Range requests or Lua responses). Verified 2026-11-09 (`go test -race ./...` green)
- [ ] Brotli: needs a third-party dependency; not planned for now
- [ ] `go:embed` for built-in assets (scope to be decided: nothing is served from the binary yet)
- [x] Richer HTML helpers: `html.classes`, `html.each`, `html.page{ body = {...} }`, and a documented component/layout pattern (plain Lua modules with `require`). Verified 2026-11-09 (`go test -race ./...` green). Not done: form helpers (`select`/options, CSRF field; wait for M4), `url` building helpers

## Needed before a forum could be built (not scheduled yet)

Gaps found when sizing a forum on Hoosier. M3 (database) and M4 (sessions, cookies, CSRF) already cover part of it; these are not on any milestone yet:

- [x] Password hashing: `password.hash`/`verify`/`hash_async`/`verify_async` (argon2id, constant-time compare) on a shared `internal/cpupool`, operator flags `-password-memory-mib`, `-password-time`, `-cpu-memory-budget-mib`. Verified 2026-11-10 (`go test -race ./...` green). Time per hash about 135 ms at the defaults (`docs/PASSWORD_DESIGN.md`)
- [x] `random` module (`token`, `hex`, `bytes`, `int`, `equal`). Verified 2026-11-10 (`go test -race ./...` green)
- [x] `time` module (`time.now`, `now_ms`, `clock`, `format` with strftime-style directives, `iso`, `http`, `date`, `parse`, optional IANA zones; injectable clock for tests). Verified 2026-11-10 (`go test -race ./...` green)
- [ ] Safe markdown (or BBCode) to HTML, rendered in Go with sanitizing
- [~] Rate limiting and flood-control helper: design drafted 2026-11-10 in `docs/RATELIMIT_DESIGN.md` (GCRA, `ratelimit.new` / `hit` / `allowed` / `reset`, bounded in-memory store), waiting for approval. Proxy trust (`-trusted-proxy`) is a separate prerequisite for IP limits behind a reverse proxy
- [ ] Outbound email (verification, resets, notifications)
- [~] Uploads: replaced by the S3 design (`docs/STORAGE_DESIGN.md`): multipart parsed in memory by our own part reader (never net/http's form parser, which spills to disk) into `req.form` / `req.files`, written through to S3; presigned direct uploads for big files. Multipart (`req.files`, text fields in `req.form`), the route option `max_body` and the upload memory budget (`-upload-memory-mib`) are written and verified (`go test -race ./...` green and fuzz runs clean, 2026-11-10); presigned direct uploads for big files are not built
- [ ] Search (a first version could use MariaDB fulltext)
- [ ] A helper for an app to learn its own mount prefix when building links (also listed under M2)

## Milestone 3: Concurrency

- [~] gopher-lua vs golua benchmark spike. Step 1 done: gopher-lua baseline through the real pipeline (`appmgr/bench_test.go`, numbers in progress.md), plus GC profiling and tuning. Step 2 (the same workloads on golua) is low priority: profiles show allocation and GC, not VM speed, limit throughput. Needs a decision on which golua, see progress.md
- [ ] Task scheduler
- [x] I/O fan-out via futures: `db.query_async`, `db.one_async`, `db.exec_async`, `apps.call_async`, `future:await`, `parallel.all`; at most 16 un-awaited futures per request, canceled with the request; refused inside transactions and coroutines. Design in `docs/CONCURRENCY_DESIGN.md` (replaces coroutine `parallel.run`; the coroutine spike is pinned by `luavm/coroutine_spike_test.go`). Verified 2026-11-10 (`go test -race ./...` green) against fake drivers and a fake app caller. Not done: a benchmark of an N-query handler sequential vs concurrent (the real-MariaDB test now exists for the pool, not for the futures)
- [ ] Named CPU tasks (`task.run`) with serialized args
- [ ] Background jobs
- [x] MariaDB connection pooling, parameterized queries from Lua (`db.query`, `db.one`, `db.exec`, `db.transaction`). Verified 2026-11-10 (`go test -race ./...` green) against a fake driver: `internal/db`, `luaapi/db.go`, `config.Databases` (`-databases` file, DSN from an environment variable, default-deny), DSN hardening and error classifier in `cmd/hoosier/database.go`. Verified against a real MariaDB server 2026-11-10 (`cmd/hoosier/database_live_test.go` and `TestLiveMariaDB`, opt-in via `HOOSIER_TEST_DSN`): value types, error kinds, transactions, timeouts and cancel, row cap, stacked statements refused, lock timeout, deadlock, small-pool concurrency, start-up path. Not tried: MySQL itself, TLS connections, a server restart under load
- [ ] Per-app resource limits (concurrency, queue depth, body size, CPU time)
- [ ] Benchmark harness skeleton

## Milestone 4: Security

- [~] Capability model (per-app grants, module injection). `apps` and `db` are already injected only with a grant; this item is the unified model, deliberately not built (see Decisions)
- [x] Secure cookies: `req.cookies`, `res.cookie`, `res.cookie_delete` (Secure always, no Domain, Path = mount prefix, SameSite Lax or Strict, `__Host-` rules, `-insecure-cookies` for development); verified 2026-11-10 (`go test -race ./...` green). Design in `docs/SESSIONS_DESIGN.md`
- [x] Server-side sessions (`session.middleware`, `renew`, `destroy`, bounded in-memory store `-session-memory-mib`; MariaDB store later). Verified 2026-11-10 (`go test -race ./...` green)
- [x] CSRF helpers: Origin check for every app (`http.CrossOriginProtection` in `server.handle`), per-session token (`csrf.token`, `html.csrf_field`, `X-CSRF-Token` header, `session.middleware{ csrf = false }`). Verified 2026-11-10 (`go test -race ./...` green). Open: a way to trust other origins; `csrf.check` for applications without `session.middleware` was dropped (no session, nothing to check)
- [ ] Worker-process prototype for untrusted extensions (Unix socket RPC, supervisor holds credentials)
- [ ] `setrlimit` per worker process (memory limit substitute)
- [ ] OpenBSD `pledge`/`unveil` (build-tagged, based on measured syscalls)
- [ ] Replace path checks with `os.Root` (Go 1.24+) to close symlink TOCTOU race
- [ ] Security test suite and written threat model

## Milestone 5: Production infrastructure

- [ ] WebSockets
- [ ] Caching (`cache` module)
- [~] Object/file storage API (S3 only, no disk): design v2 drafted 2026-11-10 in `docs/STORAGE_DESIGN.md` (write-through to S3, bounded read-through RAM cache with TTL and ETag revalidation, `storage` module with a `-storage` grant file, `res.file` zero-copy serving, uploads through the server with an in-memory upload budget, presigned direct transfers for big files, a no-disk scan test), approved 2026-11-10. Step 1 verified 2026-11-10 (`go test -race ./...` green): `internal/objstore` (Store interface, key rules, `Confined`, RAM-only `Memory`) and `config.Storage` with a `cache_size` setting ("512MiB", "2GiB", "0" = no cache; flag `-storage-cache-mib` overrides). Step 2 verified 2026-11-10 (`go test -race ./...` green): `internal/objcache` (shared byte budget, TTL, ETag revalidation, single flight, write-through). Step 3 verified 2026-11-10 (`go test -race ./...` green): `storage` Lua module (`put`/`get`/`head`/`delete`/`copy`/`list` and `_async` forms), `res.file`, `Deps.Storage` / `appmgr.Config.Storage`, flags `-storage`, `-storage-memory`, `-storage-cache-mib`, large-cache warning. Step 5 (S3 backend on `minio-go/v7`, credentials from environment variables, start-up bucket check, size caps) written and unit-verified 2026-11-10; its live tests need a MinIO or real bucket (`HOOSIER_TEST_S3_*`) and were run against a local MinIO on 2026-11-10 (all pass; real AWS and TLS untried). Not built: presigned direct transfers. Step 4 (multipart, `max_body`, upload budget) verified 2026-11-10 (`go test -race ./...` green); step 5 was live-verified against a local MinIO on 2026-11-10
- [ ] Metrics and structured logging
- [ ] PHP vs Hoosier benchmark (throughput, latency, memory, CPU)
- [ ] Deployment docs (FreeBSD/OpenBSD rc, reverse proxy, TLS)
- [ ] Single-binary release builds

## Phase: validation and hardening (started 2026-11-10)

Decision: feature work is paused. Parked until validation says otherwise: rate limiting, presigned direct transfers, golua spike, named CPU tasks. Only fixes, tests, tooling and docs. "Done" for an item here means the check ran and its output was seen, not that the test was written.

- [ ] 1 Baseline: `gofmt`, `go vet`, `go test -race ./...` after the rename; `go test -race -count=3 ./...` (flakiness); `staticcheck`; `govulncheck`; coverage per package (find untested security code, not a percentage target)
- [ ] 2 Fuzzing: full-minute runs of the existing targets (multipart, router, object keys, ETag match: only the first two have had a real run). New targets for every parser of untrusted input: `config` TOML files, cookie names and values, `time.parse` and `time.format` layouts, css and js validators, html attribute and URL checks, session canonical JSON, password PHC string parser, safepath, `ParseCacheSize`
- [ ] 3 Threat model, written (M4 item): assets, trust boundaries (browser, app code, operator files, S3, database), what each defense is and which test pins it
- [ ] 4 Sandbox escape suite: every Lua library and global an app can reach, `load`/`loadstring`/`dofile`/`require` confinement, metatable and global-freeze attacks, string and table memory bombs, deadline inside Go-implemented calls, state reuse leaks (data left in a pooled state between requests)
- [ ] 5 Real listener tests: slow clients, oversize headers, large and chunked bodies against the 30 s timeouts, many connections, HTTP/2, graceful shutdown under load (the shutdown path itself is untested), TLS start-up with real certificates
- [ ] 6 Soak test: sustained mixed load with goroutine, heap and open-connection counts sampled over time; pool states, futures, sessions, caches and upload budget must return to baseline; reload and SIGHUP during load
- [ ] 7 Dependencies under failure: futures against the real MariaDB, a database restart mid-load, S3 down or slow, S3 over TLS and a second provider
- [ ] 8 Re-measure: p99 latency (the earlier numbers were one run each), memory at the documented cache and GC settings, benchmark rerun after all the security layers
- [ ] 9 Fix what 1 to 8 find; close known gaps that are cheap (`os.Root` for the symlink race); decide the hard Lua memory limit question (gopher-lua cannot cap it in-process) with numbers from 4 and 6

## Known gaps (tracked, not hidden)

- No hard Lua memory limit in-process (gopher-lua limitation). Mitigations: registry cap, `string.rep` cap, state recycling, later per-process `setrlimit`.
- Deadlines are enforced inside the Lua VM loop. Go-implemented functions must honor `ctx` themselves (matters for DB in M3).
- Static file path checks have a small symlink TOCTOU window until M4.
- The "swappable VM interface" is not real in M1: `luaapi` uses gopher-lua types directly. Swapping VMs would mean rewriting `luaapi`.
- Empty Lua table encodes to JSON `{}` (not `[]`).
- Compression covers static files only; HTML/JSON produced by Lua is sent uncompressed (a reverse proxy can compress it). Static compression is on-demand with a shared 32 MiB cache; there is no flag to turn it off and no precompressed (`.gz`/`.br`) sibling support.
- Reload: between saving a changed file and the swap, a retired or current generation that has to build a *new* state reads the new source (a retired one only does so when it has no live state). Same routes: a harmless mix of versions for a moment; different routes: that one request gets a 500 ("registered different routes"). Reload does not re-read `hoosier.toml`.
- The HTTP server's read and write timeouts are fixed at 30 s and not configurable, so a body near a route's 256 MiB `max_body` cannot arrive over a slow link; large files are meant for presigned direct-to-S3 transfers (not built).
