// Package luaapi implements the Lua-facing modules of Hoosier: app, html,
// css, js, json, res, log, time, password, random, session, parallel (futures) and, for
// applications that hold a grant, apps, db and storage. Each Lua state gets its
// own copy of these modules.
package luaapi

import (
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/cpupool"
	idb "git.initstack.org/initstack/Hoosier/internal/db"
	"git.initstack.org/initstack/Hoosier/internal/router"
	"git.initstack.org/initstack/Hoosier/internal/session"
)

// Deps are the Go-side resources the modules need.
type Deps struct {
	Logger *slog.Logger
	// Apps, when non-nil, installs the apps module (cross-application calls).
	// Leave nil for an application with no grant: it then has no apps global.
	Apps AppCaller
	// DB, when non-nil, installs the db module. Leave nil for an application
	// with no database grant: it then has no db global.
	DB idb.Database
	// Storage, when non-nil, installs the storage module and res.file. Leave nil
	// for an application with no storage grant: it then has neither.
	Storage *StorageGrant
	// Clock supplies the current time to the time module. Nil means the real
	// clock; tests inject a fixed one.
	Clock func() time.Time
	// CPU limits how many password hashes run at once. Nil means the shared
	// process-wide default pool.
	CPU *cpupool.Pool
	// Password holds the argon2id costs for new hashes. The zero value means
	// DefaultPasswordParams. Operators' values should go through Validate first.
	Password PasswordParams
	// MountPrefix is where the application is mounted ("" or "/" for the root).
	// It becomes the Path of every cookie the application sets.
	MountPrefix string
	// InsecureCookies drops the Secure attribute (and with it the __Host- and
	// __Secure- prefixes). For local development over plain HTTP only.
	InsecureCookies bool
	// AppName is the application's name. Sessions are kept apart by it, so
	// session.middleware refuses to register without one.
	AppName string
	// Sessions is where session data lives, shared by every Lua state and, in
	// cmd/hoosier, by every application (keys include AppName). Nil means a
	// process-wide default in-memory store.
	Sessions session.Store
}

// Handler is one route registered from Lua. Fn belongs to exactly one state.
type Handler struct {
	Method  string
	Pattern string
	Fn      *lua.LFunction
	// MaxBody is the route's own request body limit in bytes (the max_body
	// option); 0 means the application's default.
	MaxBody int64
}

// maxRouteBody is the largest max_body a route may ask for.
const maxRouteBody = 256 << 20

// Registry collects what an application registers while it loads: routes,
// middleware and the optional 404/error handlers. Every pooled state runs the
// same app.lua, so every state builds an identical registry; Signature lets
// the caller verify that.
type Registry struct {
	Routes     []Handler
	Middleware []*lua.LFunction // outermost first
	NotFound   *lua.LFunction   // nil when the app has no custom 404 handler
	OnError    *lua.LFunction   // nil when the app has no custom error handler
	sealed     bool
}

// Seal forbids further registration (called once app.lua has run).
func (r *Registry) Seal() { r.sealed = true }

// Signature describes everything that was registered, in a form two states
// can be compared by: routes in order, then one entry per middleware, then
// the special handlers.
func (r *Registry) Signature() []string {
	sig := make([]string, 0, len(r.Routes)+len(r.Middleware)+2)
	for _, h := range r.Routes {
		sig = append(sig, h.Method+" "+h.Pattern)
	}
	for range r.Middleware {
		sig = append(sig, "USE")
	}
	if r.NotFound != nil {
		sig = append(sig, "NOT_FOUND")
	}
	if r.OnError != nil {
		sig = append(sig, "ON_ERROR")
	}
	return sig
}

// Install adds all modules to L and returns the registry.
func Install(L *lua.LState, d Deps) *Registry {
	reg := &Registry{}
	installHTML(L)
	installCSS(L)
	installJS(L)
	installJSON(L)
	cp := newCookiePolicy(d.MountPrefix, d.InsecureCookies)
	installRes(L, cp)
	installUpload(L)
	installLog(L, d.Logger)
	installTime(L, d.Clock)
	installApp(L, reg)
	// Futures (and the parallel module) are standard: password.*_async returns
	// them, and so do apps.call_async and db.*_async for applications that hold
	// those grants. They only run work the application is already allowed to do.
	fs := newFutureSet(d.Logger)
	installFutures(L, fs)
	pool := d.CPU
	if pool == nil {
		pool = cpupool.Default()
	}
	params := d.Password
	if params == (PasswordParams{}) {
		params = DefaultPasswordParams
	}
	installPassword(L, reg, pool, params, d.Logger, fs)
	installRandom(L, reg)
	installSession(L, reg, d, cp)
	if d.Apps != nil {
		installApps(L, reg, d.Apps, fs)
	}
	if d.DB != nil {
		installDB(L, reg, d.DB, d.Logger, fs)
	}
	if d.Storage != nil && d.Storage.Store != nil {
		installStorage(L, reg, d.Storage, d.Logger, fs)
	}
	return reg
}

func installApp(L *lua.LState, reg *Registry) {
	mod := L.NewTable()

	// onlyWhileLoading aborts the Lua call if app.lua has already finished.
	onlyWhileLoading := func(L *lua.LState, name string) {
		if reg.sealed {
			L.RaiseError("app.%s: can only be called while the application is loading", name)
		}
	}

	for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		method := method
		name := strings.ToLower(method)
		mod.RawSetString(name, L.NewFunction(func(L *lua.LState) int {
			onlyWhileLoading(L, name)
			pattern := L.CheckString(1)
			fn := L.CheckFunction(2)
			if err := router.ValidatePattern(pattern); err != nil {
				L.ArgError(1, err.Error())
			}
			var maxBody int64
			if t := optTable(L, 3, "max_body"); t != nil {
				if v := t.RawGetString("max_body"); v != lua.LNil {
					n, ok := v.(lua.LNumber)
					f := float64(n)
					if !ok || f < 1 || f > maxRouteBody || f != math.Trunc(f) {
						L.ArgError(3, fmt.Sprintf("max_body must be a whole number of bytes from 1 to %d", maxRouteBody))
					}
					maxBody = int64(f)
				}
			}
			reg.Routes = append(reg.Routes, Handler{Method: method, Pattern: pattern, Fn: fn, MaxBody: maxBody})
			return 0
		}))
	}

	mod.RawSetString("use", L.NewFunction(func(L *lua.LState) int {
		onlyWhileLoading(L, "use")
		reg.Middleware = append(reg.Middleware, L.CheckFunction(1))
		return 0
	}))

	mod.RawSetString("not_found", L.NewFunction(func(L *lua.LState) int {
		onlyWhileLoading(L, "not_found")
		fn := L.CheckFunction(1)
		if reg.NotFound != nil {
			L.RaiseError("app.not_found: a not-found handler is already registered")
		}
		reg.NotFound = fn
		return 0
	}))

	mod.RawSetString("on_error", L.NewFunction(func(L *lua.LState) int {
		onlyWhileLoading(L, "on_error")
		fn := L.CheckFunction(1)
		if reg.OnError != nil {
			L.RaiseError("app.on_error: an error handler is already registered")
		}
		reg.OnError = fn
		return 0
	}))

	L.SetGlobal("app", mod)
}
