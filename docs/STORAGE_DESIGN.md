# Object storage (S3) and the no-disk rule

Status: **v2, approved 2026-11-10 with all five recommendations** (see
Decisions). Build steps 1 and 2 (`internal/objstore`, `config.Storage`, `internal/objcache`) are
verified; step 3 (`storage` module, `res.file`, wiring) is written, not yet run. v2 makes "through the server, with a RAM cache in front of S3" the
default path (the first draft made direct browser-to-S3 transfers the default).

## The rule

Raw files (uploads, generated documents, exports, avatars, attachments) live in
S3-compatible object storage and nowhere else. MariaDB holds database records,
including each file's metadata (owner, original name, size, content type, S3
key). **The runtime never writes application data to local disk**: no temp
files, no spool directory, no cache directory. Speed comes from memory.

What stays on disk, because it is deployment content and not runtime data (an
assumption, see Decisions): each application's own source and static assets
(read-only), the TLS certificate and key, and configuration files.

Enforcement, so the rule is a tested property:

1. Lua already has no `io` or `os` library.
2. **A build-failing scan (written, not yet run).** `internal/nodisk` parses every
   non-test Go file under `cmd/` and `internal/` and fails `go test` on any use of
   `os.Create`, `CreateTemp`, `MkdirTemp`, `Mkdir`, `MkdirAll`, `WriteFile`,
   `Rename`, `Truncate`, `Symlink`, `Link`, `os.OpenFile` (except with `os.O_RDONLY`),
   the `io/ioutil` and `syscall` and `x/sys/unix` equivalents, and any call to
   `ParseMultipartForm`, `ReadForm` or `FormFile` (net/http and mime/multipart
   spill form data to temp files). It reads the syntax tree, so renamed imports
   and function values are caught and comments and strings are not. An allowlist
   exists and is empty; an entry needs a written reason, and an entry that matches
   nothing is itself an error. Two self-tests feed it sample code, so the scan
   cannot pass by finding nothing, and the real scan refuses to pass if it saw
   fewer than 20 files.
   **What it does not cover:** third-party dependencies (the MySQL driver, the S3
   client) and anything they do internally, cgo, `os/exec`, and the Go runtime
   itself (profiles, core dumps, swap). The first two are checked by reading the
   dependencies' behaviour when they are added (the S3 client must be configured
   to buffer in memory); the operator owns the last (see "RAM holds private data").
3. Multipart bodies are parsed by our own part-by-part reader over the body
   already held in memory, never by net/http's form parser.

## The default path: write to S3, read from RAM

- **Write = write-through.** `storage.put` returns only after S3 has
  acknowledged the object. Write-behind (acknowledge first, upload later) is
  rejected on purpose: with no disk, an acknowledged file that only exists in
  RAM is lost on a crash. The cost is one S3 round trip per write (tens of
  milliseconds); `storage.put_async` overlaps it with other work.
- **Read = read-through cache.** `storage.get` answers from a process-wide RAM
  cache when it can; on a miss it fetches from S3, keeps the object, and returns
  it. Concurrent misses for one key share one S3 request (single flight).
- **Freshness.** An entry is served without any S3 call for its TTL (default
  30 s, `cache_ttl` per grant, 0 = always revalidate). After that the next read
  revalidates with a conditional request (`If-None-Match`): a "not modified"
  answer costs one small round trip and renews the entry; a changed object is
  fetched again.
- **This process's own writes are exact.** `put`, `delete` and the destination
  of `copy` update or drop the cache entry immediately. **Other server instances
  learn of a change only after their TTL.** Consequences, stated plainly: a
  deleted file can stay readable on another instance for up to the TTL; an
  overwritten file can be stale there for up to the TTL. The remedy is the usual
  one: never overwrite, use a fresh random key for each version
  (`random.token(16)`), keep the key in MariaDB, and let authorization (the
  database row) decide whether anyone is told the key.
- **Bounded memory, set by the operator.** The cache limit is the `cache_size`
  setting in the storage file: `"512MiB"`, `"2GiB"`, `"1.5GiB"`, or `"0"` for no
  cache (binary units only; default 64 MiB; at most 256 GiB). The flag
  `-storage-cache-mib` overrides the file; the file overrides the default. It is
  one budget for the whole process, shared by every application. Entries are
  evicted least recently used first, charged as body plus a fixed overhead per
  entry. **A big cache raises the garbage collector's ceiling:** the cache is live
  heap, and the heap may grow to about live size times (1 + GC percent / 100)
  before a cycle runs (README, "Memory and the garbage collector"). With a
  multi-GiB cache and the automatic GC percent (up to 1600) that product can
  exceed the machine, so set `-memory-limit-mib` (or lower `-gc-percent`) whenever
  `cache_size` is large; the start-up log will warn when the two disagree. An object larger
  than an eighth of the cache is served but not kept (so one big file cannot
  flush every small one), and nothing above the grant's `max_object_mib` (8) goes
  through the server at all.
- **Where the cache sits.** Below authorization, never in front of it. A client
  never gets a cached byte unless the application's own Lua code called
  `storage.get` for that request. The cache key is the confined full key
  (grant + application prefix + key), so one application cannot read another's
  cached objects any more than its stored ones.

## What an application sees

The `storage` module exists only for applications that hold a grant (default-deny
like `db` and `apps`):

```lua
-- Writing: goes to S3 and is acknowledged only after S3 has it.
storage.put(key, data_or_upload [, { content_type = "text/csv" }])   --> { size, etag }

-- Reading: from RAM when it can, otherwise from S3 (and kept in RAM).
local obj = storage.get(key)     --> an object, or nil if there is none
obj.size, obj.content_type, obj.etag, obj.modified
obj:text()                       -- the bytes as a Lua string (a copy; avoid for big files)

-- Serving: zero-copy from the cache to the response.
return res.file(obj, { filename = "report.pdf", inline = false })

storage.head(key)                --> { size, content_type, etag, modified } or nil
storage.delete(key)
storage.copy(from_key, to_key)   -- inside the bucket; no bytes pass through us
storage.list(prefix [, { limit = 100, after = key }])   --> { keys = { ... }, next = key_or_nil }

-- Files bigger than max_object_mib go straight between the browser and S3.
storage.upload_url(key, { max_size = 200e6, content_type = "video/", expires = 300 })  --> { url, fields }
storage.download_url(key, { expires = 60, filename = "big.zip" })                      --> url
```

- **Keys** are relative to the application: the runtime prepends
  `<grant prefix><application name>/`. A key is 1 to 512 bytes of segments made of
  `A-Za-z0-9._-` separated by `/`; no empty segment, no `.` or `..`, no leading
  `/`. Use random keys and keep the user's file name in MariaDB.
- **`res.file(obj, opts)`** sends the cached bytes without copying them through a
  Lua string. It sets `Content-Type` from the stored type, `Content-Length`,
  `ETag`, answers `If-None-Match` with 304, and uses `Cache-Control: private`
  unless the application sets another. It forces
  `Content-Disposition: attachment` for anything that is not on a short allowlist
  of types a browser cannot run (PNG, JPEG, GIF, WebP, plain text, PDF), whatever
  `inline` says, and adds `Content-Security-Policy: sandbox`, so a hostile HTML or
  SVG upload cannot run script on our origin. `nosniff` is already global.
- **Uploads through the server.** A multipart form is parsed from the buffered
  body into `req.form` (text fields, so `_csrf` works as for any form) and
  `req.files.<field>`: an upload object with `filename` and `content_type` (both
  client-supplied, so untrusted) and `size`. It is passed straight to
  `storage.put`, again without a Lua string copy:

  ```lua
  app.post("/avatar", function(req)
      local up = req.files.avatar
      if not up or up.size > 2e6 then return res.text("bad upload", 400) end
      local key = "avatars/" .. random.token(16)
      storage.put(key, up, { content_type = "image/png" })  -- the app decides the type
      db.exec("INSERT INTO files (owner, s3_key, name, size) VALUES (?, ?, ?, ?)", { ... })
      return res.redirect("/profile", 303)
  end, { max_body = 3 * 1024 * 1024 })
  ```

  Route option `max_body` raises the body limit for that route only (default stays
  the application's `-max-body`, 1 MiB).
- **Direct transfers for big files** (presigned POST and GET) are the option, not
  the default: the app authorizes, calls `upload_url` or `download_url`, and the
  bytes go browser to S3. After an upload the app verifies with `storage.head`
  (and a short ranged read) before writing its MariaDB row; a bucket lifecycle
  rule on a `pending/` prefix removes abandoned uploads.

## Upload memory

Bodies are read into memory before a Lua state runs, so concurrent uploads would
otherwise be an unbounded memory commitment (today's 1 MiB default hides this).
New: an upload budget, `-upload-memory-mib` (default 64).

- A request with `Content-Length` above its route's `max_body` is answered 413
  before any body is read.
- Otherwise the request reserves its declared length (or `max_body` if the length
  is not declared) from the budget before reading; if the budget is full it waits
  briefly, then gets 503 with `Retry-After`. The reservation is released when the
  request ends.
- Multipart parsing is bounded: at most 16 parts, 8 KiB of headers per part, and
  the sum of all parts cannot exceed `max_body`.

## Operator configuration

`-storage FILE` (TOML, default-deny, checked at start-up like `-databases`):

```toml
cache_size = "2GiB"          # RAM for the read cache, whole process; "0" = no cache (default 64MiB)

[[storage]]
name = "files"
endpoint = "https://s3.eu-central-1.amazonaws.com"   # any S3-compatible service
region = "eu-central-1"
bucket = "hoosier-prod"
prefix = "apps/"             # optional; the application name is appended
path_style = false           # true for MinIO and some other services
access_key_env = "HOOSIER_S3_ACCESS_KEY"
secret_key_env = "HOOSIER_S3_SECRET_KEY"
apps = ["forum"]             # or ["*"]: every loaded application (each still confined to its own prefix)
max_object_mib = 8           # largest object that goes through the server
max_upload_mib = 200         # ceiling for upload_url max_size
cache_ttl = "30s"
```

and flags `-storage-cache-mib` (overrides `cache_size`; default 64) and
`-upload-memory-mib` (64). `apps = ["*"]` is how
"files go to S3 by default" is expressed: one explicit operator line gives every
application the module, with nothing else shared between them. There is also
`-storage-memory`, a development backend that keeps objects in RAM only: not
durable, labeled as such in the start-up log, still never on disk.

Credentials come from the named environment variables, never from the file, a
flag, Lua, a log line or an error. Start-up checks that the variables are set, the
bucket is reachable and the named applications exist, and refuses to start
otherwise. Recommended bucket setup (documented, not enforced): an access key
limited to the bucket and prefix, public access blocked, a lifecycle rule for
`pending/`, CORS only if scripts upload directly.

## Security

- **Isolation** by prefix, applied in Go on every call after key validation; the
  cache key includes the prefix.
- **RAM holds private data.** Cached files sit in process memory like session
  data does. The operating system may page them to its swap, which this server
  cannot prevent: use encrypted swap or no swap on a host that serves private
  files. Stated as an operator requirement in the deployment docs.
- **Presigned URLs are capabilities**: default expiry 300 s, maximum 3600 s for
  downloads and 900 s for uploads, never logged. Upload policies sign the exact
  key, a `content-length-range` and the content-type condition; downloads sign a
  `response-content-disposition`.
- **Uploaded bytes are untrusted**: the declared type and file name are
  client-supplied. The application chooses the stored `content_type`, and
  `res.file` refuses to render risky types inline.
- **Errors** are sanitized like `db`'s: `{kind, message}` with kinds `not_found`,
  `too_large`, `timeout`, `canceled`, `denied`, `unavailable`, `error`. S3's text,
  the endpoint and credentials go to the log only.
- **No SSRF**: the endpoint is the operator's; an application never makes the
  server fetch a URL it chose.
- **Limits**: every call runs inside the request deadline and is cancelled with
  it; `list` returns at most 1000 keys; the futures limit (16) covers `*_async`.

## Architecture

- `internal/objstore`: `Store` interface (`Put`, `Get`, `GetIfChanged`, `Head`,
  `Delete`, `Copy`, `List`, `PresignGet`, `PresignPost`), error kinds,
  `Confined(store, prefix)`, a `Memory` implementation (the test double and the
  `-storage-memory` backend; RAM only), and the S3 implementation (client library
  per Decisions).
- `internal/objcache`: the bounded LRU, TTL, conditional revalidation and single
  flight in front of any `Store`; the clock is injected for tests.
- `luaapi/storage.go` (prepare / run / finish like `db` and `apps`), the object
  and upload userdata, `res.file`, `req.files`; `luaapi/request.go` gains the
  multipart reader.
- `appmgr`: the upload budget, early 413, route option `max_body`.
- `config.Storage`, `cmd/hoosier/storage.go`, flags, `Deps.Storage`.
- Tests: confinement and key rules; cache hit, miss, TTL, revalidation, own-write
  invalidation, eviction by bytes, oversize bypass, single flight under `-race`;
  `res.file` headers, 304 and forced attachment; multipart parsing with hostile
  input (too many parts, giant headers, missing boundary); upload budget and 413;
  presign output checked offline; the no-disk scan; an opt-in real-MinIO test
  (`HOOSIER_TEST_S3_*`).

## Not in this step

- Streaming through the server beyond `max_object_mib` (big files go direct).
- Resumable or multi-gigabyte uploads; image processing; virus scanning.
- Cache sharing between instances (each has its own; TTL bounds the staleness).
- Per-user quotas (count them in MariaDB); serving static assets from S3.

## Build order

1. `internal/objstore` (interface, errors, `Confined`, `Memory`) and
   `config.Storage`, with tests.
2. `internal/objcache` with tests.
3. `luaapi/storage.go`, `res.file`, `Deps` / `appmgr` / `-storage` wiring.
4. Multipart reader, `req.files`, route option `max_body`, upload budget.
5. The S3 backend and presigning; the opt-in MinIO test.
6. The no-disk scan test (`internal/nodisk`: written ahead of steps 3 to 5 so
   the rule is enforced before any upload code exists).
7. Docs and `apps/uploads` (session, CSRF, upload, MariaDB row, `res.file`).

## Decisions (all five approved 2026-11-10, as recommended)

1. **Cache semantics.** Write-through (acknowledge after S3), read-through RAM
   cache with a 30 s TTL and ETag revalidation, exact for this process, bounded
   staleness across instances (recommended). Not write-behind: with no disk it
   loses acknowledged data on a crash.
2. **Default path.** Through the server up to 8 MiB, direct presigned transfers
   for larger files (recommended).
3. **"By default".** An operator grant with `apps = ["*"]` plus a RAM-only
   `-storage-memory` development backend (recommended): every application gets
   the module by one explicit line, nothing is injected without it. Say so if you
   meant something stronger (for example, no grant file at all).
4. **S3 client.** `minio-go/v7` (recommended), `aws-sdk-go-v2`, or hand-written
   signing.
5. **Scope of "no disk"** includes the swap caveat above (recommended), with
   application source, static assets, TLS files and configuration staying on disk.

Storage comes before rate limiting; the rate-limit design stays on file.
