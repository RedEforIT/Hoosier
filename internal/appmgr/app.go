// Package appmgr loads a Lua application and serves HTTP requests with it.
//
// Concurrency model: a Lua state must never be used by two goroutines at
// once, so each App keeps a bounded pool of independent states. Every state
// runs the same app.lua and therefore registers the same routes. Go owns the
// route table; a matched route is the index of a handler, which is called in
// whichever pooled state the request checks out. Consequence: Lua globals and
// module-level variables are per-state and must not be used for shared data.
//
// Reloading: everything that comes from loading the application (route table,
// document root, state pool) lives in a generation. Reload builds a complete
// new generation and swaps it in atomically; a failed build changes nothing.
// A request pins the generation it started on, so the old generation drains
// by reference count and its states are closed when the last request leaves.
// See reload.go.
//
// Failure handling: a state that hit a deadline or panicked is discarded;
// states are also recycled after MaxUsesPerState requests to bound leaks.
// Visitors only ever see a generic error with a request ID; details are logged.
package appmgr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/cpupool"
	idb "git.initstack.org/initstack/Hoosier/internal/db"
	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/luavm"
	"git.initstack.org/initstack/Hoosier/internal/router"
	"git.initstack.org/initstack/Hoosier/internal/safepath"
	"git.initstack.org/initstack/Hoosier/internal/session"
)

const entryFile = "app.lua"

var errPanic = errors.New("panic in handler")

// Config configures an App. Zero values get safe defaults.
type Config struct {
	Name            string
	Dir             string
	Entry           string        // Lua entry point, relative to Dir (default "app.lua")
	DocRoot         string        // document root, relative to Dir (default "public"; optional directory)
	Index           []string      // index files tried for a directory (default index.lua, index.html)
	PoolSize        int           // max concurrent Lua states (default GOMAXPROCS)
	RequestTimeout  time.Duration // per request, including waiting for a state (default 10s)
	LoadTimeout     time.Duration // running app.lua (default 5s)
	MaxBodyBytes    int64         // request body limit (default 1 MiB)
	MaxUsesPerState int           // recycle a state after this many requests (default 5000)
	Logger          *slog.Logger
	Apps            luaapi.AppCaller      // nil: the application gets no apps module (no cross-application calls)
	DB              idb.Database          // nil: the application gets no db module (no database grant)
	Storage         *luaapi.StorageGrant  // nil: the application gets no storage module and no res.file (no storage grant)
	CPU             *cpupool.Pool         // limits concurrent password hashes; nil: the shared default pool
	Password        luaapi.PasswordParams // costs of new password hashes; zero: luaapi.DefaultPasswordParams
	MountPrefix     string                // where the application is mounted; the Path of its cookies (default: the root)
	InsecureCookies bool                  // development only: cookies without Secure
	Sessions        session.Store         // where session data lives (shared by all applications; keys include Name); nil: a process-wide default in-memory store
	UploadBudget    *Budget               // memory request bodies may hold at once (shared by all applications); nil: a process-wide default of 64 MiB
}

type worker struct {
	L    *lua.LState
	reg  *luaapi.Registry
	uses int
	gen  *generation // the generation this state belongs to
}

// generation is everything one load of the application produced.
type generation struct {
	id          int
	doc         docroot
	rt          *router.Router
	sig         []string
	maxBody     []int64 // per route (same index as the router's), 0 = the application's default
	routes      int
	middleware  int
	hasNotFound bool // which optional handlers the app registered
	hasOnError  bool // (identical in every state)
	idle        chan *worker
	slots       chan struct{} // limits live states (idle + checked out)

	refs    int         // requests using this generation; guarded by App.mu
	retired atomic.Bool // replaced by a newer generation
	closed  atomic.Bool
}

// close closes the idle states. Called once no request uses the generation.
func (g *generation) close() {
	if !g.closed.CompareAndSwap(false, true) {
		return
	}
	for {
		select {
		case w := <-g.idle:
			w.L.Close()
		default:
			return
		}
	}
}

// App is a loaded application. It is safe for concurrent use.
type App struct {
	cfg    Config
	log    *slog.Logger
	root   string
	budget *Budget

	reloadMu sync.Mutex // serializes Reload; guards nextID

	mu     sync.Mutex // guards cur, closed and every generation's refs
	cur    *generation
	nextID int
	closed bool
}

// New loads the application in cfg.Dir and prepares its first Lua state.
func New(cfg Config) (*App, error) {
	if cfg.Entry == "" {
		cfg.Entry = entryFile
	}
	if cfg.DocRoot == "" {
		cfg.DocRoot = "public"
	}
	if len(cfg.Index) == 0 {
		cfg.Index = []string{"index.lua", "index.html"}
	}
	if cfg.PoolSize < 1 {
		cfg.PoolSize = runtime.GOMAXPROCS(0)
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 10 * time.Second
	}
	if cfg.LoadTimeout <= 0 {
		cfg.LoadTimeout = 5 * time.Second
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 1 << 20
	}
	if cfg.MaxUsesPerState <= 0 {
		cfg.MaxUsesPerState = 5000
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	root, err := safepath.ResolveRoot(cfg.Dir)
	if err != nil {
		return nil, fmt.Errorf("application directory: %w", err)
	}
	a := &App{
		cfg:    cfg,
		log:    cfg.Logger.With("app", cfg.Name),
		root:   root,
		budget: cfg.UploadBudget,
	}
	if a.budget == nil {
		a.budget = defaultBudget
	}
	g, err := a.newGeneration(1)
	if err != nil {
		return nil, err
	}
	a.cur = g
	a.nextID = 2
	a.log.Info("application loaded", "dir", root, "docroot", g.doc.root, "routes", g.routes, "middleware", g.middleware, "pool_size", cfg.PoolSize)
	return a, nil
}

// Root returns the resolved application directory.
func (a *App) Root() string { return a.root }

// Name returns the application's name as configured (used in logs).
func (a *App) Name() string { return a.cfg.Name }

// Close releases idle Lua states and refuses further reloads. Call after the
// server has stopped.
func (a *App) Close() {
	a.mu.Lock()
	a.closed = true
	g := a.cur
	a.mu.Unlock()
	if g != nil {
		g.close()
	}
}

// newGeneration loads the application from disk into a new generation with
// one ready state. It does not touch a.cur.
func (a *App) newGeneration(id int) (*generation, error) {
	g := &generation{
		id:    id,
		doc:   newDocroot(a.root, a.cfg.DocRoot, a.cfg.Index),
		rt:    router.New(),
		idle:  make(chan *worker, a.cfg.PoolSize),
		slots: make(chan struct{}, a.cfg.PoolSize),
	}
	w, err := a.buildWorker(g)
	if err != nil {
		return nil, err
	}
	g.sig = w.reg.Signature()
	g.routes = len(w.reg.Routes)
	g.middleware = len(w.reg.Middleware)
	g.hasNotFound = w.reg.NotFound != nil
	g.hasOnError = w.reg.OnError != nil
	for i, h := range w.reg.Routes {
		if err := g.rt.Add(h.Method, h.Pattern, i); err != nil {
			w.L.Close()
			return nil, err
		}
		g.maxBody = append(g.maxBody, h.MaxBody)
	}
	g.slots <- struct{}{}
	g.idle <- w
	return g, nil
}

func (a *App) buildWorker(g *generation) (*worker, error) {
	L := luavm.New(a.root)
	reg := luaapi.Install(L, luaapi.Deps{Logger: a.log, Apps: a.cfg.Apps, DB: a.cfg.DB, Storage: a.cfg.Storage, CPU: a.cfg.CPU, Password: a.cfg.Password,
		MountPrefix: a.cfg.MountPrefix, InsecureCookies: a.cfg.InsecureCookies, AppName: a.cfg.Name, Sessions: a.cfg.Sessions})
	ctx, cancel := context.WithTimeout(context.Background(), a.cfg.LoadTimeout)
	defer cancel()
	L.SetContext(ctx)
	err := luavm.RunFile(L, a.root, a.cfg.Entry)
	L.RemoveContext()
	if err != nil {
		L.Close()
		return nil, fmt.Errorf("loading %s: %w", a.cfg.Entry, err)
	}
	reg.Seal()
	luavm.Freeze(L)
	return &worker{L: L, reg: reg, gen: g}, nil
}

// buildChecked creates an additional pooled state for g and checks that it
// registered the same routes as the first one (app.lua must be deterministic).
func (a *App) buildChecked(g *generation) (*worker, error) {
	w, err := a.buildWorker(g)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(w.reg.Signature(), g.sig) {
		w.L.Close()
		return nil, errors.New("app.lua registered different routes in a new state; route registration must be deterministic")
	}
	return w, nil
}

// acquire takes a state from the current generation. Requests use
// acquireFrom with the generation they pinned; this form is for tests.
func (a *App) acquire(ctx context.Context) (*worker, error) {
	return a.acquireFrom(a.current(), ctx)
}

// acquireFrom takes a state from g, building one when the pool has room.
//
// A retired generation does not build states while it still has live ones:
// a new state would read the new source from disk and mix versions inside one
// generation. It waits for a live state instead. Only a retired generation
// with no live state at all builds one, because otherwise its remaining
// requests could never be served.
func (a *App) acquireFrom(g *generation, ctx context.Context) (*worker, error) {
	select {
	case w := <-g.idle:
		return w, nil
	default:
	}
	if g.retired.Load() && len(g.slots) > 0 {
		select {
		case w := <-g.idle:
			return w, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	select {
	case w := <-g.idle:
		return w, nil
	case g.slots <- struct{}{}:
		w, err := a.buildChecked(g)
		if err != nil {
			<-g.slots
			return nil, err
		}
		return w, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *App) release(w *worker, broken bool) {
	g := w.gen
	w.uses++
	if broken || w.uses >= a.cfg.MaxUsesPerState {
		w.L.Close()
		<-g.slots
		return
	}
	g.idle <- w
}

// ServeHTTP implements http.Handler.
func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqID := w.Header().Get("X-Request-Id")

	g := a.enter()
	defer a.leave(g)

	m := g.rt.Match(r.Method, r.URL.Path)
	luaFile := "" // set when a Lua file in the document root answers this request
	switch {
	case m.MethodNotAllowed:
		w.Header().Set("Allow", strings.Join(m.Allow, ", "))
		plain(w, http.StatusMethodNotAllowed, "Method Not Allowed")
		return
	case !m.Found:
		// Explicit routes win; only then is the document root consulted.
		d := g.doc.lookup(r.URL.Path)
		switch d.kind {
		case docLua:
			luaFile = d.rel
		case docStatic:
			serveFile(w, r, d)
			return
		case docRedirect:
			redirectToDir(w, r)
			return
		default:
			if !a.serveAux(w, r, g, reqID, auxNotFound, http.StatusNotFound) {
				plain(w, http.StatusNotFound, "Not Found")
			}
			return
		}
	}

	var body []byte
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		// The route's own max_body replaces the application's limit for that
		// route only. The shared budget bounds what all bodies hold at once.
		limit := a.cfg.MaxBodyBytes
		if m.Found && m.Index < len(g.maxBody) && g.maxBody[m.Index] > 0 {
			limit = g.maxBody[m.Index]
		}
		b, res, ok := a.readBody(w, r, limit)
		defer res.release()
		if !ok {
			return
		}
		body = b
		if boundary, isMultipart := multipartBoundary(r); isMultipart {
			// Parts are parsed in memory by our own reader, never by net/http's
			// form parser (which would spill large parts to temporary files).
			mp, err := luaapi.ParseMultipart(boundary, body)
			if err != nil {
				plain(w, http.StatusBadRequest, "Bad Request")
				return
			}
			r = r.WithContext(luaapi.WithMultipart(r.Context(), mp))
			body = nil // the parts are all that is needed from now on
			res.shrink(multipartBytes(mp))
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), a.cfg.RequestTimeout)
	defer cancel()

	wk, err := a.acquireFrom(g, ctx)
	if err != nil {
		if ctx.Err() != nil {
			w.Header().Set("Retry-After", "1")
			plainID(w, http.StatusServiceUnavailable, "Service Unavailable", reqID)
			return
		}
		a.log.Error("cannot create lua state", "request_id", reqID, "error", err.Error())
		plainID(w, http.StatusInternalServerError, "Internal Server Error", reqID)
		return
	}

	resp, err := a.invoke(ctx, wk, m, r, body, luaFile)
	a.release(wk, ctx.Err() != nil || errors.Is(err, errPanic))
	if err != nil {
		a.log.Error("handler failed",
			"request_id", reqID, "method", r.Method, "path", r.URL.Path,
			"error", err.Error(), "lua_stack", luaStack(err))
		status := http.StatusInternalServerError
		text := "Internal Server Error"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			status, text = http.StatusGatewayTimeout, "Gateway Timeout"
		}
		if !a.serveAux(w, r, g, reqID, auxError, status) {
			plainID(w, status, text, reqID)
		}
		return
	}
	writeResponseFor(w, r, resp)
}

func (a *App) invoke(ctx context.Context, wk *worker, m router.Result, r *http.Request, body []byte, luaFile string) (resp *luaapi.Response, err error) {
	L := wk.L
	defer func() {
		if rec := recover(); rec != nil {
			resp, err = nil, fmt.Errorf("%w: %v", errPanic, rec)
		}
	}()
	L.SetContext(ctx)
	defer L.RemoveContext()
	L.SetTop(0)

	req := luaapi.BuildRequest(L, r, m.Params, body)
	var handler *lua.LFunction
	if luaFile != "" {
		h, loadErr := luavm.LoadHandler(L, wk.gen.doc.root, luaFile)
		if loadErr != nil {
			return nil, loadErr
		}
		handler = h
	} else {
		handler = wk.reg.Routes[m.Index].Fn
	}
	ret, callErr := wk.reg.Dispatch(L, handler, req)
	if callErr != nil {
		return nil, callErr
	}
	return luaapi.ToResponse(ret)
}

func luaStack(err error) string {
	var ae *lua.ApiError
	if errors.As(err, &ae) {
		return ae.StackTrace
	}
	return ""
}

func writeResponse(w http.ResponseWriter, resp *luaapi.Response) {
	writeResponseFor(w, nil, resp)
}

// writeResponseFor writes resp. When the request r is known and the response is
// conditional (res.file), a matching If-None-Match gets a bodyless 304.
func writeResponseFor(w http.ResponseWriter, r *http.Request, resp *luaapi.Response) {
	h := w.Header()
	for k, vs := range resp.Header {
		h[k] = append([]string(nil), vs...)
	}
	if resp.Conditional && r != nil && resp.Status == http.StatusOK &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		etagMatches(r.Header.Get("If-None-Match"), h.Get("ETag")) {
		h.Del("Content-Type")
		h.Del("Content-Disposition")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if resp.Status == http.StatusNoContent || resp.Status == http.StatusNotModified {
		w.WriteHeader(resp.Status)
		return
	}
	h.Set("Content-Length", strconv.Itoa(len(resp.Body)))
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Body)
}

func plain(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, msg+"\n")
}

func plainID(w http.ResponseWriter, status int, msg, reqID string) {
	if reqID != "" {
		msg += "\nRequest ID: " + reqID
	}
	plain(w, status, msg)
}

type auxKind int

const (
	auxNotFound auxKind = iota
	auxError
)

// serveAux answers with the application's own 404 or error handler, if it
// registered one. It reports whether it wrote a response; on false the caller
// writes the generic page. The handler comes from g, the generation the
// request started on. It runs under a fresh deadline because the request's
// own may be the reason we are here (504). A plain 200 from the handler is
// replaced by status so a forgotten status cannot create soft errors.
// Failures inside the handler are logged and fall back to the generic page;
// there is no recursion.
func (a *App) serveAux(w http.ResponseWriter, r *http.Request, g *generation, reqID string, kind auxKind, status int) bool {
	if (kind == auxNotFound && !g.hasNotFound) || (kind == auxError && !g.hasOnError) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), a.cfg.RequestTimeout)
	defer cancel()

	wk, err := a.acquireFrom(g, ctx)
	if err != nil {
		a.log.Error("cannot run custom handler: no lua state", "request_id", reqID, "error", err.Error())
		return false
	}
	resp, err := a.invokeAux(ctx, wk, kind, r, status, reqID)
	a.release(wk, ctx.Err() != nil || errors.Is(err, errPanic))
	if err != nil {
		a.log.Error("custom handler failed",
			"request_id", reqID, "status", status,
			"error", err.Error(), "lua_stack", luaStack(err))
		return false
	}
	if resp.Status == http.StatusOK {
		resp.Status = status
	}
	writeResponseFor(w, r, resp)
	return true
}

func (a *App) invokeAux(ctx context.Context, wk *worker, kind auxKind, r *http.Request, status int, reqID string) (resp *luaapi.Response, err error) {
	L := wk.L
	defer func() {
		if rec := recover(); rec != nil {
			resp, err = nil, fmt.Errorf("%w: %v", errPanic, rec)
		}
	}()
	L.SetContext(ctx)
	defer L.RemoveContext()
	L.SetTop(0)

	fn := wk.reg.NotFound
	args := []lua.LValue{luaapi.BuildRequest(L, r, nil, nil)}
	if kind == auxError {
		fn = wk.reg.OnError
		// Deliberately no error text: only the status and the request ID.
		info := L.NewTable()
		info.RawSetString("status", lua.LNumber(status))
		info.RawSetString("request_id", lua.LString(reqID))
		args = append(args, info)
	}
	if callErr := L.CallByParam(lua.P{Fn: fn, NRet: 1, Protect: true}, args...); callErr != nil {
		return nil, callErr
	}
	ret := L.Get(-1)
	L.Pop(1)
	return luaapi.ToResponse(ret)
}
