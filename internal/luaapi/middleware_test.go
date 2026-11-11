package luaapi

import (
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/luavm"
)

// mwDispatch loads script (which must register at least one route), seals the
// registry and dispatches the first route with a request table that has the
// given fields.
func mwDispatch(t *testing.T, script string, reqFields map[string]string) (*Response, error) {
	t.Helper()
	L := luavm.New(t.TempDir())
	t.Cleanup(L.Close)
	reg := Install(L, Deps{})
	if err := L.DoString(script); err != nil {
		t.Fatalf("script failed: %v", err)
	}
	reg.Seal()
	if len(reg.Routes) == 0 {
		t.Fatal("script registered no routes")
	}
	req := L.NewTable()
	for k, v := range reqFields {
		req.RawSetString(k, lua.LString(v))
	}
	ret, err := reg.Dispatch(L, reg.Routes[0].Fn, req)
	if err != nil {
		return nil, err
	}
	return ToResponse(ret)
}

func TestMiddlewareOrder(t *testing.T) {
	resp, err := mwDispatch(t, `
		local trace = {}
		app.use(function(req, next)
			trace[#trace + 1] = "a-in"
			next(req)
			trace[#trace + 1] = "a-out"
			return table.concat(trace, ",")
		end)
		app.use(function(req, next)
			trace[#trace + 1] = "b-in"
			local r = next(req)
			trace[#trace + 1] = "b-out"
			return r
		end)
		app.get("/", function(req)
			trace[#trace + 1] = "h"
			return "unused"
		end)
	`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(resp.Body), "a-in,b-in,h,b-out,a-out"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestMiddlewareCanShortCircuit(t *testing.T) {
	resp, err := mwDispatch(t, `
		app.use(function(req, next)
			return res.text("denied", 403)
		end)
		app.get("/", function(req) error("handler must not run") end)
	`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 403 || string(resp.Body) != "denied" {
		t.Errorf("got %d %q", resp.Status, resp.Body)
	}
}

func TestMiddlewareReceivesNormalisedResponse(t *testing.T) {
	// The handler returns a plain string; next() must still give the
	// middleware a response object that res.header accepts.
	resp, err := mwDispatch(t, `
		app.use(function(req, next)
			return res.header(next(req), "X-Mw", "1")
		end)
		app.get("/", function(req) return "ok" end)
	`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Header.Get("X-Mw") != "1" || string(resp.Body) != "ok" {
		t.Errorf("header = %q, body = %q", resp.Header.Get("X-Mw"), resp.Body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q", ct)
	}
}

func TestMiddlewareCanChangeTheRequest(t *testing.T) {
	// Mutating the table the handler will see.
	resp, err := mwDispatch(t, `
		app.use(function(req, next)
			req.user = "bob"
			return next(req)
		end)
		app.get("/", function(req) return req.user end)
	`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Body) != "bob" {
		t.Errorf("mutated request: got %q", resp.Body)
	}

	// Passing a different table to next.
	resp, err = mwDispatch(t, `
		app.use(function(req, next)
			return next({ user = "alice" })
		end)
		app.get("/", function(req) return req.user end)
	`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Body) != "alice" {
		t.Errorf("replaced request: got %q", resp.Body)
	}
}

func TestNextWithoutArgumentReusesRequest(t *testing.T) {
	resp, err := mwDispatch(t, `
		app.use(function(req, next) return next() end)
		app.get("/", function(req) return req.who end)
	`, map[string]string{"who": "me"})
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Body) != "me" {
		t.Errorf("got %q", resp.Body)
	}
}

func TestNextMisuse(t *testing.T) {
	if _, err := mwDispatch(t, `
		app.use(function(req, next)
			next(req)
			return next(req)
		end)
		app.get("/", function(req) return "ok" end)
	`, nil); err == nil {
		t.Error("calling next twice should fail")
	}

	if _, err := mwDispatch(t, `
		app.use(function(req, next) return next("not a table") end)
		app.get("/", function(req) return "ok" end)
	`, nil); err == nil {
		t.Error("next with a non-table argument should fail")
	}
}

func TestErrorsPropagateThroughMiddleware(t *testing.T) {
	if _, err := mwDispatch(t, `
		app.use(function(req, next) return next(req) end)
		app.get("/", function(req) error("boom") end)
	`, nil); err == nil {
		t.Error("handler error should reach the caller")
	}
	if _, err := mwDispatch(t, `
		app.use(function(req, next) error("mw boom") end)
		app.get("/", function(req) return "ok" end)
	`, nil); err == nil {
		t.Error("middleware error should reach the caller")
	}
	// A handler that returns nil is an error even when wrapped.
	if _, err := mwDispatch(t, `
		app.use(function(req, next) return next(req) end)
		app.get("/", function(req) end)
	`, nil); err == nil {
		t.Error("nil handler result should fail")
	}
}

func TestNoMiddlewareStillWorks(t *testing.T) {
	resp, err := mwDispatch(t, `app.get("/", function(req) return "plain" end)`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Body) != "plain" {
		t.Errorf("got %q", resp.Body)
	}
}

func TestRegistrationIsSealed(t *testing.T) {
	L := luavm.New(t.TempDir())
	defer L.Close()
	reg := Install(L, Deps{})
	reg.Seal()
	for _, script := range []string{
		`app.use(function() end)`,
		`app.not_found(function() end)`,
		`app.on_error(function() end)`,
		`app.get("/", function() end)`,
	} {
		if err := L.DoString(script); err == nil {
			t.Errorf("%s should fail after Seal", script)
		}
	}
}

func TestSpecialHandlersRegisteredOnce(t *testing.T) {
	L := luavm.New(t.TempDir())
	defer L.Close()
	Install(L, Deps{})
	if err := L.DoString(`app.not_found(function() end)`); err != nil {
		t.Fatal(err)
	}
	if err := L.DoString(`app.not_found(function() end)`); err == nil {
		t.Error("second app.not_found should fail")
	}
	if err := L.DoString(`app.on_error(function() end)`); err != nil {
		t.Fatal(err)
	}
	if err := L.DoString(`app.on_error(function() end)`); err == nil {
		t.Error("second app.on_error should fail")
	}
}

func TestSignatureCoversMiddlewareAndHandlers(t *testing.T) {
	L := luavm.New(t.TempDir())
	defer L.Close()
	reg := Install(L, Deps{})
	if err := L.DoString(`
		app.use(function() end)
		app.get("/", function() end)
		app.use(function() end)
		app.not_found(function() end)
		app.on_error(function() end)
	`); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(reg.Signature(), "|")
	if want := "GET /|USE|USE|NOT_FOUND|ON_ERROR"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
