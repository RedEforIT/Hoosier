package luaapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"unicode/utf8"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/objstore"
)

const (
	objectTypeName = "hoosier.object"

	// DefaultMaxObjectBytes is the largest object that goes through the server
	// when a grant does not say otherwise (8 MiB). Bigger files are meant for
	// presigned direct transfers.
	DefaultMaxObjectBytes = 8 << 20

	maxFilenameBytes = 255
)

// StorageGrant is what an application with a storage grant receives: a store
// already confined to the application's own prefix (and, in production, behind
// the shared RAM cache), and the largest object it may move through the server.
// Applications without a grant have no storage global at all.
type StorageGrant struct {
	Store          objstore.Store
	MaxObjectBytes int64 // 0 means DefaultMaxObjectBytes
}

// What a script sees in a storage error. The backend's own text can name the
// endpoint, the bucket or a key, so it goes to the log only.
var storageErrorMessages = map[objstore.Kind]string{
	objstore.KindNotFound:    "object not found",
	objstore.KindTooLarge:    "object is too large",
	objstore.KindTimeout:     "storage timeout",
	objstore.KindCanceled:    "storage request canceled",
	objstore.KindDenied:      "storage access denied",
	objstore.KindUnavailable: "storage unavailable",
	objstore.KindInvalid:     "invalid key, prefix or content type",
	objstore.KindError:       "storage error",
}

// Types a browser cannot run as a page or script. Anything else is always sent
// as an attachment by res.file, whatever the script asks for.
var inlineSafeTypes = setOf(
	"image/png", "image/jpeg", "image/gif", "image/webp",
	"text/plain", "application/pdf",
)

type storageOp int

const (
	sPut storageOp = iota
	sGet
	sHead
	sDelete
	sCopy
	sList
)

var storageOps = []struct {
	name string
	op   storageOp
}{
	{"put", sPut}, {"get", sGet}, {"head", sHead},
	{"delete", sDelete}, {"copy", sCopy}, {"list", sList},
}

type storageModule struct {
	reg     *Registry
	store   objstore.Store
	max     int64
	log     *slog.Logger
	futures *futureSet
	errMeta *lua.LTable
	textFn  *lua.LFunction
}

// installStorage adds the storage module and res.file. It is only called for
// applications that hold a storage grant.
//
//	storage.put(key, data [, {content_type = "text/csv"}]) -> {size, content_type, etag, modified}
//	storage.get(key)       -> object, or nil when there is none
//	storage.head(key)      -> {size, content_type, etag, modified}, or nil
//	storage.delete(key)    -> nothing (a missing key is not an error)
//	storage.copy(from, to) -> {size, content_type, etag, modified}
//	storage.list(prefix [, {limit = 100, after = key}]) -> {keys = {...}, next = key or nil}
//	res.file(object [, {filename = "report.pdf", inline = true}]) -> response
//
// Every call has an _async form (storage.get_async, ...) that returns a future;
// see future.go. An object has size, content_type, etag and modified (epoch
// seconds, like the time module) and obj:text() for the bytes as a string.
//
// A failure raises {kind, message}; see storageErrorMessages.
func installStorage(L *lua.LState, reg *Registry, g *StorageGrant, lg *slog.Logger, fs *futureSet) {
	if lg == nil {
		lg = slog.Default()
	}
	max := g.MaxObjectBytes
	if max <= 0 {
		max = DefaultMaxObjectBytes
	}
	m := &storageModule{reg: reg, store: g.Store, max: max, log: lg, futures: fs}

	m.errMeta = L.NewTable()
	m.errMeta.RawSetString("__tostring", L.NewFunction(func(L *lua.LState) int {
		kind, msg := string(objstore.KindError), storageErrorMessages[objstore.KindError]
		if t, ok := L.Get(1).(*lua.LTable); ok {
			if s, ok := t.RawGetString("kind").(lua.LString); ok {
				kind = string(s)
			}
			if s, ok := t.RawGetString("message").(lua.LString); ok {
				msg = string(s)
			}
		}
		L.Push(lua.LString("storage error (" + kind + "): " + msg))
		return 1
	}))

	m.textFn = L.NewFunction(func(L *lua.LState) int {
		L.Push(lua.LString(string(checkObject(L, 1).Data)))
		return 1
	})
	meta := L.NewTypeMetatable(objectTypeName)
	meta.RawSetString("__metatable", lua.LString("locked"))
	meta.RawSetString("__tostring", L.NewFunction(func(L *lua.LState) int {
		L.Push(lua.LString("storage object"))
		return 1
	}))
	meta.RawSetString("__index", L.NewFunction(m.objectIndex))

	mod := L.NewTable()
	for _, o := range storageOps {
		name, op := o.name, o.op
		mod.RawSetString(name, L.NewFunction(func(L *lua.LState) int {
			c := m.prepare(L, "storage."+name, op)
			out, err := c.run(L.Context())
			return m.finish(L, c, out, err)
		}))
		asyncName := "storage." + name + "_async"
		mod.RawSetString(name+"_async", L.NewFunction(func(L *lua.LState) int {
			c := m.prepare(L, asyncName, op)
			L.Push(m.futures.start(L, asyncName, c.run, func(L *lua.LState, out any, err error) int {
				return m.finish(L, c, out, err)
			}))
			return 1
		}))
	}
	L.SetGlobal("storage", mod)

	// res.file only exists where objects can: it needs one.
	if res, ok := L.GetGlobal("res").(*lua.LTable); ok {
		res.RawSetString("file", L.NewFunction(m.resFile))
	}
}

func checkObject(L *lua.LState, n int) *objstore.Object {
	ud := L.CheckUserData(n)
	o, ok := ud.Value.(*objstore.Object)
	if !ok {
		L.ArgError(n, "storage object expected")
	}
	return o
}

func (m *storageModule) objectIndex(L *lua.LState) int {
	o := checkObject(L, 1)
	key, _ := L.Get(2).(lua.LString)
	switch string(key) {
	case "size":
		L.Push(lua.LNumber(len(o.Data)))
	case "content_type":
		L.Push(lua.LString(o.ContentType))
	case "etag":
		L.Push(lua.LString(o.ETag))
	case "modified":
		L.Push(timeNumber(o.Modified.Unix(), o.Modified.Nanosecond()))
	case "text":
		L.Push(m.textFn)
	default:
		L.Push(lua.LNil)
	}
	return 1
}

func timeNumber(sec int64, nsec int) lua.LNumber {
	return lua.LNumber(float64(sec) + float64(nsec)/1e9)
}

func (m *storageModule) requireRequest(L *lua.LState, name string) {
	if !m.reg.sealed {
		L.RaiseError("%s: can only be called while handling a request", name)
	}
	if L.Context() == nil {
		L.RaiseError("%s: no request in progress", name)
	}
}

// storageCall is a call that has been checked and converted. Preparing it needs
// the Lua state; running it does not, so it can run on another goroutine.
type storageCall struct {
	name  string
	op    storageOp
	key   string // also the source of a copy and the prefix of a list
	key2  string // destination of a copy
	data  []byte
	put   objstore.PutOptions
	list  objstore.ListOptions
	store objstore.Store
	max   int64
}

// run performs the call. It never touches Lua values. A get or head of a
// missing object returns (nil, nil), which finish turns into nil.
func (c *storageCall) run(ctx context.Context) (any, error) {
	switch c.op {
	case sPut:
		info, err := c.store.Put(ctx, c.key, c.data, c.put)
		if err != nil {
			return nil, err
		}
		return info, nil
	case sGet:
		obj, err := c.store.Get(ctx, c.key)
		if errors.Is(err, objstore.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if int64(len(obj.Data)) > c.max {
			return nil, &objstore.Error{Kind: objstore.KindTooLarge}
		}
		return obj, nil
	case sHead:
		info, err := c.store.Head(ctx, c.key)
		if errors.Is(err, objstore.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return info, nil
	case sDelete:
		return nil, c.store.Delete(ctx, c.key)
	case sCopy:
		info, err := c.store.Copy(ctx, c.key, c.key2)
		if err != nil {
			return nil, err
		}
		return info, nil
	default: // sList
		res, err := c.store.List(ctx, c.key, c.list)
		if err != nil {
			return nil, err
		}
		return res, nil
	}
}

// prepare checks the arguments and converts them. Bad arguments and keys raise
// here, at the call, even for the async forms.
func (m *storageModule) prepare(L *lua.LState, name string, op storageOp) *storageCall {
	m.requireRequest(L, name)
	c := &storageCall{name: name, op: op, store: m.store, max: m.max}
	switch op {
	case sPut:
		c.key = m.checkKey(L, name, 1)
		// The data is a string, or an upload from req.files, whose bytes are
		// used as they are (no copy through a Lua string).
		switch v := L.Get(2).(type) {
		case lua.LString:
			if int64(len(v)) > m.max {
				m.raise(L, name, objstore.KindTooLarge)
			}
			c.data = []byte(string(v))
		case *lua.LUserData:
			u, ok := v.Value.(*Upload)
			if !ok {
				L.ArgError(2, "data must be a string or an upload")
			}
			if int64(len(u.Data)) > m.max {
				m.raise(L, name, objstore.KindTooLarge)
			}
			c.data = u.Data
		default:
			L.ArgError(2, "data must be a string or an upload")
		}
		if t := optTable(L, 3, "content_type"); t != nil {
			if ct := t.RawGetString("content_type"); ct != lua.LNil {
				s, ok := ct.(lua.LString)
				if !ok || s == "" {
					L.ArgError(3, "content_type must be a non-empty string")
				}
				c.put.ContentType = string(s)
			}
		}
	case sGet, sHead, sDelete:
		c.key = m.checkKey(L, name, 1)
	case sCopy:
		c.key = m.checkKey(L, name, 1)
		c.key2 = m.checkKey(L, name, 2)
	case sList:
		c.key = L.CheckString(1)
		if err := objstore.ValidPrefix(c.key); err != nil {
			m.raise(L, name, objstore.KindInvalid)
		}
		if t := optTable(L, 2, "limit", "after"); t != nil {
			if v := t.RawGetString("limit"); v != lua.LNil {
				n, ok := v.(lua.LNumber)
				f := float64(n)
				if !ok || f < 1 || f > objstore.MaxListLimit || f != math.Trunc(f) {
					L.ArgError(2, fmt.Sprintf("limit must be a whole number from 1 to %d", objstore.MaxListLimit))
				}
				c.list.Limit = int(f)
			}
			if v := t.RawGetString("after"); v != lua.LNil {
				s, ok := v.(lua.LString)
				if !ok {
					L.ArgError(2, "after must be a string")
				}
				if err := objstore.ValidKey(string(s)); err != nil {
					m.raise(L, name, objstore.KindInvalid)
				}
				c.list.After = string(s)
			}
		}
	}
	return c
}

func (m *storageModule) checkKey(L *lua.LState, name string, n int) string {
	k := L.CheckString(n)
	if err := objstore.ValidKey(k); err != nil {
		m.raise(L, name, objstore.KindInvalid)
	}
	return k
}

// optTable reads an optional options table at index n and rejects any key that
// is not in allowed, so a misspelled option can never be silently ignored.
func optTable(L *lua.LState, n int, allowed ...string) *lua.LTable {
	v := L.Get(n)
	if v == lua.LNil {
		return nil
	}
	t, ok := v.(*lua.LTable)
	if !ok {
		L.ArgError(n, "options must be a table")
	}
	t.ForEach(func(k, _ lua.LValue) {
		s, isStr := k.(lua.LString)
		known := false
		for _, a := range allowed {
			if isStr && string(s) == a {
				known = true
			}
		}
		if !known {
			L.ArgError(n, fmt.Sprintf("unknown option %s", lua.LVAsString(k)))
		}
	})
	return t
}

// finish turns the outcome of run into Lua values or raises the sanitized
// error. It runs on the state's own goroutine.
func (m *storageModule) finish(L *lua.LState, c *storageCall, out any, err error) int {
	if err != nil {
		m.fail(L, c.name, err)
	}
	switch c.op {
	case sPut, sCopy:
		L.Push(infoTable(L, out.(objstore.Info)))
		return 1
	case sGet:
		obj, _ := out.(*objstore.Object)
		if obj == nil {
			L.Push(lua.LNil)
			return 1
		}
		ud := L.NewUserData()
		ud.Value = obj
		L.SetMetatable(ud, L.GetTypeMetatable(objectTypeName))
		L.Push(ud)
		return 1
	case sHead:
		info, ok := out.(objstore.Info)
		if !ok {
			L.Push(lua.LNil)
			return 1
		}
		L.Push(infoTable(L, info))
		return 1
	case sDelete:
		return 0
	default:
		res, _ := out.(objstore.ListResult)
		keys := L.CreateTable(len(res.Keys), 0)
		for _, k := range res.Keys {
			keys.Append(lua.LString(k))
		}
		t := L.CreateTable(0, 2)
		t.RawSetString("keys", keys)
		if res.Next != "" {
			t.RawSetString("next", lua.LString(res.Next))
		}
		L.Push(t)
		return 1
	}
}

func infoTable(L *lua.LState, i objstore.Info) *lua.LTable {
	t := L.CreateTable(0, 4)
	t.RawSetString("size", lua.LNumber(i.Size))
	t.RawSetString("content_type", lua.LString(i.ContentType))
	t.RawSetString("etag", lua.LString(i.ETag))
	t.RawSetString("modified", timeNumber(i.Modified.Unix(), i.Modified.Nanosecond()))
	return t
}

// fail logs the backend's error and raises a sanitized error table.
func (m *storageModule) fail(L *lua.LState, name string, err error) {
	kind := objstore.KindOf(err)
	cause := err.Error()
	var oe *objstore.Error
	if errors.As(err, &oe) && oe.Err != nil {
		cause = oe.Err.Error()
	}
	level := slog.LevelWarn
	if kind == objstore.KindNotFound || kind == objstore.KindCanceled {
		level = slog.LevelDebug
	}
	m.log.Log(context.Background(), level, "storage error", "op", name, "kind", string(kind), "error", cause)
	m.raise(L, name, kind)
}

// raise raises {kind, message} without logging a cause.
func (m *storageModule) raise(L *lua.LState, name string, kind objstore.Kind) {
	msg, ok := storageErrorMessages[kind]
	if !ok {
		kind, msg = objstore.KindError, storageErrorMessages[objstore.KindError]
	}
	t := L.CreateTable(0, 2)
	t.RawSetString("kind", lua.LString(string(kind)))
	t.RawSetString("message", lua.LString(msg))
	L.SetMetatable(t, m.errMeta)
	L.Error(t, 0)
}

// resFile implements res.file(object [, {filename, inline}]).
//
// The response body is the object's own bytes, shared read-only with the cache,
// so serving a cached file copies nothing. A stored file is untrusted, so:
//
//   - only the types in inlineSafeTypes may be shown inline; everything else is
//     an attachment, whatever the script asks for;
//   - Content-Security-Policy: sandbox stops any document that does get
//     rendered from running script as this origin (nosniff is global);
//   - Cache-Control defaults to private (res.header can replace it).
//
// The ETag is used to answer If-None-Match with 304 (Response.Conditional).
func (m *storageModule) resFile(L *lua.LState) int {
	obj := checkObject(L, 1)
	t := optTable(L, 2, "filename", "inline")

	filename := ""
	wantInline := true
	if t != nil {
		if v := t.RawGetString("filename"); v != lua.LNil {
			s, ok := v.(lua.LString)
			if !ok || !validFilename(string(s)) {
				L.ArgError(2, "filename must be 1 to 255 bytes of text without control characters, '/' or '\\'")
			}
			filename = string(s)
		}
		if v := t.RawGetString("inline"); v != lua.LNil {
			b, ok := v.(lua.LBool)
			if !ok {
				L.ArgError(2, "inline must be true or false")
			}
			wantInline = bool(b)
		}
	}

	ct := obj.ContentType
	if ct == "" || !validHeaderValue(ct) {
		ct = "application/octet-stream"
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	inline := wantInline && err == nil && inlineSafeTypes[mediaType]
	disposition := "attachment"
	if inline {
		disposition = "inline"
	}
	if filename != "" {
		d := mime.FormatMediaType(disposition, map[string]string{"filename": filename})
		if d == "" {
			L.ArgError(2, "filename cannot be used in a header")
		}
		disposition = d
	}

	ud := newResponseUD(L, http.StatusOK, ct, obj.Data)
	r := ud.Value.(*Response)
	r.Conditional = true
	r.Header.Set("Content-Disposition", disposition)
	r.Header.Set("Content-Security-Policy", "sandbox")
	r.Header.Set("Cache-Control", "private")
	if obj.ETag != "" && validHeaderValue(obj.ETag) {
		r.Header.Set("ETag", obj.ETag)
	}
	if !obj.Modified.IsZero() {
		r.Header.Set("Last-Modified", obj.Modified.UTC().Format(http.TimeFormat))
	}
	L.Push(ud)
	return 1
}

func validFilename(s string) bool {
	if s == "" || len(s) > maxFilenameBytes || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}
