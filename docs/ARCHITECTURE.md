# Architecture (Milestone 3, in progress)

Go owns infrastructure; Lua owns application code. This document describes
what exists today and why. Plans are in `roadmap.md`.

## Request flow

```
client
  -> server.handle     request ID, default headers, panic recovery, access log
       |-- site lookup  host-bound sites first, longest prefix wins; the prefix
       |                is stripped before the app sees the path
       |                (no match: generic 404)
       |-- <prefix>/static/*  -> staticHandler   (read-only, safepath-confined)
       `-- otherwise  -> appmgr.App.ServeHTTP
              enter current generation       pinned until the response is done
              router.Match                   explicit routes: 404 / 405 / index
              (miss) docroot lookup          static file, Lua file, redirect, or 404
              read body                      limited by MaxBytesReader (413)
              acquire Lua state              bounded pool, waits up to the request timeout (503)
              BuildRequest + middleware chain + handler   (context deadline, 504)
              ToResponse                     html node / json / res / string
              release state                  discarded if it timed out or panicked
              leave generation
```

Explicit routes from `app.lua` win over document-root files. Middleware wraps
routes and document-root Lua files; it does not wrap static files or the
404/405 answers.

## Packages

| Package | Responsibility |
|---|---|
| `safepath` | Resolve a user-supplied relative path under a root. Rejects `..`, absolute paths and symlinks that leave the root. |
| `router` | Pattern matching (`:param`, `*wildcard`). Returns a route index, so Go never needs to know about Lua functions. |
| `luavm` | Builds sandboxed gopher-lua states: whitelisted libraries, confined `require`, `string.rep` cap, global freeze. Loads document-root Lua files as handlers. |
| `luaapi` | The Lua-visible modules `app`, `html`, `css`, `js`, `json`, `res`, `log`, `time`, the `req` table, and, only for applications with a grant, `apps` and `db`. |
| `config` | Parses `hoosier.toml` (per application), the global permissions file and the global databases file. Unknown keys are errors. |
| `hub` | Cross-application call policy: depth limit, path and method checks, permissions. Every refusal looks the same, so a caller cannot probe which applications exist. |
| `db` | Pooled `database/sql` layer behind the `db` module: statement timeout inside the request deadline, row cap, transactions, error kinds. Knows no driver. |
| `staticfile` | Serves one open file: validators, ranges, on-demand gzip with a bounded cache. |
| `appmgr` | Loads an application into generations, owns the state pools and route tables, serves the document root, turns handler results into HTTP responses, reloads. |
| `server` | Listener, timeouts, request IDs, site lookup (host and prefix mounting), static files, graceful shutdown. |
| `cmd/hoosier` | Flags, configuration precedence (flag, then `hoosier.toml`, then default), signals, `-watch`. |

## Generations and reload

Everything that one load of an application produces lives in a `generation`:
the route table, the document-root lookup, the registry signature, which
optional handlers exist, and the state pool. `App` points at the current
generation.

- A request pins the generation that is current when it starts (`enter` /
  `leave`, a reference count under a mutex) and uses it for everything:
  routing, the document root, its Lua state, and the 404/error handlers.
- `Reload()` builds a complete new generation (runs `app.lua` in a first
  state, checks the routes). If that fails, nothing changes: the previous
  generation keeps serving and the error is logged and returned. If it
  succeeds, the pointer is swapped under the mutex and the old generation is
  marked retired.
- A retired generation drains: when its last pinned request leaves, its idle
  states are closed (at once, if nobody was using it). Workers carry a pointer
  to their generation, so a state is always returned to the pool it came from.
- A retired generation does not build new states while it still has live ones,
  because a new state would read the *new* source from disk and mix versions
  inside one generation. It waits for a live state instead. Only a retired
  generation with no live state at all builds one.
- Reloads are serialized. `Close` makes later reloads fail.

Triggers live in `cmd/hoosier`: `SIGHUP` reloads every application (not
available on Windows), and `-watch` starts `App.Watch` per application, which
polls the `.lua` files outside the document root once a second, waits for a
change to be stable across two polls, and does not retry a failed reload until
the files change again.

Only Lua code and the document-root lookup are reloaded. `hoosier.toml` and
the flags are read once at startup, because name, mount and limits are held by
the server and `cmd`, not by `appmgr`.

## State pool

A Lua state must never be used by two goroutines at once. Each generation
keeps a bounded pool of independent states (`-workers`, default
`GOMAXPROCS`). Every state runs the same `app.lua`, so each one registers the
same routes with its own handler functions. Go keeps one route table; a match
yields a handler *index*, and the handler is called in whichever state the
request checked out.

Consequences, all visible to application authors:

- Globals and module-level locals are per state. Shared data does not belong
  there. (A real shared store arrives with `cache` and `db`.)
- `app.lua` must be deterministic. A state built later is compared against the
  first one and rejected if its routes differ.
- After loading, globals are frozen so states cannot silently diverge.

States are created lazily up to the pool size. A state is discarded after a
timeout or panic, and recycled after 5000 requests to bound leaks.

## Document root

An application may have a `public/` directory (configurable `docroot`) that
works like an nginx document root. It is only consulted when no explicit
route matched. The lookup is done per request against the directory resolved
when the generation was built:

- A file whose *resolved* extension is `.lua` is a handler: it is loaded with
  `luavm.LoadHandler` (the request is the local `req`, the file returns the
  response) and runs through the normal pipeline: pooled sandboxed state,
  deadline, middleware, error pages. Lua source is never served as text, and
  classification uses the resolved file, so a symlink cannot expose it.
- Files with a whitelisted static extension are served as-is (ETag, range
  requests, `nosniff`); everything else, dotfiles and `..` are a 404.
- A directory is answered by its first existing `index` file. A directory
  requested without a trailing slash redirects (301) only if it has an index.
- A docroot symlink that leaves the application directory is ignored.

Because Lua files here are read on every request, they need no reload. Modules
for `require` belong outside `public/`, where they are not reachable as pages.

## Sandbox

The sandbox is a whitelist. Only `base`, `table`, `string`, `math` and
`coroutine` are opened, then risky base functions are deleted. Capabilities
are enforced by not injecting a module at all: there is no `io`, `os` or
network access to be tricked into using.

Limits in place: call stack depth, register growth cap, `string.rep` cap,
1 MiB source file limit, per-request context deadline, request body limit.

## HTML, CSS and JS safety model

`html` builds an immutable node tree in Go and escapes at render time, so Lua
code does not concatenate HTML. Dangerous constructs are refused at build
time (event-handler attributes, `javascript:` URLs, `srcdoc`, `srcset`, text
inside `<script>`/`<style>`). `html.raw` is the escape hatch.

`css` and `js` produce *code values*: raw nodes tagged with their language.
`html.style` accepts only css values, `html.script` only js values (or
`html.raw`), and a code value anywhere else is an error. `css` builds rules
from validated selectors, property names and values (no `{ } ; < \` or
comments, balanced quotes, `url()` checked like `href`), so data cannot close
a rule or the `<style>` element. `js.data` and `js.assign` embed application
data as JSON with `< > &` and the line separators escaped, so data cannot end
the `<script>` element. `css.raw` and `js.raw` are the escape hatches, and
refuse text that would close their element. Treat `js.raw` as trusted source
text, never as a place for request data.

## Database

An application gets the `db` module only if the global databases file grants it
one (default-deny; the module is not injected otherwise). `cmd/hoosier`
reads the file, checks it against the loaded application names, takes each
connection string from the environment variable the entry names (never from
the file), hardens it and opens one pool per entry. Applications granted the
same database share its pool. The server refuses to start if a database is
unreachable.

- **One pool, not one per Lua state.** The pool belongs to the database, so
  its size is independent of the number of states. A connection is held only
  for the length of one statement, except inside `db.transaction`, which holds
  one while Lua code runs.
- **The request deadline reaches the driver.** Every call takes the request
  context and adds a per-statement timeout; the driver cancels the statement.
  This is the case the "Go functions must honor `ctx`" gap was about.
- **Results are materialized and capped** before Lua sees them, so a careless
  query cannot exhaust memory (`ErrTooManyRows`).
- **SQL text and values stay apart.** Only `?` parameters. The DSN is forced to
  no multi-statements, no client-side interpolation, no `LOAD DATA LOCAL`, UTC
  with `parseTime`.
- **Errors are sanitized.** The driver's text (SQL fragments, hosts) goes to
  the log; a script gets `{kind, code, message}` with a fixed message. A
  driver-specific classifier (MySQL error numbers) maps to the kinds.
- **Transactions cannot be left open or half-applied.** Any raise rolls back; a
  caught failure poisons the transaction; pool statements inside one are
  refused because they would use another connection.

## Error handling

Visitors only ever see a generic message plus a request ID, unless the
application registered `app.not_found` / `app.on_error`. Those handlers run in
a pooled state of the request's generation under a fresh deadline (the
request's own may be what expired), get only the status and request ID (never
the Lua error text), and fall back to the generic page if they fail. A plain
200 from such a handler is replaced by the real status. The Lua error text and
stack trace are always logged under the request ID. Statuses: `404` no route
or file, `405` wrong method, `413` body too large, `500` handler error or bad
return value, `503` no Lua state became available in time (with
`Retry-After`), `504` handler exceeded the deadline.

## Known gaps

These are tracked in `roadmap.md`.

- **No hard Lua memory limit.** gopher-lua has none. Mitigations: registry
  cap, `string.rep` cap, state recycling. Per-process `setrlimit` comes with
  the worker-process work in M4.
- **Deadlines are enforced inside the Lua VM loop.** Go functions called from
  Lua must honor `ctx` themselves. The `db` module does (see Database); any
  future Go-implemented module must too.
- **Static file TOCTOU.** There is a small window between the symlink check and
  opening the file. `os.Root` (Go 1.24+) closes it in M4.
- **The VM is not really swappable.** `luaapi` uses gopher-lua types directly;
  changing VM would mean rewriting it.
- **Empty Lua table encodes to `{}`**, not `[]`.
- **In-process isolation only.** Apps are trusted. Applications cannot reach
  each other's code, but nothing stops a malicious one from exhausting the
  process. Untrusted extensions need the out-of-process backend planned for M4.
- **No cookies or sessions.** `Set-Cookie` is blocked for applications until
  the secure session API exists.
- **Reload window.** Between saving a changed file and the swap, a state built
  on demand reads the new source (see Generations and reload). With the same
  routes that is a harmless mix of versions; with different routes the one
  request that needed the new state gets a 500.
- **Docroot Lua is recompiled on every request.** Generated responses (HTML,
  JSON) are not compressed; static files are.
- **Apps have no helper to learn their own mount prefix**, so links written by
  an application under a prefix must include it by hand.
- **The database layer has only been tested against a fake driver**, not a real
  MariaDB server.
- **No sessions, no password hashing, no uploads yet.** See "Needed before a
  forum could be built" in `roadmap.md`.
