package luaapi_test

import (
	"net/http"
	"testing"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/luaapi"
)

func TestJSONEncode(t *testing.T) {
	L := newState(t)
	cases := map[string]string{
		`json.encode({1, 2, 3})`:                 `[1,2,3]`,
		`json.encode({a = 1})`:                   `{"a":1}`,
		`json.encode({})`:                        `{}`,
		`json.encode({"<&>"})`:                   `["\u003c\u0026\u003e"]`,
		`json.encode({a = {b = {true, false}}})`: `{"a":{"b":[true,false]}}`,
		`json.encode("x")`:                       `"x"`,
		`json.encode(1.5)`:                       `1.5`,
		`json.encode({[1] = "a", [3] = "c"})`:    `{"1":"a","3":"c"}`,
	}
	for expr, want := range cases {
		if got := eval(t, L, expr); got.String() != want {
			t.Errorf("%s\n got %s\nwant %s", expr, got, want)
		}
	}
}

func TestJSONEncodeRejectsBadValues(t *testing.T) {
	L := newState(t)
	mustFail(t, L, `return json.encode(function() end)`, "unsupported")
	mustFail(t, L, `return json.encode(0/0)`, "NaN")
	mustFail(t, L, `return json.encode(1/0)`, "Inf")
	mustFail(t, L, `local t = {}; t.t = t; return json.encode(t)`, "nested")
	mustFail(t, L, `return json.encode({[true] = 1})`, "unsupported key")
}

func TestJSONDecode(t *testing.T) {
	L := newState(t)
	if got := eval(t, L, `json.decode('{"a":[1,2,{"b":true}]}').a[3].b`); got != lua.LTrue {
		t.Errorf("nested decode = %v", got)
	}
	if got := eval(t, L, `json.decode('"s"')`); got.String() != "s" {
		t.Errorf("string decode = %v", got)
	}
	if err := L.DoString(`
		local v, err = json.decode("{not json")
		assert(v == nil)
		assert(err == "invalid JSON")
		local v2, err2 = json.decode('{"a":1} trailing')
		assert(v2 == nil and err2 == "invalid JSON")
	`); err != nil {
		t.Fatal(err)
	}
}

func TestJSONCallBuildsResponse(t *testing.T) {
	L := newState(t)
	v := eval(t, L, `json({ok = true}, 201)`)
	resp, err := luaapi.ToResponse(v)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 201 || string(resp.Body) != `{"ok":true}` {
		t.Errorf("got %d %s", resp.Status, resp.Body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("content type = %q", ct)
	}
	mustFail(t, L, `return json({}, 99)`, "status must be between")
}

func TestToResponseConversions(t *testing.T) {
	L := newState(t)

	resp, err := luaapi.ToResponse(eval(t, L, `html.p("x")`))
	if err != nil || resp.Status != 200 || resp.Header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Errorf("html node: %+v %v", resp, err)
	}
	resp, err = luaapi.ToResponse(lua.LString("plain"))
	if err != nil || string(resp.Body) != "plain" || resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Errorf("string: %+v %v", resp, err)
	}
	if _, err := luaapi.ToResponse(lua.LNil); err == nil {
		t.Error("nil should be an error")
	}
	if _, err := luaapi.ToResponse(L.NewTable()); err == nil {
		t.Error("bare table should be an error (use json(...))")
	}
}

func TestResHelpers(t *testing.T) {
	L := newState(t)

	r, err := luaapi.ToResponse(eval(t, L, `res.redirect("/login", 303)`))
	if err != nil || r.Status != 303 || r.Header.Get("Location") != "/login" {
		t.Errorf("redirect: %+v %v", r, err)
	}
	r, _ = luaapi.ToResponse(eval(t, L, `res.html(html.p("gone"), 404)`))
	if r.Status != 404 {
		t.Errorf("res.html status = %d", r.Status)
	}
	r, _ = luaapi.ToResponse(eval(t, L, `res.header(res.text("x"), "X-Test", "1")`))
	if r.Header.Get("X-Test") != "1" {
		t.Errorf("header not set: %v", r.Header)
	}
	r, _ = luaapi.ToResponse(eval(t, L, `res.empty()`))
	if r.Status != http.StatusNoContent {
		t.Errorf("res.empty status = %d", r.Status)
	}
}

func TestResRejectsHeaderInjectionAndForbiddenHeaders(t *testing.T) {
	L := newState(t)
	mustFail(t, L, `return res.header(res.text("x"), "X-A", "v\r\nSet-Cookie: pwn=1")`, "invalid header value")
	mustFail(t, L, `return res.header(res.text("x"), "X-A\r\nB", "v")`, "invalid header name")
	mustFail(t, L, `return res.header(res.text("x"), "Set-Cookie", "a=b")`, "cannot be set")
	mustFail(t, L, `return res.header(res.text("x"), "Content-Length", "1")`, "cannot be set")
	mustFail(t, L, `return res.redirect("/a\r\nSet-Cookie: x=1")`, "invalid redirect")
	mustFail(t, L, `return res.redirect("javascript:alert(1)")`, "invalid redirect")
	mustFail(t, L, `return res.redirect("/x", 200)`, "redirect status")
}

func TestRouteRegistrationOnlyWhileLoading(t *testing.T) {
	L := newState(t)
	reg := luaapi.Install(L, luaapi.Deps{})
	if err := L.DoString(`app.get("/a", function() end); app.post("/b/:id", function() end)`); err != nil {
		t.Fatal(err)
	}
	sig := reg.Signature()
	if len(sig) != 2 || sig[0] != "GET /a" || sig[1] != "POST /b/:id" {
		t.Errorf("signature = %v", sig)
	}
	mustFail(t, L, `app.get("bad", function() end)`, "must start with '/'")
	reg.Seal()
	mustFail(t, L, `app.get("/late", function() end)`, "while the application is loading")
}
