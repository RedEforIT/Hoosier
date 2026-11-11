package luaapi_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/luavm"
	"git.initstack.org/initstack/Hoosier/internal/objstore"
)

// stHook wraps a store so tests can count calls, fail them, or take over Get.
type stHook struct {
	objstore.Store
	fail  error
	onGet func(ctx context.Context, key string) (*objstore.Object, error)
	calls int32
}

func (h *stHook) enter() error {
	atomic.AddInt32(&h.calls, 1)
	return h.fail
}

func (h *stHook) callCount() int { return int(atomic.LoadInt32(&h.calls)) }

func (h *stHook) Put(ctx context.Context, key string, data []byte, opts objstore.PutOptions) (objstore.Info, error) {
	if err := h.enter(); err != nil {
		return objstore.Info{}, err
	}
	return h.Store.Put(ctx, key, data, opts)
}

func (h *stHook) Get(ctx context.Context, key string) (*objstore.Object, error) {
	if h.onGet != nil {
		atomic.AddInt32(&h.calls, 1)
		return h.onGet(ctx, key)
	}
	if err := h.enter(); err != nil {
		return nil, err
	}
	return h.Store.Get(ctx, key)
}

func (h *stHook) Head(ctx context.Context, key string) (objstore.Info, error) {
	if err := h.enter(); err != nil {
		return objstore.Info{}, err
	}
	return h.Store.Head(ctx, key)
}

func (h *stHook) Delete(ctx context.Context, key string) error {
	if err := h.enter(); err != nil {
		return err
	}
	return h.Store.Delete(ctx, key)
}

func (h *stHook) Copy(ctx context.Context, from, to string) (objstore.Info, error) {
	if err := h.enter(); err != nil {
		return objstore.Info{}, err
	}
	return h.Store.Copy(ctx, from, to)
}

func (h *stHook) List(ctx context.Context, prefix string, opts objstore.ListOptions) (objstore.ListResult, error) {
	if err := h.enter(); err != nil {
		return objstore.ListResult{}, err
	}
	return h.Store.List(ctx, prefix, opts)
}

// newStorageState returns a state that is "handling a request" and holds a
// storage grant on store. max 0 means the default object limit.
func newStorageState(t *testing.T, store objstore.Store, max int64) (*lua.LState, *bytes.Buffer) {
	t.Helper()
	logs := &bytes.Buffer{}
	L := luavm.New(t.TempDir())
	reg := luaapi.Install(L, luaapi.Deps{
		Logger:  slog.New(slog.NewTextHandler(logs, nil)),
		Storage: &luaapi.StorageGrant{Store: store, MaxObjectBytes: max},
	})
	reg.Seal()
	L.SetContext(context.Background())
	t.Cleanup(L.Close)
	return L, logs
}

func TestStorageAndResFileAbsentWithoutGrant(t *testing.T) {
	L := newState(t)
	doLua(t, L, `
		assert(storage == nil, "no grant, no storage global")
		assert(res.file == nil, "no grant, no res.file")
	`)
}

func TestStorageRoundTrip(t *testing.T) {
	L, _ := newStorageState(t, objstore.NewMemory(0), 0)
	doLua(t, L, `
		local info = storage.put("docs/a.txt", "hello", { content_type = "text/plain" })
		assert(info.size == 5, "put size")
		assert(info.content_type:find("text/plain", 1, true), "put content type")
		assert(info.etag ~= "", "put etag")

		local o = storage.get("docs/a.txt")
		assert(o.size == 5 and o:text() == "hello", "get")
		assert(o.content_type:find("text/plain", 1, true), "object content type")
		assert(o.etag == info.etag, "etag matches")
		assert(type(o.modified) == "number" and o.modified > 0, "modified is epoch seconds")
		assert(o.nothing == nil, "unknown field is nil")

		assert(storage.get("nope") == nil, "missing object is nil")
		assert(storage.head("nope") == nil, "missing head is nil")
		local h = storage.head("docs/a.txt")
		assert(h.size == 5 and h.etag == info.etag, "head")

		local c = storage.copy("docs/a.txt", "docs/b.txt")
		assert(c.size == 5, "copy")
		assert(storage.get("docs/b.txt"):text() == "hello", "copy has the bytes")
		storage.put("other/z", "z")

		local l = storage.list("docs/")
		assert(#l.keys == 2 and l.keys[1] == "docs/a.txt" and l.keys[2] == "docs/b.txt", "list")
		assert(l.next == nil, "no next on the last page")
		local p1 = storage.list("docs/", { limit = 1 })
		assert(#p1.keys == 1 and p1.next == "docs/a.txt", "first page")
		local p2 = storage.list("docs/", { limit = 1, after = p1.next })
		assert(#p2.keys == 1 and p2.keys[1] == "docs/b.txt", "second page")

		storage.delete("docs/a.txt")
		storage.delete("docs/a.txt")
		assert(storage.get("docs/a.txt") == nil, "deleted")

		local ok, e = pcall(storage.copy, "missing", "x")
		assert(not ok and e.kind == "not_found", "copy of a missing object")
	`)
}

func TestStorageRejectsBadKeys(t *testing.T) {
	L, _ := newStorageState(t, objstore.NewMemory(0), 0)
	doLua(t, L, `
		local bad = { "", "../x", "/abs", "a//b", "a/./b", "a b", string.rep("k", 600) }
		for i, k in ipairs(bad) do
			for _, fn in ipairs({ storage.get, storage.head, storage.delete }) do
				local ok, e = pcall(fn, k)
				assert(not ok and type(e) == "table" and e.kind == "invalid", "bad key #" .. i)
			end
			local ok, e = pcall(storage.put, k, "x")
			assert(not ok and type(e) == "table" and e.kind == "invalid", "put bad key #" .. i)
		end
		local ok, e = pcall(storage.copy, "fine", "../x")
		assert(not ok and e.kind == "invalid", "copy destination")
		ok, e = pcall(storage.list, "../x")
		assert(not ok and e.kind == "invalid", "list prefix")
		ok, e = pcall(storage.list, "a/", { after = "../x" })
		assert(not ok and e.kind == "invalid", "list after")
	`)
}

func TestStorageSizeLimits(t *testing.T) {
	mem := objstore.NewMemory(0)
	h := &stHook{Store: mem}
	if _, err := mem.Put(context.Background(), "big", bytes.Repeat([]byte("x"), 20), objstore.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	L, _ := newStorageState(t, h, 10)
	doLua(t, L, `
		local ok, e = pcall(storage.put, "k", string.rep("x", 11))
		assert(not ok and e.kind == "too_large", "put over the limit")
		storage.put("k", string.rep("x", 10))
		local ok2, e2 = pcall(storage.get, "big")
		assert(not ok2 and e2.kind == "too_large", "get over the limit")
	`)
	// The oversized put never reached the store; the second put and the get did.
	if got := h.callCount(); got != 2 {
		t.Errorf("store calls = %d, want 2 (the oversized put must not reach the store)", got)
	}
}

func TestStorageArgumentErrors(t *testing.T) {
	L, _ := newStorageState(t, objstore.NewMemory(0), 0)
	doLua(t, L, `
		local function msg(fn, ...)
			local ok, e = pcall(fn, ...)
			assert(not ok, "expected an error")
			return tostring(e)
		end
		assert(msg(storage.put, "a", "x", { contnet_type = "text/plain" }):find("unknown option", 1, true), "misspelled option")
		assert(msg(storage.put, "a", "x", { content_type = 5 }):find("content_type", 1, true), "content_type type")
		assert(msg(storage.put, "a", "x", { content_type = "" }):find("content_type", 1, true), "content_type empty")
		assert(msg(storage.put, "a", "x", "text/plain"):find("options", 1, true), "options must be a table")
		assert(msg(storage.put, "a", 5):find("data must be a string", 1, true), "data type")
		assert(msg(storage.put, "a"):find("data must be a string", 1, true), "data missing")
		assert(msg(storage.list, "a/", { limit = 0 }):find("limit", 1, true), "limit 0")
		assert(msg(storage.list, "a/", { limit = 1001 }):find("limit", 1, true), "limit 1001")
		assert(msg(storage.list, "a/", { limit = 1.5 }):find("limit", 1, true), "limit 1.5")
		assert(msg(storage.list, "a/", { limt = 5 }):find("unknown option", 1, true), "misspelled list option")
		assert(msg(storage.get):find("string expected", 1, true), "key missing")
	`)
}

func TestStorageErrorsAreSanitized(t *testing.T) {
	cause := errors.New("PUT https://AKIAEXAMPLE:topsecret@s3.internal.example/bucket/apps/forum/a failed")
	h := &stHook{Store: objstore.NewMemory(0), fail: &objstore.Error{Kind: objstore.KindUnavailable, Err: cause}}
	L, logs := newStorageState(t, h, 0)
	doLua(t, L, `
		local ok, e = pcall(storage.put, "a", "x")
		assert(not ok and type(e) == "table", "error is a table")
		assert(e.kind == "unavailable", "kind")
		assert(e.message == "storage unavailable", "generic message")
		local s = tostring(e)
		assert(s:find("unavailable", 1, true), "tostring names the kind")
		assert(not s:find("topsecret", 1, true) and not s:find("internal", 1, true), "tostring leaks nothing")

		-- a failing get is an error too, not a nil
		local ok2, e2 = pcall(storage.get, "a")
		assert(not ok2 and e2.kind == "unavailable", "get failure")
	`)
	if !strings.Contains(logs.String(), "kind=unavailable") {
		t.Errorf("the failure was not logged with its kind; log:\n%s", logs.String())
	}
}

func TestStorageErrorKindsFromTheStore(t *testing.T) {
	cases := map[objstore.Kind]string{
		objstore.KindDenied:   "denied",
		objstore.KindTimeout:  "timeout",
		objstore.KindTooLarge: "too_large",
		objstore.KindError:    "error",
	}
	for kind, want := range cases {
		h := &stHook{Store: objstore.NewMemory(0), fail: &objstore.Error{Kind: kind, Err: errors.New("detail")}}
		L, _ := newStorageState(t, h, 0)
		doLua(t, L, `
			local ok, e = pcall(storage.head, "a")
			assert(not ok and e.kind == "`+want+`", "kind: " .. tostring(e and e.kind))
			assert(not tostring(e):find("detail", 1, true), "cause is not shown")
		`)
	}
	// A plain error that is not an objstore.Error becomes kind "error".
	h := &stHook{Store: objstore.NewMemory(0), fail: errors.New("boom with details")}
	L, _ := newStorageState(t, h, 0)
	doLua(t, L, `
		local ok, e = pcall(storage.delete, "a")
		assert(not ok and e.kind == "error" and not tostring(e):find("boom", 1, true), "unknown failure")
	`)
}

func TestStorageIsConfinedPerApplication(t *testing.T) {
	mem := objstore.NewMemory(0)
	sa, err := objstore.Confined(mem, "apps/a/")
	if err != nil {
		t.Fatal(err)
	}
	sb, err := objstore.Confined(mem, "apps/b/")
	if err != nil {
		t.Fatal(err)
	}
	La, _ := newStorageState(t, sa, 0)
	Lb, _ := newStorageState(t, sb, 0)
	doLua(t, La, `storage.put("secret", "A")`)
	doLua(t, Lb, `
		assert(storage.get("secret") == nil, "b must not see a's object")
		assert(#storage.list("").keys == 0, "b lists nothing of a's")
		storage.put("secret", "B")
	`)
	for key, want := range map[string]string{"apps/a/secret": "A", "apps/b/secret": "B"} {
		o, err := mem.Get(context.Background(), key)
		if err != nil || string(o.Data) != want {
			t.Errorf("%s = %v, %v; want %q", key, o, err, want)
		}
	}
}

func TestStorageOnlyWhileHandlingARequest(t *testing.T) {
	L := luavm.New(t.TempDir())
	luaapi.Install(L, luaapi.Deps{
		Logger:  slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		Storage: &luaapi.StorageGrant{Store: objstore.NewMemory(0)},
	})
	t.Cleanup(L.Close)
	doLua(t, L, `
		local ok, e = pcall(storage.get, "a")
		assert(not ok and tostring(e):find("while handling a request", 1, true), "refused while the app loads")
	`)
}

func TestStorageAsyncMatchesSync(t *testing.T) {
	L, _ := newStorageState(t, objstore.NewMemory(0), 0)
	doLua(t, L, `
		local p, q = storage.put_async("a", "A"), storage.put_async("b", "B")
		local pi, qi = parallel.all(p, q)
		assert(pi.size == 1 and qi.size == 1, "put_async results")

		local a, b = parallel.all(storage.get_async("a"), storage.get_async("b"))
		assert(a:text() == "A" and b:text() == "B", "get_async results")
		assert(storage.get_async("zzz"):await() == nil, "missing object is nil through a future")
		assert(storage.head_async("a"):await().size == 1, "head_async")
		assert(storage.copy_async("a", "c"):await().size == 1, "copy_async")
		assert(#storage.list_async(""):await().keys == 3, "list_async")
		storage.delete_async("c"):await()
		assert(storage.get("c") == nil, "delete_async")
	`)
}

func TestStorageAsyncRunsConcurrently(t *testing.T) {
	mem := objstore.NewMemory(0)
	for k, v := range map[string]string{"a": "A", "b": "B"} {
		if _, err := mem.Put(context.Background(), k, []byte(v), objstore.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	var started int32
	both := make(chan struct{})
	h := &stHook{Store: mem}
	h.onGet = func(ctx context.Context, key string) (*objstore.Object, error) {
		if atomic.AddInt32(&started, 1) == 2 {
			close(both)
		}
		select {
		case <-both:
			return mem.Get(ctx, key)
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			return nil, errors.New("reads did not run at the same time")
		}
	}
	L, _ := newStorageState(t, h, 0)
	doLua(t, L, `
		local a, b = parallel.all(storage.get_async("a"), storage.get_async("b"))
		assert(a:text() == "A" and b:text() == "B", "both reads finished")
	`)
}

func TestStorageAsyncArgumentErrorsRaiseAtTheCall(t *testing.T) {
	h := &stHook{Store: objstore.NewMemory(0)}
	L, _ := newStorageState(t, h, 0)
	doLua(t, L, `
		local ok, e = pcall(storage.get_async, "../x")
		assert(not ok and e.kind == "invalid", "bad key raises at the call")
		ok, e = pcall(storage.put_async, "a", 5)
		assert(not ok, "bad data raises at the call")
	`)
	if got := h.callCount(); got != 0 {
		t.Errorf("store calls = %d, want 0: bad arguments must never reach the store", got)
	}
}

func TestStorageAsyncFailureRaisesAtAwait(t *testing.T) {
	h := &stHook{Store: objstore.NewMemory(0), fail: &objstore.Error{Kind: objstore.KindUnavailable, Err: errors.New("secret detail")}}
	L, _ := newStorageState(t, h, 0)
	doLua(t, L, `
		local f = storage.get_async("a")
		local ok, e = pcall(function() return f:await() end)
		assert(not ok and e.kind == "unavailable", "failure appears at await")
		assert(not tostring(e):find("secret", 1, true), "sanitized")
	`)
}

func TestStorageAsyncSharesTheFutureLimit(t *testing.T) {
	L, _ := newStorageState(t, objstore.NewMemory(0), 0)
	doLua(t, L, `
		local fs = {}
		for i = 1, 16 do fs[i] = storage.head_async("k" .. i) end
		local ok, e = pcall(storage.head_async, "one-too-many")
		assert(not ok and tostring(e):find("too many pending", 1, true), "17th future is refused")
		for i = 1, 16 do assert(fs[i]:await() == nil) end
	`)
}

func fileResponse(t *testing.T, L *lua.LState, expr string) *luaapi.Response {
	t.Helper()
	resp, err := luaapi.ToResponse(eval(t, L, expr))
	if err != nil {
		t.Fatalf("%s: %v", expr, err)
	}
	return resp
}

func putObject(t *testing.T, mem *objstore.Memory, key, contentType, body string) objstore.Info {
	t.Helper()
	info, err := mem.Put(context.Background(), key, []byte(body), objstore.PutOptions{ContentType: contentType})
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestResFileHeadersForASafeType(t *testing.T) {
	mem := objstore.NewMemory(0)
	info := putObject(t, mem, "f", "image/png", "PNGDATA")
	L, _ := newStorageState(t, mem, 0)

	r := fileResponse(t, L, `res.file(storage.get("f"))`)
	if r.Status != 200 || string(r.Body) != "PNGDATA" {
		t.Fatalf("status %d, body %q", r.Status, r.Body)
	}
	if !r.Conditional {
		t.Error("res.file must make a conditional response")
	}
	want := map[string]string{
		"Content-Type":            "image/png",
		"Content-Disposition":     "inline",
		"Content-Security-Policy": "sandbox",
		"Cache-Control":           "private",
		"Etag":                    info.ETag,
	}
	for k, v := range want {
		if got := r.Header.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if r.Header.Get("Last-Modified") == "" {
		t.Error("Last-Modified is missing")
	}
}

func TestResFileForcesAttachmentForRiskyTypes(t *testing.T) {
	mem := objstore.NewMemory(0)
	putObject(t, mem, "page", "text/html", "<script>alert(1)</script>")
	putObject(t, mem, "svg", "image/svg+xml", "<svg onload=alert(1)/>")
	putObject(t, mem, "js", "application/javascript", "alert(1)")
	putObject(t, mem, "pdf", "application/pdf", "%PDF")
	L, _ := newStorageState(t, mem, 0)

	for _, key := range []string{"page", "svg", "js"} {
		for _, opts := range []string{``, `, { inline = true }`} {
			r := fileResponse(t, L, `res.file(storage.get("`+key+`")`+opts+`)`)
			if got := r.Header.Get("Content-Disposition"); !strings.HasPrefix(got, "attachment") {
				t.Errorf("%s%s: Content-Disposition = %q, want attachment", key, opts, got)
			}
			if r.Header.Get("Content-Security-Policy") != "sandbox" {
				t.Errorf("%s: missing CSP sandbox", key)
			}
		}
	}
	if got := fileResponse(t, L, `res.file(storage.get("pdf"))`).Header.Get("Content-Disposition"); got != "inline" {
		t.Errorf("pdf default disposition = %q, want inline", got)
	}
	if got := fileResponse(t, L, `res.file(storage.get("pdf"), { inline = false })`).Header.Get("Content-Disposition"); got != "attachment" {
		t.Errorf("pdf with inline = false: %q, want attachment", got)
	}
}

func TestResFileFilename(t *testing.T) {
	mem := objstore.NewMemory(0)
	putObject(t, mem, "f", "application/pdf", "%PDF")
	L, _ := newStorageState(t, mem, 0)

	got := fileResponse(t, L, `res.file(storage.get("f"), { filename = "report.pdf", inline = false })`).Header.Get("Content-Disposition")
	if !strings.HasPrefix(got, "attachment") || !strings.Contains(got, "filename=report.pdf") {
		t.Errorf("Content-Disposition = %q", got)
	}
	got = fileResponse(t, L, `res.file(storage.get("f"), { filename = "résumé.pdf" })`).Header.Get("Content-Disposition")
	if !strings.HasPrefix(got, "inline") || !strings.Contains(got, "filename*=") || strings.Contains(got, "é") {
		t.Errorf("non-ASCII name must be encoded, got %q", got)
	}
	got = fileResponse(t, L, `res.file(storage.get("f"), { filename = 'a"b; x=y.pdf' })`).Header.Get("Content-Disposition")
	if strings.Count(got, ";") > 1 && !strings.Contains(got, `\"`) {
		t.Errorf("quotes in a filename must be escaped, got %q", got)
	}

	doLua(t, L, `
		local o = storage.get("f")
		local bad = { "", "a/b", "a\\b", "line\nbreak", "nul\0byte", string.rep("n", 300) }
		for i, name in ipairs(bad) do
			local ok = pcall(res.file, o, { filename = name })
			assert(not ok, "bad filename #" .. i)
		end
		assert(not pcall(res.file, o, { filename = 5 }), "filename type")
		assert(not pcall(res.file, o, { inline = "yes" }), "inline type")
		assert(not pcall(res.file, o, { inlne = true }), "misspelled option")
		assert(not pcall(res.file, "not an object"), "needs an object")
		assert(not pcall(res.file), "needs an argument")
	`)
}

func TestResFileSharesTheObjectBytes(t *testing.T) {
	mem := objstore.NewMemory(0)
	putObject(t, mem, "f", "image/png", "0123456789")
	L, _ := newStorageState(t, mem, 0)
	stored, err := mem.Get(context.Background(), "f")
	if err != nil {
		t.Fatal(err)
	}
	r := fileResponse(t, L, `res.file(storage.get("f"))`)
	if len(r.Body) == 0 || &r.Body[0] != &stored.Data[0] {
		t.Error("res.file copied the bytes; it must serve the object's own (read-only) slice")
	}
}

func TestResFileHeadersCanStillBeChanged(t *testing.T) {
	mem := objstore.NewMemory(0)
	putObject(t, mem, "f", "image/png", "x")
	L, _ := newStorageState(t, mem, 0)
	r := fileResponse(t, L, `res.header(res.file(storage.get("f")), "Cache-Control", "public, max-age=60")`)
	if got := r.Header.Get("Cache-Control"); got != "public, max-age=60" {
		t.Errorf("Cache-Control = %q", got)
	}
	if !r.Conditional {
		t.Error("res.header must keep the response conditional")
	}
}
