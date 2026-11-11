package luaapi

import (
	"context"
	"fmt"
	"log/slog"

	lua "github.com/yuin/gopher-lua"
)

const (
	futureTypeName = "hoosier.future"

	// maxPendingFutures is how many futures one request may have started and
	// not yet awaited.
	maxPendingFutures = 16
)

// A future is an operation that runs on its own goroutine while the script
// carries on. It exists so one request can wait for several slow things at
// once (database queries, calls to other applications) instead of one after
// the other.
//
// The rules that keep this safe:
//
//   - Lua values never leave the state's goroutine. The script's arguments are
//     checked and converted to Go values before the goroutine starts (prepare),
//     the goroutine only runs Go code (run), and the result is turned into Lua
//     values inside await, on the state's own goroutine (finish).
//   - A future runs under a child of the request's context. When the request
//     ends, or a sibling fails in parallel.all, the context is canceled and the
//     operation is canceled at the driver.
//   - A future belongs to the request that started it. Awaiting it from another
//     request is an error, so a state taken from the pool can never see a
//     previous request's results.
//   - Not available inside a coroutine: a coroutine's context is not the
//     request's, and gopher-lua cannot resume a coroutine that yielded inside
//     pcall, so the feature does not try to cooperate with them.
type future struct {
	name    string
	req     context.Context // the request context it was started under
	cancel  context.CancelFunc
	done    chan struct{} // closed when run has returned
	out     any           // written before done is closed
	err     error         // written before done is closed
	finish  func(L *lua.LState, out any, err error) int
	awaited bool // Lua goroutine only
}

// futureSet holds one state's futures. A state is used by one goroutine at a
// time, so it needs no lock; only run touches other goroutines.
type futureSet struct {
	log     *slog.Logger
	limit   int
	pending []*future
}

func newFutureSet(lg *slog.Logger) *futureSet {
	if lg == nil {
		lg = slog.Default()
	}
	return &futureSet{log: lg, limit: maxPendingFutures}
}

// installFutures adds the future type and the parallel module.
//
//	future:await()        -> what the synchronous call returns
//	parallel.all(f1, ...) -> the first value of each future, in argument order
func installFutures(L *lua.LState, s *futureSet) {
	methods := L.NewTable()
	methods.RawSetString("await", L.NewFunction(func(L *lua.LState) int {
		return s.await(L, "future:await", checkFuture(L, 1))
	}))
	meta := L.NewTypeMetatable(futureTypeName)
	meta.RawSetString("__index", methods)
	meta.RawSetString("__metatable", lua.LString("locked"))
	meta.RawSetString("__tostring", L.NewFunction(func(L *lua.LState) int {
		L.Push(lua.LString("future"))
		return 1
	}))

	mod := L.NewTable()
	mod.RawSetString("all", L.NewFunction(s.all))
	L.SetGlobal("parallel", mod)
}

func checkFuture(L *lua.LState, n int) *future {
	ud := L.CheckUserData(n)
	f, ok := ud.Value.(*future)
	if !ok {
		L.ArgError(n, "future expected")
	}
	return f
}

// start runs run on a new goroutine and returns the future for it. finish is
// called by await on the Lua side. name is used in errors and logs.
func (s *futureSet) start(L *lua.LState, name string, run func(ctx context.Context) (any, error), finish func(L *lua.LState, out any, err error) int) *lua.LUserData {
	if L.Parent != nil {
		L.RaiseError("%s: not available inside a coroutine", name)
	}
	req := L.Context()
	if req == nil {
		L.RaiseError("%s: no request in progress", name)
	}
	s.prune(req)
	if len(s.pending) >= s.limit {
		L.RaiseError("%s: too many pending async operations (at most %d); await some first", name, s.limit)
	}

	ctx, cancel := context.WithCancel(req)
	f := &future{name: name, req: req, cancel: cancel, done: make(chan struct{}), finish: finish}
	s.pending = append(s.pending, f)

	go func() {
		// Deferred in this order so a panic is recorded before done is closed
		// and the context is released last.
		defer cancel()
		defer close(f.done)
		defer func() {
			if r := recover(); r != nil {
				f.out = nil
				f.err = fmt.Errorf("panic in async operation: %v", r)
				s.log.Error("panic in async operation", "operation", name, "panic", fmt.Sprint(r))
			}
		}()
		f.out, f.err = run(ctx)
	}()

	ud := L.NewUserData()
	ud.Value = f
	L.SetMetatable(ud, L.GetTypeMetatable(futureTypeName))
	return ud
}

// prune forgets futures that were awaited and cancels those left over from an
// earlier request.
func (s *futureSet) prune(req context.Context) {
	kept := s.pending[:0]
	for _, f := range s.pending {
		switch {
		case f.awaited:
		case f.req != req:
			f.awaited = true
			f.cancel()
		default:
			kept = append(kept, f)
		}
	}
	for i := len(kept); i < len(s.pending); i++ {
		s.pending[i] = nil
	}
	s.pending = kept
}

// await waits for f and returns its result the way the synchronous call would.
// A failed operation raises the same sanitized error as the synchronous call.
func (s *futureSet) await(L *lua.LState, name string, f *future) int {
	if L.Parent != nil {
		L.RaiseError("%s: not available inside a coroutine", name)
	}
	if f.awaited {
		L.RaiseError("%s: this future was already awaited", name)
	}
	if f.req != L.Context() {
		f.awaited = true
		f.cancel()
		L.RaiseError("%s: this future belongs to another request", name)
	}
	// The operation runs under the request's context, so a deadline or a
	// canceled request makes it return promptly.
	<-f.done
	f.awaited = true
	return f.finish(L, f.out, f.err)
}

// all implements parallel.all(f1, f2, ...): it awaits the futures in argument
// order and returns the first value of each. A future whose synchronous call
// returns several values (db.query returns rows and columns) is awaited with
// :await() when the rest are needed. If one fails, the others are canceled and
// the error propagates.
func (s *futureSet) all(L *lua.LState) int {
	n := L.GetTop()
	fs := make([]*future, n)
	for i := 1; i <= n; i++ {
		f := checkFuture(L, i)
		for _, prev := range fs[:i-1] {
			if prev == f {
				L.ArgError(i, "the same future was passed twice")
			}
		}
		fs[i-1] = f
	}
	// A failure unwinds through here (a Lua error is a Go panic): cancel what
	// has not been awaited. After a normal return nothing is left to cancel.
	defer func() {
		for _, f := range fs {
			if !f.awaited {
				f.awaited = true
				f.cancel()
			}
		}
	}()

	results := make([]lua.LValue, n)
	for i, f := range fs {
		base := L.GetTop()
		count := s.await(L, "parallel.all", f)
		results[i] = lua.LNil
		if count > 0 {
			results[i] = L.Get(base + 1)
		}
		L.SetTop(base)
	}
	for _, v := range results {
		L.Push(v)
	}
	return n
}
