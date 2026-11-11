package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/appmgr"
	"git.initstack.org/initstack/Hoosier/internal/config"
	"git.initstack.org/initstack/Hoosier/internal/luaapi"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func newApp(t *testing.T, name, lua string, caller luaapi.AppCaller) *appmgr.App {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.lua"), []byte(lua), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := appmgr.New(appmgr.Config{Name: name, Dir: dir, PoolSize: 2, Apps: caller, Logger: quiet})
	if err != nil {
		t.Fatalf("loading %s: %v", name, err)
	}
	t.Cleanup(a.Close)
	return a
}

const luaA = `
app.get("/hello", function(req)
  local r = apps.call("appb", "GET", "/hello", { query = { name = "x" } })
  return json({ status = r.status, body = r.body })
end)
app.get("/data", function(req)
  local r = apps.call("appb", "GET", "/data")
  return json({ n = r.json.n, ctype = r.headers["content-type"] })
end)
app.get("/denied", function(req)
  local r = apps.call("appb", "POST", "/hello")
  return res.text(r.body)
end)
app.get("/missing", function(req)
  local r = apps.call("appb", "GET", "/nothing-here")
  return json({ status = r.status })
end)
`

const luaB = `
app.get("/hello", function(req)
  return res.text("hello " .. (req.query.name or "?") .. " from " .. (req.caller or "nobody"))
end)
app.get("/data", function(req) return json({ n = 7 }) end)
app.post("/hello", function(req) return res.text("posted") end)
`

const luaC = `
app.get("/try", function(req)
  local r = apps.call("appb", "GET", "/hello")
  return res.text(r.body)
end)
`

// setup builds three applications: appa may GET appb, appc has no grant.
func setup(t *testing.T) (h *Hub, a, b, c *appmgr.App) {
	t.Helper()
	perms, err := config.ParsePermissions([]byte("[[allow]]\nfrom = \"appa\"\nto = \"appb\"\nmethods = [\"GET\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	h = New(perms, quiet)
	a = newApp(t, "appa", luaA, h.CallerFor("appa"))
	b = newApp(t, "appb", luaB, nil)
	c = newApp(t, "appc", luaC, nil) // no grant: no apps module
	for _, x := range []*appmgr.App{a, b, c} {
		if err := h.Register(x); err != nil {
			t.Fatal(err)
		}
	}
	return h, a, b, c
}

func get(a *appmgr.App, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestGrantedCallThroughLua(t *testing.T) {
	_, a, _, _ := setup(t)
	rec := get(a, "/hello")
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	var got struct {
		Status int
		Body   string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("bad JSON %q: %v", rec.Body.String(), err)
	}
	if got.Status != 200 || got.Body != "hello x from appa" {
		t.Errorf("got %+v", got)
	}
}

func TestJSONResponseIsDecoded(t *testing.T) {
	_, a, _, _ := setup(t)
	rec := get(a, "/data")
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	var got struct {
		N     int
		Ctype string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.N != 7 || !strings.HasPrefix(got.Ctype, "application/json") {
		t.Errorf("got %+v", got)
	}
}

func TestTargetErrorStatusIsAResultNotAnError(t *testing.T) {
	_, a, _, _ := setup(t)
	rec := get(a, "/missing")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":404`) {
		t.Errorf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
}

func TestClientRequestHasNoCaller(t *testing.T) {
	_, _, b, _ := setup(t)
	rec := get(b, "/hello")
	if rec.Body.String() != "hello ? from nobody" {
		t.Errorf("body = %q", rec.Body.String())
	}
}

func TestClientCannotForgeCaller(t *testing.T) {
	_, _, b, _ := setup(t)
	req := httptest.NewRequest(http.MethodGet, "/hello", nil)
	req.Header.Set("X-Hoosier-Caller", "appa")
	req.Header.Set("Caller", "appa")
	rec := httptest.NewRecorder()
	b.ServeHTTP(rec, req)
	if !strings.HasSuffix(rec.Body.String(), "from nobody") {
		t.Errorf("body = %q", rec.Body.String())
	}
}

func TestRefusedCallRaisesInLua(t *testing.T) {
	_, a, _, _ := setup(t)
	if rec := get(a, "/denied"); rec.Code != http.StatusInternalServerError {
		t.Errorf("POST was not granted, want 500 from the raised error, got %d", rec.Code)
	}
}

func TestNoGrantMeansNoAppsModule(t *testing.T) {
	_, _, _, c := setup(t)
	if rec := get(c, "/try"); rec.Code != http.StatusInternalServerError {
		t.Errorf("appc has no grant, want 500, got %d (body %q)", rec.Code, rec.Body.String())
	}
}

func TestHubPolicy(t *testing.T) {
	h, _, _, _ := setup(t)
	ctx := context.Background()
	call := func(from, to, method, path string) error {
		_, err := h.Call(ctx, from, to, luaapi.CallRequest{Method: method, Path: path})
		return err
	}
	if err := call("appa", "appb", "GET", "/hello"); err != nil {
		t.Errorf("granted call failed: %v", err)
	}
	if err := call("appa", "appb", "HEAD", "/hello"); err != nil {
		t.Errorf("HEAD follows the GET grant: %v", err)
	}
	denied := []struct{ from, to, method, path string }{
		{"appa", "appb", "POST", "/hello"}, // method not granted
		{"appb", "appa", "GET", "/hello"},  // grants are not symmetric
		{"appc", "appb", "GET", "/hello"},  // no grant at all
		{"appa", "appa", "GET", "/hello"},  // self
		{"appa", "nosuchapp", "GET", "/x"}, // unknown target looks like any refusal
		{"nosuchapp", "appb", "GET", "/x"}, // unknown caller
	}
	for _, d := range denied {
		if err := call(d.from, d.to, d.method, d.path); !errors.Is(err, luaapi.ErrNotPermitted) {
			t.Errorf("%s -> %s %s %s: err = %v, want ErrNotPermitted", d.from, d.to, d.method, d.path, err)
		}
	}
}

func TestHubNilPermissionsDenyEverything(t *testing.T) {
	h := New(nil, quiet)
	b := newApp(t, "appb", luaB, nil)
	if err := h.Register(b); err != nil {
		t.Fatal(err)
	}
	_, err := h.Call(context.Background(), "appa", "appb", luaapi.CallRequest{Method: "GET", Path: "/hello"})
	if !errors.Is(err, luaapi.ErrNotPermitted) {
		t.Errorf("err = %v, want ErrNotPermitted", err)
	}
}

func TestHubDepthLimit(t *testing.T) {
	h, _, _, _ := setup(t)
	ctx := luaapi.WithCall(context.Background(), "appa", luaapi.MaxCallDepth)
	_, err := h.Call(ctx, "appa", "appb", luaapi.CallRequest{Method: "GET", Path: "/hello"})
	if !errors.Is(err, luaapi.ErrCallDepth) {
		t.Errorf("err = %v, want ErrCallDepth", err)
	}
	ctx = luaapi.WithCall(context.Background(), "appa", luaapi.MaxCallDepth-1)
	if _, err := h.Call(ctx, "appa", "appb", luaapi.CallRequest{Method: "GET", Path: "/hello"}); err != nil {
		t.Errorf("one below the limit must work: %v", err)
	}
}

func TestHubRejectsBadPaths(t *testing.T) {
	h, _, _, _ := setup(t)
	for _, p := range []string{"/hello?x=1", "/../hello", "hello", "/a\x00"} {
		_, err := h.Call(context.Background(), "appa", "appb", luaapi.CallRequest{Method: "GET", Path: p})
		if err == nil || errors.Is(err, luaapi.ErrNotPermitted) {
			t.Errorf("path %q: err = %v, want a validation error", p, err)
		}
	}
}

func TestHubCancelledContext(t *testing.T) {
	h, _, _, _ := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resp, err := h.Call(ctx, "appa", "appb", luaapi.CallRequest{Method: "GET", Path: "/hello"})
	if err == nil && resp != nil && resp.Status == 200 {
		t.Error("a call with a cancelled context should not succeed normally")
	}
}

func TestRegisterRejectsDuplicates(t *testing.T) {
	h := New(nil, quiet)
	a := newApp(t, "appa", luaB, nil)
	if err := h.Register(a); err != nil {
		t.Fatal(err)
	}
	if err := h.Register(a); err == nil {
		t.Error("registering the same name twice must fail")
	}
}
