# Cookies, sessions and CSRF (Milestone 4, first part)

Status: **approved (recommendations of all four decisions); step 1 (cookies)
verified; step 2 (store) verified; step 3 (middleware) verified; step 4 (CSRF) verified.** Step 5 (docs, login example) is in progress.

Step 4 deviations from Part 3 below: `csrf.check(req)` was dropped (an application without `session.middleware` has no session, so there is no token to check; it gets the Origin layer only); `session.renew` clears the token; asking for a token creates the session; a session that has no token fails unsafe requests until one is issued (documented in LUA_API).

## Where things stand

- `Set-Cookie` is on the forbidden-header list (`res.go`), so an application cannot
  create a cookie at all. `req.headers.cookie` is readable as one raw string.
- `password` and `random` exist, so the pieces a login needs are there.
- `app.use` middleware exists and wraps every handler, including Lua files in the
  document root. That is what makes an automatic session layer possible.
- The runtime knows each application's mount prefix (`hoosier.toml`), the Lua
  side does not.

## Goals and non-goals

An application should be able to log someone in without being able to get it
wrong in the usual ways: no cookie without safe flags, no session id in a URL, no
fixation, no forged cross-site POST, no session from one application accepted by
another. Non-goals for this step: remember-me tokens, OAuth, multi-device
session lists, sessions shared between servers.

## Part 1: cookies

`req.cookies`: table of the request's cookies, first value for each name (Go's
parser, at most 50 cookies, values kept as sent). It is a copy per request.

`res.cookie(resp, name, value [, opts])` returns `resp`, like `res.header`.
`res.cookie_delete(resp, name)` expires it (same path, `Max-Age=0`).

Fixed by the runtime, not by the application:

| Attribute | Rule |
|---|---|
| `Secure` | always on (see decision 1) |
| `HttpOnly` | on by default; `opts.http_only = false` allowed, for scripts that must read it |
| `SameSite` | `Lax` by default; `opts.same_site = "strict"` or `"lax"`. `"none"` is refused |
| `Domain` | never sent: the cookie belongs to this host only, so it cannot leak to sibling subdomains |
| `Path` | the application's mount prefix (`/` when mounted at the root); an application cannot widen it. Two applications on different prefixes of one host do not see each other's cookies |
| Lifetime | session cookie by default; `opts.max_age` in seconds, 1 to 31,536,000 |

Validation: name is an HTTP token, at most 64 bytes; value only cookie-octets
(no `;`, `,`, space, quote, backslash, control characters); name plus value at
most 4096 bytes (the smallest limit browsers enforce, so it is the limit here);
at most 10 cookies set per response; setting the same name twice replaces it.
Options other than `http_only`, `same_site` and `max_age` are errors (a
misspelled security option must not be silently ignored).
Names starting `__Host-` are accepted only when the mount prefix is `/` (the
browser rule for that prefix), `__Secure-` always. `res.header` keeps refusing
`Set-Cookie`.

Known limit, documented rather than solved: a cookie with the same name set by a
sibling subdomain can shadow ours. `__Host-` names are the defence; the session
cookie uses one whenever the mount allows it.

## Part 2: sessions

Server-side sessions with an opaque id. No data in the cookie, so nothing for a
visitor to read or forge, and a stolen cookie can be revoked.

- Id: `random` token, 32 bytes. The store keeps only the SHA-256 of the id plus
  the application's name, so a leaked store holds no usable ids, and an id from
  application A is meaningless to application B.
- Cookie: `__Host-sid` at the root mount, otherwise `__Secure-sid`; `HttpOnly`,
  `Secure`, `SameSite=Lax`, session cookie (no `Max-Age`; the server enforces the
  expiry).
- Store (Go, shared by all Lua states, like the db pool): `Get`, `Put`, `Touch` (moves the expiry only, so the idle timeout slides without rewriting data), `Delete`,
  all with the request's context. First implementation is **in memory**: bounded
  by total bytes (default 64 MiB, flag `-session-memory-mib`), least recently
  used evicted first, expired entries swept every minute. Sessions are lost when
  the process restarts. A MariaDB-backed store for applications with a `db` grant
  is a separate later step; the interface is written so it fits.
- Timeouts: idle (default 2 hours since last use) and absolute (default 7 days
  since creation), both per application, set in `session.middleware` options.
- Size: a session's data is JSON-compatible values (nil, boolean, number,
  string, tables of those), at most 16 KiB serialized, depth at most 8.
  Functions and userdata are an error.
- Anonymous visitors cost nothing: no session and no cookie exist until the
  application writes to `req.session`.

```lua
app.use(session.middleware{ idle = 7200, absolute = 7 * 86400 })

app.post("/login", function(req)
    local user = find_user(req.form.name)
    local ok, stale = password.verify(req.form.password, user and user.hash)
    if not ok then return res.html(login_page("wrong name or password"), 401) end
    session.renew(req)              -- new id, same data: defeats fixation. Do this at login.
    req.session.user_id = user.id   -- any write; saved automatically after the handler
    return res.redirect("/")
end)

app.post("/logout", function(req)
    session.destroy(req)            -- deletes the server-side data and expires the cookie
    return res.redirect("/")
end)
```

- `req.session` is a plain table (empty for a visitor without a session). After
  the handler returns, the middleware compares its JSON with what it loaded and
  saves only if it changed. An unchanged read-only request writes nothing.
- `session.renew(req)` rotates the id and keeps the data; `session.destroy(req)`
  empties it and expires the cookie. `session.middleware` sets `Cache-Control:
  private` on a response that carried a session cookie, so a shared cache does not
  keep it.
- The id is never available to Lua (`req.session` has no id field), so it cannot
  end up in a URL, a log line or a page.
- Concurrent requests on one session: last write wins (the whole table is
  replaced). Documented; keep session data small and put anything that must not
  race in the database.
- A session store failure raises a generic 500; details go to the log.

## Part 3: CSRF

Two layers, both in the runtime so an application cannot forget one.

1. **Origin check (Go, no Lua):** `net/http.CrossOriginProtection` (Go 1.25+)
   rejects unsafe methods (POST, PUT, PATCH, DELETE) when `Sec-Fetch-Site` says
   cross-site, or, without that header, when `Origin` does not match the host.
   Requests with neither header (curl, server-to-server) are allowed, since they
   are not browser-driven. Runs before the application, 403 with a plain page.
2. **Token (with `session.middleware`):** each session gets a `csrf` token made
   with `random.token`, kept in the session data under a reserved key the
   application cannot overwrite. `csrf.token(req)` returns it for forms;
   `html.csrf_field(req)` renders the hidden input; the middleware requires it on
   unsafe methods, in `req.form._csrf` or the `X-CSRF-Token` header, compared
   with a constant-time check. A missing or wrong token is a 403. Requests
   without a session skip the token check (nothing to forge) but not the Origin
   check.

Opt-out for an API that authenticates some other way:
`session.middleware{ csrf = false }` turns off the token layer only. Applications
that do not use `session.middleware` get layer 1 once it is wired globally, and
can still call `csrf.check(req)` by hand.

## Plumbing

- `luaapi.Deps` gains `MountPrefix` (from `hoosier.toml`) and `Sessions`
  (store); `appmgr.Config` passes them through. One store per process, namespaced
  by application name.
- New files: `luaapi/cookies.go`, `luaapi/session.go`, `luaapi/csrf.go`,
  `internal/session` (store interface, memory store, hashing), `res.go` change
  (`res.cookie`, `res.cookie_delete`), `request.go` change (`req.cookies`).
- Operator flags: `-session-memory-mib` (default 64), `-insecure-cookies` (see
  decision 1).
- The `html` module gets `html.csrf_field(req)`.

## Build order

1. Cookies: `req.cookies`, `res.cookie`, `res.cookie_delete`, `Deps.MountPrefix`.
   Tests: every attribute rule, injection attempts (`;`, CR/LF, huge values,
   duplicate names, `__Host-` at a prefix mount), path scoping, deletion.
2. `internal/session` store and tests (bounds, LRU, expiry, concurrency under
   `-race`, an id from another application).
3. `session.middleware`, `renew`, `destroy`, size limits, tests with real apps
   through `ServeHTTP` (login flow, fixation, logout, tampered cookie, expired).
4. CSRF layers and `html.csrf_field`.
5. Docs, and a login example in `apps/example` that uses `password`, `session`
   and a form.
6. Later: MariaDB session store; remember-me; `req.secure`/proxy trust.

## Decisions needed

1. **Secure cookies.** Always set `Secure`. Browsers (Chrome, Firefox) still store
   it on `http://localhost`, but Safari does not, so local development in Safari
   needs `-insecure-cookies`, which drops `Secure` (and the `__Host-` prefix, which
   requires it), logs a warning at start-up, and is meant for development only.
   Recommended. The alternative is detecting TLS per request, which fails behind a
   reverse proxy that terminates TLS.
2. **Sessions:** server-side opaque id, in-memory store first, MariaDB store later,
   lost on restart until then. Recommended over signed cookies: nothing readable
   in the cookie, revocable, no signing key to manage or rotate.
3. **Automatic middleware** (`app.use(session.middleware{...})`, `req.session`
   saved for you) rather than explicit `session.load` / `session.save` calls,
   which are easy to forget on one path. Recommended.
4. **CSRF on by default** with the session middleware (opt out with
   `csrf = false`), plus the Origin check for every application. Recommended:
   forgetting a check is the usual failure, so the safe behaviour is the default.

## Step 3 details (settled before coding; say if any should change)

**Shape.** `session.middleware{...}` returns a Go function with the usual `fn(req, next)`
signature, so it registers with `app.use` and counts as one `USE` in the registry
signature. All state lives in Go; Lua only sees `req.session`.

**Per request**
1. Read the `sid` cookie. If it is not exactly 43 base64url characters it is ignored
   without touching the store (and cleared on the response). Otherwise `Get`.
   `ErrNotFound` or an undecodable record means no session. Any other store error
   raises a generic 500.
2. `req.session` = decoded table (empty table when there is no session).
3. `next(req)`.
4. Afterwards, in this order: `destroy` called, then `Delete` and `res.cookie_delete`;
   `renew` called, then a new id, `Put`, `Delete` of the old id, new cookie; data
   changed, then `Put` (a first write creates the session with a fresh id and cookie);
   unchanged and a session exists, then `Touch` only; unchanged and none, then nothing
   at all (no cookie, no store call). "Changed" means the canonical JSON differs from
   what was loaded. The table is read back from `req.session`, so replacing the whole
   table works; if it is no longer a table that is an error.
5. A response that got a session cookie gets `Cache-Control: private` unless the
   application already set a `Cache-Control`.

**Fixation.** The id always comes from the server (`crypto/rand`, 32 bytes). A cookie
with an id the store does not know is never adopted: the first write issues a new id.

**Errors in the handler.** If the handler or an inner middleware raises, nothing is
saved (including `renew` and `destroy`) and the error propagates to the normal 500
path. Documented: session changes made before an error are lost.

**State for `renew` / `destroy`.** Kept in Go in a per-Lua-state map keyed by the `req`
table, added by the middleware and removed when it returns. Called with a table the
middleware did not see (for example one a lower middleware swapped in), or with no
active middleware, they raise "session.middleware is not active for this request".

**Serialization.** `req.session` is encoded with the `json` module's encoder plus the
limits above (depth 8, 16 KiB, no functions or userdata, no NaN or infinity), keys sorted
so the same data always encodes to the same bytes. Too large is an error raised at the
end of the request (500), not a silent truncation. The stored bytes are an envelope,
`{"v":1,"d":{...application data...},"c":"<csrf token or absent>"}`, so step 4 can add
the CSRF token without a format change and without the application being able to see or
overwrite it.

**Expiry.** `Expires = min(now + idle, Created + absolute)`; `Created` is the first save.
Defaults idle 2 h, absolute 7 d; options are whole seconds, idle at most absolute.

**Cookie name.** `__Host-sid` at the root mount, `__Secure-sid` under a prefix, plain
`sid` with `-insecure-cookies`. Attributes as in Part 1.

**Plumbing.** `luaapi.Deps` gets `AppName` and `Sessions` (a `session.Store`). `session`
is a standard module (it only works on values in the process, like `password`), so it
needs no grant; when `Deps.Sessions` is nil a lazily created process-wide default store
is used, as `cpupool.Default()` is. `cmd/hoosier` builds one store from
`-session-memory-mib` (default 64, 1 to 4096) and passes it to every application; the
keys are namespaced by application name, so sharing is safe. The store is closed on
shutdown.

**Open questions for you**
1. `session` as a standard module with a shared default store (above), or gated behind a
   grant? Recommended: standard; it reaches nothing outside the process.
2. The stored envelope with a reserved CSRF slot now (above), or plain application JSON
   and a format change in step 4? Recommended: envelope now.
3. Nothing is saved when the handler raises (above), or save what was set before the
   error? Recommended: save nothing; a half-finished login must not stick.
