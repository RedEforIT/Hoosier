package luaapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sync"
	"time"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/session"
)

const (
	sessionIDLen           = 43 // 32 random bytes, base64url without padding
	maxSessionDepth        = 8  // table nesting, the root table included
	sessionEnvelopeVersion = 1
	defaultSessionIdle     = 2 * time.Hour
	defaultSessionAbsolute = 7 * 24 * time.Hour
)

var emptySessionJSON = []byte("{}")

var (
	defaultSessionStoreOnce sync.Once
	defaultSessionMemory    *session.Memory
)

// defaultSessionStore is the process-wide store used when Deps.Sessions is nil
// (tests and embedders; cmd/hoosier passes its own, sized by a flag). Keys
// are namespaced by application name, so sharing it is safe.
func defaultSessionStore() session.Store {
	defaultSessionStoreOnce.Do(func() {
		defaultSessionMemory = session.NewMemory(session.MemoryOptions{})
	})
	return defaultSessionMemory
}

// sessionConfig holds the options of session.middleware.
type sessionConfig struct {
	idle     time.Duration // lifetime since the last request
	absolute time.Duration // lifetime since the session was created
	csrf     bool          // require the CSRF token on unsafe methods (default true)
}

// parseSessionOptions reads the optional options table at idx. Unknown keys are
// errors, as for cookies: a misspelled security option must not be ignored.
func parseSessionOptions(L *lua.LState, idx int) sessionConfig {
	cfg := sessionConfig{idle: defaultSessionIdle, absolute: defaultSessionAbsolute, csrf: true}
	if L.Get(idx) == lua.LNil {
		return cfg
	}
	tbl := L.CheckTable(idx)
	seconds := func(key string, v lua.LValue) time.Duration {
		n, ok := v.(lua.LNumber)
		f := float64(n)
		if !ok || f != math.Trunc(f) || f < 1 || f > maxCookieMaxAge {
			L.ArgError(idx, fmt.Sprintf("%s must be a whole number of seconds between 1 and %d", key, maxCookieMaxAge))
		}
		return time.Duration(f) * time.Second
	}
	tbl.ForEach(func(k, v lua.LValue) {
		key, ok := k.(lua.LString)
		if !ok {
			L.ArgError(idx, "option names must be strings")
		}
		switch string(key) {
		case "idle":
			cfg.idle = seconds("idle", v)
		case "absolute":
			cfg.absolute = seconds("absolute", v)
		case "csrf":
			b, ok := v.(lua.LBool)
			if !ok {
				L.ArgError(idx, "csrf must be true or false")
			}
			cfg.csrf = bool(b)
		default:
			L.ArgError(idx, fmt.Sprintf("unknown option %q", string(key)))
		}
	})
	if cfg.idle > cfg.absolute {
		L.ArgError(idx, "idle must not exceed absolute")
	}
	return cfg
}

// sessionReq is what the middleware knows about the request it is serving. It
// lives in Go; Lua only sees req.session.
type sessionReq struct {
	id        string    // id of the loaded session
	exists    bool      // a live session was loaded
	created   time.Time // when that session was created
	csrf      string    // reserved slot, kept across saves (used by the CSRF layer)
	before    []byte    // canonical JSON of the session data as loaded
	hadCookie bool      // the request carried a session cookie (valid or not)
	renew     bool
	destroy   bool

	csrfChanged bool // a CSRF token was issued in this request, so the session must be saved
	tokenShown  bool // csrf.token or html.csrf_field ran: the response carries a token
}

type sessionModule struct {
	store  session.Store
	app    string
	policy cookiePolicy
	now    func() time.Time
	log    *slog.Logger
	// active maps a request table to its state while session.middleware is
	// running for it. A Lua state serves one request at a time, so no lock.
	active map[*lua.LTable]*sessionReq
}

// installSession adds the session module:
//
//	session.middleware([opts]) -> function  for app.use; opts: idle, absolute (seconds)
//	session.renew(req)         new id on save, same data (call at login)
//	session.destroy(req)       delete the session and expire the cookie
//
// With the middleware in place, req.session is a plain table. A visitor who
// never writes to it costs nothing: no cookie, no store entry. Everything else
// (the id, the cookie, the store) stays in Go.
func installSession(L *lua.LState, reg *Registry, d Deps, cp cookiePolicy) {
	sm := &sessionModule{
		store:  d.Sessions,
		app:    d.AppName,
		policy: cp,
		now:    d.Clock,
		log:    d.Logger,
		active: make(map[*lua.LTable]*sessionReq),
	}
	if sm.store == nil {
		sm.store = defaultSessionStore()
	}
	if sm.now == nil {
		sm.now = time.Now
	}

	registered := false
	mod := L.NewTable()
	mod.RawSetString("middleware", L.NewFunction(func(L *lua.LState) int {
		if reg.sealed {
			L.RaiseError("session.middleware: can only be called while the application is loading")
		}
		if registered {
			L.RaiseError("session.middleware: already registered")
		}
		if sm.app == "" {
			L.RaiseError("session.middleware: the application has no name, so its sessions cannot be kept apart")
		}
		cfg := parseSessionOptions(L, 1)
		registered = true
		L.Push(L.NewFunction(func(L *lua.LState) int { return sm.handle(L, cfg) }))
		return 1
	}))
	mod.RawSetString("renew", L.NewFunction(func(L *lua.LState) int {
		st := sm.lookup(L, "session.renew")
		st.renew = true
		// A new id is a new privilege level: the CSRF token does not carry over.
		// The next csrf.token call makes a fresh one.
		st.csrf = ""
		return 0
	}))
	mod.RawSetString("destroy", L.NewFunction(func(L *lua.LState) int {
		sm.lookup(L, "session.destroy").destroy = true
		return 0
	}))
	L.SetGlobal("session", mod)
	installCSRF(L, sm)
}

// lookup finds the state of the request table in argument 1. fn is the
// qualified name of the calling function, for the error message.
func (sm *sessionModule) lookup(L *lua.LState, fn string) *sessionReq {
	t := L.CheckTable(1)
	st := sm.active[t]
	if st == nil {
		L.RaiseError("%s: session.middleware is not active for this request", fn)
	}
	return st
}

func (sm *sessionModule) cookieName() string {
	switch {
	case sm.policy.insecure:
		return "sid"
	case sm.policy.path == "/":
		return "__Host-sid"
	default:
		return "__Secure-sid"
	}
}

func (sm *sessionModule) setCookie(id string) *http.Cookie {
	return &http.Cookie{
		Name:     sm.cookieName(),
		Value:    id,
		Path:     sm.policy.path,
		Secure:   !sm.policy.insecure,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
}

func (sm *sessionModule) clearCookie() *http.Cookie {
	return &http.Cookie{
		Name:     sm.cookieName(),
		Path:     sm.policy.path,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		Secure:   !sm.policy.insecure,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
}

// fail logs the store's error and raises a generic one: the visitor never
// sees what the store said.
func (sm *sessionModule) fail(L *lua.LState, op string, err error) {
	if sm.log != nil {
		sm.log.Error("session store failure", "op", op, "error", err.Error())
	}
	L.RaiseError("session: store failure")
}

func validSessionID(s string) bool {
	if len(s) != sessionIDLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func newSessionID() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// goDepth is the nesting depth of a decoded JSON value: 0 for a scalar, 1 for
// a flat table.
func goDepth(v any) int {
	deepest := 0
	switch x := v.(type) {
	case map[string]any:
		for _, e := range x {
			deepest = max(deepest, goDepth(e))
		}
	case []any:
		for _, e := range x {
			deepest = max(deepest, goDepth(e))
		}
	default:
		return 0
	}
	return deepest + 1
}

// encodeSessionData turns req.session into canonical JSON (keys sorted, so the
// same data always gives the same bytes). The root must be an object, nesting is
// limited, and anything JSON cannot hold (functions, userdata, NaN) is an error.
func encodeSessionData(t *lua.LTable) ([]byte, error) {
	g, err := luaToGo(t, 0)
	if err != nil {
		return nil, err
	}
	if _, ok := g.(map[string]any); !ok {
		return nil, errors.New("session data must be a table with string keys, not a list")
	}
	if goDepth(g) > maxSessionDepth {
		return nil, fmt.Errorf("session data is nested deeper than %d levels", maxSessionDepth)
	}
	return json.Marshal(g)
}

// The stored bytes are an envelope around the application's data, so that the
// CSRF layer can keep a token next to it that the application cannot see or
// overwrite.
type sessionEnvelope struct {
	V int             `json:"v"`
	D json.RawMessage `json:"d"`
	C string          `json:"c,omitempty"`
}

func encodeEnvelope(data []byte, csrf string) ([]byte, error) {
	b, err := json.Marshal(sessionEnvelope{V: sessionEnvelopeVersion, D: data, C: csrf})
	if err != nil {
		return nil, err
	}
	if len(b) > session.MaxData {
		return nil, fmt.Errorf("session data is larger than %d bytes", session.MaxData)
	}
	return b, nil
}

func decodeEnvelope(b []byte) (data map[string]any, csrf string, ok bool) {
	var env sessionEnvelope
	if err := json.Unmarshal(b, &env); err != nil || env.V != sessionEnvelopeVersion || len(env.D) == 0 {
		return nil, "", false
	}
	var d any
	if err := json.Unmarshal(env.D, &d); err != nil {
		return nil, "", false
	}
	m, isObj := d.(map[string]any)
	return m, env.C, isObj
}

// load looks the session for id up. It returns nil when there is no live
// session: a malformed id (the store is not even asked), an unknown, expired or
// evicted one, or a record that cannot be read (which is removed).
func (sm *sessionModule) load(L *lua.LState, ctx context.Context, cfg sessionConfig, id string, now time.Time) (*sessionReq, *lua.LTable) {
	if !validSessionID(id) {
		return nil, nil
	}
	rec, err := sm.store.Get(ctx, sm.app, id)
	if errors.Is(err, session.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		sm.fail(L, "get", err)
	}
	var (
		tbl    *lua.LTable
		before []byte
		csrf   string
	)
	data, csrf, ok := decodeEnvelope(rec.Data)
	// The absolute limit is applied again here in case the operator shortened it
	// since the session was saved.
	if ok && now.Before(rec.Created.Add(cfg.absolute)) {
		tbl, _ = goToLua(L, data).(*lua.LTable)
		if tbl != nil {
			before, err = encodeSessionData(tbl)
			ok = err == nil
		} else {
			ok = false
		}
	} else {
		ok = false
	}
	if !ok {
		if err := sm.store.Delete(ctx, sm.app, id); err != nil {
			sm.fail(L, "delete", err)
		}
		return nil, nil
	}
	return &sessionReq{id: id, exists: true, created: rec.Created, csrf: csrf, before: before}, tbl
}

// handle is the middleware body: fn(req, next).
func (sm *sessionModule) handle(L *lua.LState, cfg sessionConfig) int {
	req := L.CheckTable(1)
	next := L.CheckFunction(2)
	ctx := L.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	now := sm.now()
	name := sm.cookieName()

	// 1. Load.
	var (
		st        *sessionReq
		tbl       *lua.LTable
		hadCookie bool
	)
	if cookies, ok := req.RawGetString("cookies").(*lua.LTable); ok {
		if v, ok := cookies.RawGetString(name).(lua.LString); ok {
			hadCookie = true
			st, tbl = sm.load(L, ctx, cfg, string(v), now)
		}
	}
	if st == nil {
		st, tbl = &sessionReq{before: emptySessionJSON}, L.NewTable()
	}
	st.hadCookie = hadCookie
	req.RawSetString("session", tbl)
	sm.active[req] = st
	defer delete(sm.active, req)

	// 1b. CSRF token. Only a request that carries a live session can be forged
	// against, so anonymous requests skip this (the server's Origin check still
	// applies to them). The handler never runs on a failure.
	if cfg.csrf && st.exists && unsafeMethod(luaString(req, "method")) {
		if why := csrfProblem(req, st); why != "" {
			if sm.log != nil {
				// (the application's logger already carries its name)
				sm.log.Warn("csrf check failed", "reason", why,
					"method", luaString(req, "method"), "path", luaString(req, "path"))
			}
			L.Push(newResponseUD(L, http.StatusForbidden, textContentType, []byte("Forbidden: missing or invalid CSRF token\n")))
			return 1
		}
	}

	// 2. The rest of the chain. If it raises, nothing below runs: nothing is saved.
	L.Push(next)
	L.Push(req)
	L.Call(1, 1)
	ret := L.Get(-1)
	L.Pop(1)
	ud, _ := ret.(*lua.LUserData)
	var resp *Response
	if ud != nil {
		resp, _ = ud.Value.(*Response)
	}
	if resp == nil {
		L.RaiseError("session.middleware: the rest of the chain returned no response")
	}

	// 3. Save.
	cur, ok := req.RawGetString("session").(*lua.LTable)
	if !ok {
		L.RaiseError("session: req.session must be a table")
	}
	after, err := encodeSessionData(cur)
	if err != nil {
		L.RaiseError("session: %v", err)
	}
	empty := bytes.Equal(after, emptySessionJSON)

	expires := func(created time.Time) time.Time {
		e := now.Add(cfg.idle)
		if abs := created.Add(cfg.absolute); abs.Before(e) {
			e = abs
		}
		return e
	}
	put := func(id string, created time.Time) {
		env, err := encodeEnvelope(after, st.csrf)
		if err != nil {
			L.RaiseError("session: %v", err)
		}
		rec := session.Record{Data: env, Created: created, Expires: expires(created)}
		if err := sm.store.Put(ctx, sm.app, id, rec); err != nil {
			sm.fail(L, "put", err)
		}
	}
	del := func(id string) {
		if err := sm.store.Delete(ctx, sm.app, id); err != nil {
			sm.fail(L, "delete", err)
		}
	}
	freshID := func() string {
		id, err := newSessionID()
		if err != nil {
			sm.fail(L, "id", err)
		}
		return id
	}
	cookieDone := false
	issue := func(id string) {
		putCookie(L, resp, sm.setCookie(id))
		cookieDone = true
	}
	dropCookie := func() {
		putCookie(L, resp, sm.clearCookie())
		cookieDone = true
	}

	switch {
	case st.destroy:
		// Whatever was written in this request is discarded with the session.
		if st.exists {
			del(st.id)
		}
		if st.hadCookie {
			dropCookie()
		}
	case st.renew && (st.exists || !empty):
		id := freshID()
		created := now
		if st.exists {
			created = st.created
		}
		put(id, created)
		if st.exists {
			del(st.id)
		}
		issue(id)
	case !bytes.Equal(after, st.before) || st.csrfChanged:
		if st.exists {
			put(st.id, st.created)
		} else {
			id := freshID()
			put(id, now)
			issue(id)
		}
	case st.exists:
		// Unchanged: only the idle timeout moves. The session may have been
		// evicted since it was loaded; that is not an error.
		if err := sm.store.Touch(ctx, sm.app, st.id, expires(st.created)); err != nil && !errors.Is(err, session.ErrNotFound) {
			sm.fail(L, "touch", err)
		}
	}
	// A cookie the request carried for a session that is gone (malformed,
	// unknown, expired) is cleared once, unless this response replaced it.
	if st.hadCookie && !st.exists && !cookieDone {
		dropCookie()
	}
	// A page that carries a CSRF token must not sit in a shared cache either.
	if (cookieDone || st.tokenShown) && resp.Header.Get("Cache-Control") == "" {
		resp.Header.Set("Cache-Control", "private")
	}

	L.Push(ud)
	return 1
}
