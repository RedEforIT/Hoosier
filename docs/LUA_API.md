# Lua API reference (Milestone 1)

Every Lua state gets its own copy of these modules. The standard libraries
available are `base`, `table`, `string`, `math` and `coroutine` (Lua 5.1
semantics, via gopher-lua). There is no `io`, `os`, `debug` or `package`.
`dofile`, `loadfile`, `load`, `loadstring`, `getfenv`, `setfenv`,
`collectgarbage`, `newproxy`, `module` and `print` are removed; use `log`
instead of `print`.

## Loading and globals

`app.lua` runs once per pooled Lua state when that state is created. After it
finishes, the route table is sealed and **new globals can no longer be
created** (assigning to an undeclared global raises an error). Use `local`.

Consequences:

- Every state runs the same `app.lua`, so route registration must be
  deterministic. A state that registers different routes is rejected.
- Module-level variables are per state, not shared between requests that land
  on different states. Do not use them for shared data.
- `app.lua` has a load timeout (default 5 seconds).

`require("a.b")` loads `a/b.lua` from the application directory. Module names
may contain only letters, digits, `_` and dots. Paths cannot leave the
application directory. Source files larger than 1 MiB are refused.

`string.rep` is capped: results larger than 16 MiB raise an error.

## app: routes

```lua
app.get(pattern, handler)
app.post(pattern, handler)
app.put(pattern, handler)
app.patch(pattern, handler)
app.delete(pattern, handler)
-- every method also takes a third argument: { max_body = bytes }, see "Uploads"
app.use(middleware)
app.not_found(handler)      -- custom 404 page
app.on_error(handler)      -- custom 500/504 page
```

Routes (and `use`, `not_found`, `on_error`) can only be registered while the
application is loading. Calling them inside a handler raises an error.

Patterns:

| Pattern | Matches |
|---|---|
| `/` | the root |
| `/users` | a literal path |
| `/users/:id` | one segment, available as `req.params.id` |
| `/files/*path` | zero or more trailing segments, joined with `/`, as `req.params.path` |

Rules: patterns start with `/`, have no empty segments, parameter names match
`[A-Za-z_][A-Za-z0-9_]*`, names are unique within a pattern, and a wildcard
must be last. Routes are tried in registration order; the first match wins.
A single trailing slash in the request path is ignored. Matching is done on
the decoded path, so `%2F` acts as a real `/`.

A path that matches with a different method gets `405` and an `Allow` header.
Unknown paths get `404`. `HEAD` requests match `GET` routes.

## Middleware

```lua
app.use(function(req, next)
    -- before the handler
    local response = next(req)      -- runs the rest of the chain and the handler
    -- after the handler
    return res.header(response, "X-Frame-Options", "DENY")
end)
```

Middleware run in registration order, outermost first, around every route
that matched. They do **not** run for unmatched paths (404) or wrong methods
(405), and not for the `not_found` / `on_error` handlers.

- `next(req)` always returns a response object, even when the handler
  returned a plain string or an html node, so `res.header(next(req), ...)`
  always works.
- `next()` with no argument reuses the current request. You may mutate `req`
  (for example `req.user = ...`) or pass a different table to `next`.
- A middleware that does not call `next` answers by itself, for example an
  auth check: `return res.text("unauthorized", 401)`.
- Calling `next` twice in one middleware is an error.
- Errors raised in middleware are handled like handler errors (500).
- Remember that Lua state is per pooled state: keep per-request data in
  `req` or in locals, never in module-level variables.

## Custom 404 and error pages

```lua
app.not_found(function(req)
    return html.page { title = "Not found", html.p("No page at ", req.path) }
end)

app.on_error(function(req, err)
    -- err.status is 500 or 504; err.request_id matches the log entry
    return html.page { title = "Error",
        html.p("Something went wrong. Quote this ID: ", err.request_id) }
end)
```

- Each can be registered once, while the application loads.
- If the handler returns a plain 200 response, the real status (404, 500 or
  504) is used instead, so a forgotten status cannot produce a "soft" error
  page. Return `res.html(node, 410)` (or any other status) to choose one.
- `err` never contains the Lua error message or stack trace. Those stay in the
  server log under the same request ID.
- If one of these handlers fails itself, the visitor gets the generic error
  page and the failure is logged. They are not called recursively.
- `not_found` is used when no route matches the path. A path that exists with
  a different method still gets the generic `405`. `on_error` is not used for
  `503` (no Lua state available) or `413` (body too large).

## The request table

A handler receives one argument, a fresh `req` table for that request:

| Field | Contents |
|---|---|
| `req.method` | `"GET"`, `"POST"`, ... |
| `req.path` | decoded URL path |
| `req.host` | the `Host` header |
| `req.remote_addr` | client IP (the proxy's IP when behind a reverse proxy) |
| `req.params` | route parameters |
| `req.query` | first value of each query parameter |
| `req.form` | form fields: the body of an `application/x-www-form-urlencoded` request, or the text fields of a `multipart/form-data` one; otherwise empty. A repeated name keeps its first value |
| `req.files` | the files of a `multipart/form-data` body, by field name (first file per name); empty otherwise. See "Uploads" |
| `req.headers` | lower-case header names; repeated headers joined with `", "` |
| `req.cookies` | the request's cookies by name; a repeated name keeps its first value; at most 50 are read; see "Cookies" |
| `req.body` | raw body for POST, PUT, PATCH and DELETE; empty otherwise, and empty for a `multipart/form-data` body (its parts are in `req.form` and `req.files`) |

All of this is untrusted input. Bodies above the route's limit (`-max-body`, 1 MiB
by default, or the route's own `max_body`) are rejected with `413` before your
handler runs.

## What a handler may return

| Return value | Result |
|---|---|
| an `html.*` node or `html.page{...}` | `200`, `text/html; charset=utf-8` |
| `json(...)` | JSON response |
| a `res.*` response | as built |
| a string | `200`, `text/plain; charset=utf-8` |

Returning `nil` (or forgetting to return) is an error and produces `500`.
Errors, timeouts and panics never expose Lua messages to the visitor: they get
a generic page with a request ID, and the details are logged with that ID.
A handler that exceeds `-request-timeout` gets `504` and its Lua state is
discarded.

## Cookies

```lua
local theme = req.cookies.theme                    -- nil when the browser sent none

return res.cookie(res.redirect("/"), "theme", "dark", { max_age = 86400 * 30 })

return res.cookie_delete(res.redirect("/"), "theme")
```

`res.cookie(resp, name, value [, opts])` adds a `Set-Cookie` header to `resp`
and returns `resp`, so it chains with `res.redirect(...)`, `res.html(...)` and
the others. `res.cookie_delete(resp, name)` tells the browser to drop a cookie.

The server decides the attributes that matter for safety; an application cannot
weaken them:

| Attribute | Rule |
|---|---|
| `Secure` | always sent (see `-insecure-cookies` below) |
| `HttpOnly` | on; `opts.http_only = false` turns it off for a script that must read the cookie |
| `SameSite` | `Lax`; `opts.same_site = "strict"` for `Strict`. `"none"` is refused |
| `Domain` | never sent, so the cookie belongs to this host only |
| `Path` | the application's mount prefix (`/` for an application at the root) |
| lifetime | a session cookie; `opts.max_age` is seconds, 1 to 31,536,000 |

- Options not in that table (`domain`, `path`, `secure`, or a misspelling such as
  `httponly`) are errors, not ignored.
- A name is an HTTP token of at most 64 bytes. A value may use printable ASCII
  except space, quote, comma, semicolon and backslash; encode anything else
  (base64, URL encoding). Name plus value is at most 4096 bytes.
- A response can set at most 10 cookies. Setting a name twice replaces the first.
- Names starting `__Secure-` are accepted; names starting `__Host-` only for an
  application mounted at the root (the browser requires `Path=/`). Both checks
  ignore case.
- `res.header` still refuses `Set-Cookie`; use `res.cookie`.
- `req.cookies` skips malformed pairs. A cookie with the same name set by a
  sibling subdomain can shadow yours; `__Host-` names are the protection.
- `-insecure-cookies` (development only) drops `Secure` and refuses `__Host-` and
  `__Secure-` names, because a browser would ignore them. Use it only when your
  browser will not store `Secure` cookies from `http://localhost`.

## html

Elements are created as `html.<tag>(...)` for the standard HTML element set.
Arguments may be strings, numbers, nodes or tables. In a table, the array part
is children and string keys are attributes.

```lua
html.div { class = "card", id = "x",
    html.h2("Title"),
    html.p("Text with <b>markup</b> shown literally"),
    html.a({ href = "/more" }, "More"),
}
```

Text and attribute values are escaped when rendered; never build HTML by
string concatenation. Attribute output is sorted by name, so it is stable.

Rules enforced:

- `nil` children are skipped, so `cond and html.p("x") or nil` works.
- Boolean attributes: `true` adds the bare attribute, `false` omits it.
- Attribute names must match `[A-Za-z][A-Za-z0-9_:.-]*`.
- Event-handler attributes (anything starting with `on`) are refused.
- `srcdoc` and `srcset` are refused.
- URL attributes (`href`, `src`, `action`, `formaction`, `cite`, `poster`)
  only accept relative URLs and the schemes `http`, `https`, `mailto` and
  `tel`. `javascript:` and similar are refused.
- Void elements (`br`, `img`, `input`, ...) cannot have children.
- `<script>` and `<style>` content must be given with `html.raw`, or with a
  `js` / `css` value (see below). Those values are refused anywhere else.
- Unknown tags raise an error; use `html.raw` for unsupported markup.
- Nesting deeper than 64 levels is refused.
- Nodes cannot be concatenated with `..`; pass them as children.
- Calling `tostring(node)` renders it.

Helpers:

| Function | Purpose |
|---|---|
| `html.text(s)` | an explicit text node |
| `html.raw(s)` | unescaped HTML. The only escape hatch; grep for it in reviews |
| `html.fragment(...)` | a group of children with no wrapper element |
| `html.page { title=, lang=, head={...}, body={...}, ...children }` | a full document with doctype, charset and viewport meta. `lang` defaults to `"en"`; `head` children go in `<head>`; `body` is a table of attributes for `<body>` (same rules as element attributes, no children); other string keys are rejected |
| `html.classes(...)` | joins class names into one string. Arguments may be strings (split on whitespace), lists, and tables whose string keys are included when the value is truthy: `html.classes("btn", { active = is_active })`. Duplicates are dropped; the list part of a table comes first, then its keys in sorted order. Returns `nil` when nothing is left, so `class = html.classes(...)` omits the attribute instead of writing `class=""` |
| `html.each(list, fn)` | calls `fn(item, index)` for each element and returns the results as one fragment, with the usual child rules (strings escaped, `nil` skipped, nodes and plain lists kept). Errors in `fn` propagate |

### Components and layouts

A component is a Lua function that returns a node, and a layout is a component
that returns `html.page`. Put them in modules outside `public/` and load them
with `require`; there is nothing else to register. Pass attributes in a props
table and children as the remaining arguments:

```lua
-- layout.lua
return function(props, ...)
    return html.page {
        title = props.title .. " | My site",
        body = { class = html.classes("layout", { wide = props.wide }) },
        html.header(html.a({ href = "/" }, "Home")),
        html.main(...),          -- the page content
    }
end

-- ui/card.lua
return function(props, ...)
    return html.div { class = html.classes("card", props.class), html.h2(props.title), ... }
end

-- app.lua
local layout = require("layout")
local card = require("ui.card")

app.get("/", function(req)
    return layout({ title = "News" },
        html.each(items, function(item)
            return card({ title = item.title }, html.p(item.summary))
        end))
end)
```

Two cautions. Do not pass a props table straight to an element
(`html.main(props)`): its string keys would become attributes. And keep modules
stateless, because module-level variables are per Lua state, not shared.

## css and js

Builders for the content of `<style>` and `<script>`, so data can be put into
them without string concatenation. Their results are *code values*:
`html.style` accepts only `css` values, `html.script` only `js` values (or
`html.raw`, as before), and a code value used as a child of any other element
is an error.

```lua
html.page {
    title = "Dashboard",
    head = {
        html.style(css.sheet(
            css.rule("body", { margin = 0, ["font-family"] = "system-ui, sans-serif" }),
            css.rule(".card > h2", { color = theme_color }),   -- value is validated
            css.media("(max-width: 600px)", css.rule(".card", { padding = "4px" }))
        )),
    },
    html.div { id = "app" },
    html.script(
        js.assign("initial", { user = req.query.name, items = items }),
        js.raw("render(initial);")
    ),
}
```

css:

| Function | Purpose |
|---|---|
| `css.rule(selector, decls)` | one rule. `decls` maps property names to strings or numbers, output sorted by name. Array entries `{property, value}` come first and keep their order (use them for fallback values) |
| `css.media(query, rules...)` | an `@media` block around rules |
| `css.sheet(rules...)` | joins rules; arguments may be lists |
| `css.raw(text)` | verbatim CSS. The escape hatch; grep for it in reviews |

Checks: selectors may use letters, digits, whitespace and `. # : , > + ~ * [ ] = " ' ( ) _ ^ $ | % -` (no `/`, so
no attribute values containing slashes; use `css.raw` for those). Property
names must be plain (`color`, `--custom`). Values and selectors may not contain
`{ } ; < \` or comments, must have balanced quotes and parentheses, and are at
most 2000 bytes. Values containing `expression(`, `@import`, `javascript:` or
`vbscript:` are refused, and every `url(...)` must pass the same scheme check
as `href` (so `data:` URLs need `css.raw`). The properties `behavior` and
`-moz-binding` are refused. `css.raw` refuses text containing `</style`.
Numbers are written without exponent notation.

js:

| Function | Purpose |
|---|---|
| `js.data(value)` | the value as a JavaScript expression (JSON). `<`, `>`, `&`, U+2028 and U+2029 are written as `\u` escapes, so the value cannot end the script element |
| `js.assign(name, value)` | `const name = <json>;`, or `name = <json>;` when the name is dotted, such as `window.config` |
| `js.block(parts...)` | joins js values with newlines; arguments may be lists |
| `js.raw(text)` | verbatim JavaScript. The escape hatch. Text containing `</script` or `<!--` is refused |

`js.data` uses the same encoding rules as `json.encode` (empty table is `{}`).
Prefer `js.assign` over a bare `js.data`: an object literal at the start of a
statement is parsed as a block. `js.assign("x", ...)` declares a `const`, so
two scripts on one page cannot both use the same plain name.
`js.raw` is trusted source text: never build it from request data, pass the
data through `js.data` / `js.assign` instead.

The `html` escape hatch is unchanged: `html.raw` inside `html.script` or
`html.style` is not checked.

## json

```lua
json.encode(value)        --> string
json.decode(string)       --> value        (or nil, "invalid JSON")
json(value [, status])    --> a JSON response
```

Encoding: a table whose keys are exactly `1..n` becomes an array, any other
table becomes an object, and **an empty table becomes `{}`** (not `[]`). `NaN`
and infinities, functions, userdata and cyclic structures raise an error.
Decoding: JSON `null` becomes `nil`, so null object members are simply absent.
`json.decode` never raises on bad input.

## res

```lua
res.html(node [, status])       -- HTML response
res.text(string [, status])     -- plain text
res.empty([status])             -- no body, default 204
res.redirect(location [, status]) -- default 302; allowed: 301 302 303 307 308
res.header(response, name, value) --> the same response, for chaining
```

Statuses must be between 200 and 599. The
location of a redirect must pass the same URL scheme check as `href`;
**whether the destination is one you should redirect to is up to your
application** (watch for open redirects). Header names must be
`[A-Za-z0-9-]+` and values may not contain control characters. These headers
cannot be set by applications: `Content-Length`, `Transfer-Encoding`,
`Connection`, `Upgrade`, `Keep-Alive`, `TE`, `Trailer` and `Set-Cookie`
(cookies arrive with the session API in Milestone 4).

```lua
return res.header(res.text("ok"), "Cache-Control", "no-store")
```

## log

```lua
log.debug(msg [, fields])
log.info(msg [, fields])
log.warn(msg [, fields])
log.error(msg [, fields])
```

`fields` is an optional table of key/value pairs, logged as strings. At most
16 fields are logged per call.

## time

The sandbox has no `os` library, so `time` is the only clock. A timestamp is a
number of seconds since the Unix epoch (fractions allowed). Valid timestamps
run from year 1 to year 9999; NaN, infinities and anything outside that range
raise an error.

```lua
time.now()                    -- whole seconds, e.g. 1700000000
time.now_ms()                 -- whole milliseconds
time.clock()                  -- seconds since this Lua state was created; steady,
                              -- use it to measure durations

time.format(ts, layout [, zone])   -- string
time.iso(ts)                       -- "2023-11-14T22:13:20Z" (UTC)
time.http(ts)                      -- "Tue, 14 Nov 2023 22:13:20 GMT" (for headers)
time.date(ts [, zone])             -- table, see below
time.parse(s)                      -- timestamp, or nil, "invalid time"
```

`zone` is an IANA name such as `"Europe/Berlin"`. Omitted, nil, `""` and
`"UTC"` mean UTC. Unknown names raise `unknown time zone`. `"Local"` is refused
on purpose, so a script cannot learn the server's own zone. Zone names need the
server's tz database (`/usr/share/zoneinfo`).

`time.format` takes C-style directives and is locale independent (English
names). An unknown directive is an error, never copied through:

| Directive | Meaning | Directive | Meaning |
|---|---|---|---|
| `%Y` | year, 4 digits | `%H` | hour, 00-23 |
| `%y` | year, 2 digits | `%I` | hour, 01-12 |
| `%m` | month, 01-12 | `%p` | `AM` or `PM` |
| `%d` | day, 01-31 | `%M` | minute |
| `%e` | day, space padded | `%S` | second |
| `%j` | day of year, 001-366 | `%Z` | zone abbreviation |
| `%a` `%A` | weekday, short / full | `%z` | offset, `+hhmm` |
| `%b` `%B` | month, short / full | `%F` | `%Y-%m-%d` |
| `%u` | weekday, 1 = Monday | `%T` | `%H:%M:%S` |
| `%s` | epoch seconds | `%%` | a percent sign |

The layout may be at most 256 bytes.

`time.date` returns `year`, `month`, `day`, `hour`, `min`, `sec`, `wday`
(1 = Sunday, as in Lua's `os.date("*t")`), `yday`, `offset` (seconds east of
UTC) and `zone` (abbreviation).

`time.parse` accepts RFC 3339 (`2023-11-14T22:13:20Z`, with an offset or a
fraction if you like) and these forms, read as UTC: `2023-11-14T22:13:20`,
`2023-11-14 22:13:20` and `2023-11-14`.

```lua
local ts = time.now()
res.header(res.text("ok"), "Last-Modified", time.http(ts))
html.p("Posted ", time.format(post.created, "%b %e, %Y", "America/Chicago"))
```

## password

Hashing and checking passwords with argon2id. It works only on values inside
the application, so every application has it; no grant is needed.

```lua
local hash = password.hash(pw)               -- a string to store in the database
local ok, stale = password.verify(pw, hash)

local f = password.hash_async(pw)            -- futures, like db.query_async
local f = password.verify_async(pw, hash)    -- f:await() -> ok, stale
```

- The hash is a self-describing string, `$argon2id$v=19$m=65536,t=3,p=1$<salt>$<hash>`,
  with a random 16-byte salt. Store it as is (a `VARCHAR(255)` is enough). The
  costs travel with the hash, so raising them later does not break old hashes.
- `verify` returns `ok` (the password matches) and `stale`. `stale` is true when
  the password is right but the hash was made with weaker costs than the current
  ones; re-hash and store it after a successful login:

  ```lua
  local user = db.one("SELECT id, hash FROM users WHERE name = ?", { name })
  local ok, stale = password.verify(req.form.password, user and user.hash)
  if not ok then return res.text("wrong name or password", 401) end
  if stale then
      db.exec("UPDATE users SET hash = ? WHERE id = ?", { password.hash(req.form.password), user.id })
  end
  ```
- Pass `nil` as the hash when there is no such user. `verify` then does the same
  amount of work and answers `false, false`, so "no such user" and "wrong
  password" cannot be told apart by timing. A stored hash that is malformed, or
  whose costs are outside the accepted range, is treated the same way and never
  raises, so a bad value in a database cannot turn a login form into a 500.
- The password must be a non-empty string of at most 1024 bytes (anything else
  raises). Comparison is constant time.
- The work runs on a shared pool with a fixed number of slots, chosen from the
  CPU count and a memory budget (default: 256 MiB, 64 MiB per hash, so at most
  four hashes at once). When the pool is busy a call waits, up to the request
  deadline. When too many are already waiting it raises `password.hash: busy`
  at once (HTTP 500 unless you catch it); that is the server shedding load, not
  a bug. An async call raises these at `await`.
- A hash takes noticeable time by design (tens of milliseconds or more, depending
  on the machine and the configured costs). Do it only where
  you must (sign-up, login, password change), and use `*_async` with
  `parallel.all` to overlap it with database work.
- The `*_async` forms count toward the limit of 16 un-awaited futures per
  request (see *Concurrent statements* in the `db` section).

## Static files

Files under `<app>/static/` are served read-only at `/static/...` with `ETag`,
`Last-Modified`, range requests and `Cache-Control: public, max-age=300`.
Directory listings, dotfiles, `..` and symlinks that leave the static
directory all return `404`. Only `GET` and `HEAD` are accepted.

## apps (cross-application calls)

Only present in an application that holds at least one grant in the global
permissions file (`serve -permissions FILE`). Every other application has no
`apps` global at all. Without the flag nobody can reach anybody.

```toml
# permissions.toml: default-deny, one rule per grant
[[allow]]
from = "shop"
to = "payments"
methods = ["GET", "POST"]   # optional; HEAD follows GET
path_prefix = "/api/"       # optional; "/api" matches /api and /api/x, not /apix
```

```lua
local r = apps.call("payments", "POST", "/api/charge", {
  json = { amount = 500 },          -- or body = "raw"; not for GET/HEAD
  query = { currency = "usd" },     -- strings, numbers, booleans
  headers = { ["X-Thing"] = "1" },
})
r.status   -- number
r.headers  -- lower-case names
r.body     -- raw string
r.json     -- decoded, when the response is JSON
```

- `path` is the target's own decoded path (its mount prefix does not apply).
  No `?`, `#`, control characters or `.`/`..` segments; use `opts.query`.
- The call runs the target's normal pipeline (routes, document root,
  middleware, error pages, body limit) under the caller's remaining deadline.
- The target sees `req.caller` (the calling application's name). It is nil for
  client requests and cannot be forged by a client.
- A refused call raises a Lua error (`not permitted`; it does not reveal whether
  the target exists). A target that fails answers with a status such as 500,
  which is a normal result for the caller to handle.
- Chains are limited to 3 applications deep. Responses over 8 MiB fail.
- The call blocks the caller's Lua state. If two applications call each other
  and their pools are exhausted, the calls wait until the deadline (503), they
  do not hang forever.
- Only callable while handling a request, not while `app.lua` loads.

**Concurrent calls.** `apps.call_async(name, method, path [, opts])` takes the
same arguments as `apps.call` but returns a *future* at once, and the call runs
while your code carries on. Combine it with other futures, including
`db.*_async` ones when the application also has a database grant:

```lua
local stats  = apps.call_async("stats", "GET", "/u/" .. id)
local prefs  = apps.call_async("prefs", "GET", "/u/" .. id)
local s, p   = parallel.all(stats, prefs)     -- s.status, s.json, p.body ...
```

`future:await()` and `parallel.all` return the same table `apps.call` returns,
and a refused or failed call raises the same errors, but at `await` rather than
at the call. The arguments are checked and copied when you call
`apps.call_async`. The permission check, the depth limit and the caller's
deadline are exactly those of `apps.call`; canceling the request cancels calls still running. The rules for
futures (limit of 16 un-awaited futures per request, shared with `db.*_async`;
await once; not inside a coroutine; belongs to its request) are described under
*Concurrent statements* in the `db` section below. `parallel` is present in
every application (`password.*_async` uses it too).

## db (MariaDB / MySQL)

Only present in an application that holds a database grant in the global
databases file (`serve -databases FILE`). Every other application has no `db`
global at all. Without the flag nobody has a database.

```toml
# databases.toml: default-deny, one entry per database
[[database]]
name = "main"
dsn_env = "HOOSIER_DB_MAIN"   # NAME of the environment variable holding the DSN
apps = ["forum", "admin"]       # applications that get the db module (one database each)
max_open = 20                   # optional: pool size (default max(10, 2 * cores))
max_idle = 20                   # optional
conn_max_lifetime = "5m"        # optional
query_timeout = "5s"            # optional: per statement, inside the request deadline
max_rows = 10000                # optional: most rows one query may return
```

The connection string (`user:password@tcp(127.0.0.1:3306)/dbname`) is read from
the environment variable and never appears in a file, a log or an error.
Hoosier forces `parseTime`, UTC, no multi-statements, no client-side
interpolation and no `LOAD DATA LOCAL INFILE`, whatever the DSN says.

```lua
local rows, columns = db.query("SELECT id, name FROM users WHERE age > ?", { 18 })
for _, u in ipairs(rows) do ... u.id, u.name ... end

local user = db.one("SELECT * FROM users WHERE id = ?", { id })   -- first row, or nil

local r = db.exec("INSERT INTO users (name, bio) VALUES (?, ?)", { name, db.null })
r.rows_affected, r.last_insert_id

local id = db.transaction(function(tx)
  tx.exec("UPDATE accounts SET balance = balance - ? WHERE id = ?", { 10, from })
  tx.exec("UPDATE accounts SET balance = balance + ? WHERE id = ?", { 10, to })
  return tx.one("SELECT balance FROM accounts WHERE id = ?", { to }).balance
end)
```

**Arguments** go in a list after the SQL and are the only way to get values
into a statement; never build SQL text from user input. Allowed: strings,
numbers (whole numbers go as integers), booleans and `db.null`. `nil` cannot
sit in a list, so use `db.null` for SQL NULL. At most 1000 arguments; SQL text
at most 64 KiB.

**Results.** `db.query` returns a list of row tables keyed by column name, and
the list of column names. `db.one` returns the first row or `nil`; add
`LIMIT 1` yourself. A query may return at most `max_rows` rows (default
10000), otherwise it fails with kind `too_many_rows`. If two columns have the
same name the call fails; give one an alias.

| MySQL / MariaDB value | Lua value |
|---|---|
| NULL | absent key (`row.col == nil`) |
| TINYINT ... BIGINT | number; a value beyond 2^53 becomes a string, so no digits are lost |
| FLOAT, DOUBLE | number |
| DECIMAL | string (exact) |
| CHAR, VARCHAR, TEXT, BLOB | string |
| DATE, DATETIME, TIMESTAMP | number of seconds since the epoch (UTC), as `time.format` takes |

**Transactions.** `db.transaction(fn)` begins, runs `fn(tx)`, commits if `fn`
returns and rolls back if it raises (the error then continues unchanged). It
returns what `fn` returns. `tx` has `query`, `one` and `exec`, called as
`tx.exec(...)` or `tx:exec(...)`. Rules that keep a transaction honest:

- A transaction holds one connection while your Lua code runs, so keep it
  short. It is rolled back if the request deadline passes.
- No nesting, and no `db.query`/`db.exec` inside `fn`: those would use another
  connection and could wait on this transaction's own locks. Use `tx`.
- `tx` stops working when `fn` ends.
- If a statement fails and your code catches the error with `pcall` and carries
  on, further statements are refused and the transaction is rolled back at the
  end with an error. After a deadlock the server may already have discarded
  your changes, so committing the rest would apply half of them.

**Errors.** A failed call raises a table, not a string:

```lua
local ok, e = pcall(db.exec, "INSERT INTO users (name) VALUES (?)", { name })
if not ok then
  if type(e) == "table" and e.kind == "duplicate_key" then
    return res.html(html.p("That name is taken"), 409)
  end
  error(e, 0)   -- pass it on: the visitor gets a generic 500
end
```

`e.kind` is one of `duplicate_key`, `foreign_key`, `deadlock`, `lock_timeout`,
`timeout`, `canceled`, `too_many_rows` or `error`; `e.code` is the server's
error number when there is one; `e.message` is a fixed generic sentence and
`tostring(e)` prints `db error (kind): message`. The driver's own text (which
can quote SQL and server details) is written to the server log only, never to
the script or the visitor. An uncaught database error is a 500 like any other;
its log line shows `table: 0x...` for the error, so look at the `database
error` line next to it for the real cause. On a `deadlock` the usual answer
is to run the whole transaction again.

Only callable while handling a request, not while `app.lua` loads. The pool is
shared by all of an application's Lua states; a connection is held only for
the length of one statement, except inside `db.transaction`.

**Concurrent statements.** `db.query_async`, `db.one_async` and
`db.exec_async` take the same arguments as their plain forms but return a
*future* at once, and the statement runs while your code carries on. Start
several, then collect them:

```lua
local user  = db.one_async("SELECT * FROM users WHERE id = ?", { id })
local posts = db.query_async("SELECT * FROM posts WHERE user_id = ? LIMIT 20", { id })
local count = db.one_async("SELECT COUNT(*) AS n FROM posts WHERE user_id = ?", { id })

local u, p, c = parallel.all(user, posts, count)   -- about as slow as the slowest
```

- `future:await()` waits and returns exactly what the plain call returns
  (`db.query_async(...):await()` gives `rows, columns`). `parallel.all(f1, f2,
  ...)` awaits in argument order and returns the *first* value of each, so
  use `:await()` when you need the column list.
- Arguments are checked and copied when you call `*_async`, so a bad query
  fails right there and changing a table afterwards changes nothing. A failure
  of the statement itself is raised by `await`, as the same error table
  described above, so `pcall(f.await, f)` works.
- If one future in `parallel.all` fails, the others are canceled and the error
  propagates. A future can be awaited once.
- At most 16 futures may be started and not yet awaited at a time (the count
  includes `apps.call_async` futures). Anything still running when the request
  ends (or times out) is canceled.
- A future belongs to the request that started it; keeping one in a
  module-level variable and awaiting it in a later request raises an error.
- Not available inside `db.transaction` (a transaction's statements run in
  order on one connection; there is no `tx.query_async`), and not inside a
  coroutine.
- Only the database work runs concurrently. Your Lua code still runs on one
  thread, and the pool's `max_open` and the request deadline still apply.

## random

Values from the operating system's cryptographically secure generator, for
session ids, CSRF and reset tokens, keys and fair choices. Every application has
the module; it needs no grant.

```lua
local sid   = random.token()        -- 32 random bytes, 43 URL-safe characters (A-Z a-z 0-9 - _)
local short = random.token(16)      -- 128 bits, 22 characters; the smallest size allowed
local hex   = random.hex()          -- 64 lower-case hex digits
local key   = random.bytes(32)      -- a binary string, 1 to 1024 bytes
local roll  = random.int(1, 6)      -- uniform, both ends included, no modulo bias

if random.equal(req.form.csrf, expected) then ... end   -- constant-time comparison
```

- `random.token([n])` and `random.hex([n])` take a size in bytes, default 32,
  from 16 to 1024. Anything smaller is an error rather than a weak token.
- `random.int(a, b)` needs whole numbers with `-2^53 <= a <= b <= 2^53` (larger
  integers are not exact in a Lua number).
- `random.equal(x, y)` compares two strings without stopping at the first
  difference, so the time does not reveal how much of a token was right. Use
  it for secrets, not `==`. It leaks only whether the lengths differ.
- The generators raise an error while `app.lua` is loading. Every pooled state
  runs `app.lua`, so a "secret" created there would be different in each state.
  Create tokens inside handlers. `random.equal` works at any time.

## session

Server-side sessions with an opaque id. Nothing is stored in the cookie, so a
visitor can neither read nor forge session data, and a stolen cookie stops
working when the session is destroyed. Every application has the module; it
needs no grant.

```lua
app.use(session.middleware{ idle = 7200, absolute = 7 * 86400 })

app.post("/login", function(req)
    local user = find_user(req.form.name)
    local ok = password.verify(req.form.password, user and user.hash)
    if not ok then return res.html(login_page("wrong name or password"), 401) end
    session.renew(req)            -- new id, same data: do this at login
    req.session.user_id = user.id -- any write; saved after the handler returns
    return res.redirect("/", 303)
end)

app.post("/logout", function(req)
    session.destroy(req)          -- deletes the data and expires the cookie
    return res.redirect("/", 303)
end)
```

- `session.middleware([opts])` returns a function for `app.use`. Call it while
  `app.lua` loads, once per application. Options: `idle` (seconds since the last
  request, default 7200) and `absolute` (seconds since the session was created,
  default 604800); both are whole numbers from 1 to 31,536,000 and `idle` may not
  exceed `absolute`. Unknown options are errors.
- `req.session` is a plain table, empty for a visitor without a session. Put
  nil, booleans, numbers, strings and tables of those in it. Functions,
  userdata, NaN and infinity, a list at the top level (the top level needs
  string keys), more than 8 levels of tables, and more than 16 KiB of
  serialized data are errors that end the request with a 500; nothing is saved.
  You may replace the whole table (`req.session = {}`) but it must stay a table.
- A visitor who never writes to `req.session` costs nothing: no cookie and no
  stored data. The first write creates the session, with a new id chosen by the
  server; an id sent by the client is never adopted (no fixation).
- After the handler returns, the data is saved only if it changed. A request
  that changes nothing only moves the idle timeout. A change to an existing
  session keeps its id.
- `session.renew(req)` gives the session a new id and invalidates the old one,
  keeping the data. Call it when the privilege level changes, above all at
  login. It does nothing for a visitor with no session and no data.
  `session.destroy(req)` removes the session and expires the cookie; anything
  written to `req.session` in the same request is discarded. Both take the `req`
  that the middleware passed on, and raise an error if the middleware is not
  active for that request.
- If the handler (or anything below the middleware) raises an error, nothing is
  saved, including `renew` and `destroy`. Session changes made before an error
  are lost.
- The id is never visible to Lua (there is no `req.session.id`), so it cannot
  end up in a URL, a log line or a page.
- The cookie is `__Host-sid` for an application mounted at the root,
  `__Secure-sid` under a prefix, `sid` with `-insecure-cookies`. It is `HttpOnly`,
  `Secure` and `SameSite=Lax`, with no `Max-Age` (the server enforces the
  lifetime), and its path is the application's mount prefix. A response that sets
  or clears the cookie gets `Cache-Control: private` unless you set a
  `Cache-Control` yourself. A cookie that no longer matches a session
  (malformed, unknown, expired) is cleared once.
- Sessions live in memory, shared by all applications (their ids are kept apart
  by application name), and are lost when the server restarts. The store is
  limited to `-session-memory-mib` (default 64); when it is full the least
  recently used sessions are dropped first, so a visitor may be logged out
  early under memory pressure.
- Concurrent requests on one session: the last write wins, because the whole
  table is replaced. Keep session data small, and keep anything that must not
  race in the database.

### CSRF protection

Two layers, so a forged cross-site request cannot act as a logged-in visitor.

1. **Origin check (every application, no Lua needed).** The server refuses (403,
   before any application code runs) a `POST`, `PUT`, `PATCH` or `DELETE` that a
   browser marks as cross-site or same-site (`Sec-Fetch-Site`), or, when that
   header is missing, whose `Origin` does not match the `Host`. Requests with
   neither header (curl, other servers) are allowed. Calls made with `apps.call`
   do not pass through it. Behind a reverse proxy, keep the original `Host`
   header, or browsers' same-origin requests will be refused. There is no way to
   trust another origin yet.
2. **Token (with `session.middleware`).** `csrf.token(req)` returns the
   session's token (43 characters, made on first use); `html.csrf_field(req)`
   returns `<input type="hidden" name="_csrf" value="...">` for a form:

   ```lua
   html.form({ method = "post", action = "/save" },
       html.csrf_field(req),
       html.input({ name = "title" }))
   ```

   A script sends the token in the `X-CSRF-Token` header (put `csrf.token(req)`
   in a `<meta>` tag or a `js.data` value). The middleware checks it, in constant
   time, before the handler runs, on every unsafe method of a request that has a
   session; a missing or wrong token is a 403 and the handler does not run. The
   reason goes to the log, never to the visitor.

Details worth knowing:

- Asking for a token creates the session when the visitor has none: the form
  about to be posted needs something to be checked against. A request without a
  session is not checked (there is nothing to forge); layer 1 still applies.
- A session that exists but was never given a token (for example one created by
  a JSON login, never by a page with a form) fails every unsafe request until
  `csrf.token(req)` has run for it. Either fetch the token and send it, or switch
  the token layer off with `session.middleware{ csrf = false }` for an
  application that authenticates some other way. The Origin check stays on.
- `session.renew(req)` drops the token (a new id is a new privilege level);
  the next `csrf.token(req)` makes a fresh one. A page rendered after `renew` in
  the same request gets a fresh token; one rendered before it gets a dead one.
- `csrf.token` and `html.csrf_field` raise an error when `session.middleware` is
  not active for `req`, and after `session.destroy(req)` (redirect instead of
  rendering a form).
- A response that carries a token gets `Cache-Control: private` unless you set a
  `Cache-Control` yourself.
- A multipart form carries the token like any other: put `html.csrf_field(req)`
  inside the form (it arrives as the text field `_csrf`), or send the
  `X-CSRF-Token` header from a script.

## storage

Files live in S3-compatible object storage (design: `docs/STORAGE_DESIGN.md`).
The `storage` module and `res.file` exist only in applications that hold a
storage grant (`-storage FILE`, or `-storage-memory` for development); every
other application has neither. Keys are relative to the application: a key is
1 to 512 bytes of segments made of `A-Za-z0-9._-` separated by `/` (no empty
segment, no `.` or `..`, no leading `/`), and the runtime confines every call to
the application's own prefix. Use random keys (`random.token(16)`) and keep the
user's file name in the database.

```lua
local info = storage.put("avatars/" .. random.token(16), data, { content_type = "image/png" })
-- info: { size, content_type, etag, modified }; returns only after the store has the object

local obj = storage.get(key)     -- an object, or nil when there is none
obj.size, obj.content_type, obj.etag, obj.modified   -- modified is epoch seconds, like time.now()
obj:text()                       -- the bytes as a string (a copy; avoid for big files)

storage.head(key)                -- { size, content_type, etag, modified } or nil
storage.delete(key)              -- deleting a missing key is not an error
storage.copy(from_key, to_key)   -- inside the store; no bytes pass through the application
storage.list(prefix [, { limit = 100, after = key }])   -- { keys = {...}, next = key_or_nil }
```

- `data` must be a string of at most the grant's object limit (8 MiB by
  default). Larger files are meant for presigned direct transfers (not built
  yet). A stored object larger than the limit cannot be read with `get` either.
- `content_type` is the application's choice; the client's declared type is
  untrusted. `put` options are exactly `content_type`, `list` options exactly
  `limit` (1 to 1000) and `after`; anything else is an error.
- Every call has an async form (`storage.get_async`, `put_async`, `head_async`,
  `delete_async`, `copy_async`, `list_async`) that returns a future; see
  `parallel.all`. They share the limit of 16 pending futures per request. Bad
  arguments and keys raise at the call, store failures at `await`.
- A failure raises a table `{ kind, message }`. Kinds: `not_found` (only `copy`
  of a missing source: `get` and `head` return nil), `too_large`, `timeout`,
  `canceled`, `denied`, `unavailable`, `invalid` (a bad key, prefix or content
  type), `error`. The message is fixed text; the store's own error (which can
  name an endpoint, a bucket or a key) goes to the log only.
- Reads are served from a shared RAM cache when they can be, and this server's
  own writes are visible at once. Another server instance sees a change only
  after the cache's time to live (30 s by default). Never overwrite a key you
  need to change atomically: write a new random key and keep it in the database.

### res.file

```lua
return res.file(obj [, { filename = "report.pdf", inline = false }])
```

Serves an object as the response. The body is the object's own bytes, shared
read-only with the cache, so nothing is copied through a Lua string.

- `Content-Type` is the stored type; `ETag` and `Last-Modified` are set, and a
  matching `If-None-Match` (GET or HEAD) gets a bodyless 304.
- Only `image/png`, `image/jpeg`, `image/gif`, `image/webp`, `text/plain` and
  `application/pdf` can be shown inline (and are, unless `inline = false`).
  Every other type is sent as an attachment whatever `inline` says, so an
  uploaded HTML or SVG file cannot run as a page on your origin.
- `Content-Security-Policy: sandbox` is always added, and `Cache-Control` is
  `private` unless you change it with `res.header`.
- `filename` is 1 to 255 bytes of text without control characters, `/` or `\`;
  non-ASCII names are encoded for the header. Options are exactly `filename`
  and `inline`.

## Uploads

A `multipart/form-data` body (an HTML form with `enctype="multipart/form-data"`)
is read completely into memory and parsed before your handler runs; nothing is
ever written to a temporary file. Its text fields arrive in `req.form`, its
files in `req.files`, and `req.body` is empty.

```lua
app.post("/avatar", function(req)
    local f = req.files.avatar                  -- nil when none was chosen
    if not f or f.size == 0 then return res.text("choose a file", 400) end
    local key = "avatars/" .. random.token(16)
    storage.put(key, f, { content_type = "image/png" })   -- bytes go straight in
    db.exec("UPDATE users SET avatar = ?, avatar_name = ? WHERE id = ?",
        { key, f.filename, req.session.user_id })
    return res.redirect("/", 303)
end, { max_body = 5 * 1024 * 1024 })
```

- An upload has `filename`, `content_type`, `size` and `upload:text()`. Both
  `filename` and `content_type` are what the client claimed and are not to be
  trusted: the file name is reduced to its last path segment with control
  characters removed (at most 255 bytes), and you choose the type you store.
  Never use the file name as a storage key; keep it in the database as text.
- `storage.put(key, upload, opts)` accepts the upload object itself, so the file
  is not copied into a Lua string first. Check `f.size`, and look at the first
  bytes (`f:text()`) if you must be sure a file is what it says it is.
- A file input left empty is sent by browsers as a part with no file name; it
  appears as an empty text field in `req.form`, not in `req.files`.
- A form may have at most 64 parts, at most 16 of them files; a text field may be
  at most 1 MiB. A repeated field name keeps its first value. A body that cannot
  be parsed gets `400` before your handler runs.
- **Size limits.** `-max-body` (default 1 MiB) applies to every route. A route
  that takes bigger bodies says so itself, as a third argument:
  `app.post("/avatar", handler, { max_body = 5 * 1024 * 1024 })`, a whole
  number of bytes from 1 to 268,435,456 (256 MiB). The limit is for that route
  only; an unknown option name or a bad value stops the application from
  loading. A declared length over the limit gets `413` without the body being read.
- **Memory.** Bodies are held in memory, so the server keeps one budget for all
  bodies in flight (`-upload-memory-mib`, default 64) and counts a body twice (the
  bytes and the Lua string). A request that does not fit right now gets `503`
  with `Retry-After: 1`; one that could never fit gets `413`. The server's own
  read and write timeouts (30 seconds) also apply, so a very large upload over a
  slow connection may not finish.
