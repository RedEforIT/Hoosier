package luaapi_test

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/luavm"
	"git.initstack.org/initstack/Hoosier/internal/safepath"
)

func TestHTMLClasses(t *testing.T) {
	L := newState(t)
	cases := map[string]string{
		`html.classes("a", "b")`:         "a b",
		`html.classes("a  b", "b", "c")`: "a b c",
		`html.classes("btn", {active = true, hidden = false, zeta = 1, alpha = true})`: "btn active alpha zeta",
		`html.classes({"a", {"b", c = true}}, nil, false, "d")`:                        "a b c d",
		`html.classes("x", false and "y")`:                                             "x",
		`html.classes("  ", "")`:                                                       "",
	}
	for expr, want := range cases {
		v := eval(t, L, expr)
		if want == "" {
			if v != lua.LNil {
				t.Errorf("%s = %v, want nil", expr, v)
			}
			continue
		}
		if s, ok := v.(lua.LString); !ok || string(s) != want {
			t.Errorf("%s = %v, want %q", expr, v, want)
		}
	}
	for _, expr := range []string{`html.classes()`, `html.classes(false, nil, {x = false})`} {
		if v := eval(t, L, expr); v != lua.LNil {
			t.Errorf("%s = %v, want nil", expr, v)
		}
	}
}

func TestHTMLClassesInAttributes(t *testing.T) {
	L := newState(t)
	cases := map[string]string{
		`html.div{class = html.classes("x", {on = false})}`: `<div class="x"></div>`,
		`html.div{class = html.classes()}`:                  `<div></div>`, // nil leaves the attribute out
		`html.div{class = html.classes('a"b')}`:             `<div class="a&#34;b"></div>`,
	}
	for expr, want := range cases {
		if got := render(t, L, expr); got != want {
			t.Errorf("%s\n got %s\nwant %s", expr, got, want)
		}
	}
}

func TestHTMLClassesErrors(t *testing.T) {
	L := newState(t)
	cases := []struct{ code, want string }{
		{`return html.classes(true)`, "boolean"},
		{`return html.classes(1)`, "cannot use a number"},
		{`return html.classes(function() end)`, "cannot use a function"},
		{`return html.classes({[1.5] = "x"})`, "non-sequential"},
		{`return html.classes({[true] = "x"})`, "unsupported table key"},
		{`local t = {}; t[1] = t; return html.classes(t)`, "nested too deeply"},
	}
	for _, tc := range cases {
		mustFail(t, L, tc.code, tc.want)
	}
}

func TestHTMLEach(t *testing.T) {
	L := newState(t)
	cases := map[string]string{
		`html.ul(html.each({"a", "b"}, function(x, i) return html.li(i, ": ", x) end))`: `<ul><li>1: a</li><li>2: b</li></ul>`,
		`html.each({1, 2, 3}, function(x) if x ~= 2 then return html.b(x) end end)`:     `<b>1</b><b>3</b>`,
		`html.each({"<"}, function(x) return x end)`:                                    `&lt;`,
		`html.each({1, 2}, function(x) return {html.i(x), "-"} end)`:                    `<i>1</i>-<i>2</i>-`,
		`html.each({}, function() return "never" end)`:                                  ``,
	}
	for expr, want := range cases {
		if got := render(t, L, expr); got != want {
			t.Errorf("%s\n got %s\nwant %s", expr, got, want)
		}
	}
}

func TestHTMLEachErrors(t *testing.T) {
	L := newState(t)
	mustFail(t, L, `return html.each({1}, function() error("boom") end)`, "boom")
	mustFail(t, L, `return html.each("x", function() end)`, "table expected")
	mustFail(t, L, `return html.each({1})`, "function expected")
	mustFail(t, L, `return html.each({1}, function() return true end)`, "boolean")
	if err := L.DoString(`return html.each({1}, function() return css.raw("a{}") end)`); err == nil {
		t.Error("a css value inside html.each should be refused")
	}
}

func TestHTMLPageBodyAttributes(t *testing.T) {
	L := newState(t)
	got := render(t, L, `html.page{ title = "t", body = {class = html.classes("home"), id = "top", hidden = false}, html.p("x") }`)
	if !strings.Contains(got, `<body class="home" id="top"><p>x</p></body></html>`) {
		t.Errorf("unexpected page:\n%s", got)
	}
	// Without the option the body is unchanged.
	if got := render(t, L, `html.page{ html.p("x") }`); !strings.Contains(got, "<body><p>x</p></body>") {
		t.Errorf("plain page changed:\n%s", got)
	}
	mustFail(t, L, `return html.page{ body = {onload = "x()"} }`, "event-handler")
	mustFail(t, L, `return html.page{ body = "x" }`, "body must be a table")
	mustFail(t, L, `return html.page{ body = {"child"} }`, "attributes only")
	mustFail(t, L, `return html.page{ body = {["a b"] = "x"} }`, "invalid attribute name")
}

// Components and layouts are plain Lua functions in modules; this is the
// pattern the documentation recommends.
func TestLayoutModulePattern(t *testing.T) {
	// luavm.New wants a resolved root (on macOS t.TempDir() is behind a symlink).
	dir, err := safepath.ResolveRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := dir
	layout := `
return function(props, ...)
    return html.page {
        title = props.title .. " | Site",
        body = { class = html.classes("layout", { wide = props.wide }) },
        html.header(html.a({ href = "/" }, "Home")),
        html.main(...),
    }
end
`
	card := `
return function(props, ...)
    return html.div { class = html.classes("card", props.class), html.h2(props.title), ... }
end
`
	for name, src := range map[string]string{"layout.lua": layout, "ui/card.lua": card} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	L := luavm.New(root)
	luaapi.Install(L, luaapi.Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	t.Cleanup(L.Close)

	got := render(t, L, `require("layout")({ title = "Hi <3", wide = true },
        require("ui.card")({ title = "News", class = "hot" }, html.p("body")))`)
	for _, want := range []string{
		`<title>Hi &lt;3 | Site</title>`,
		`<body class="layout wide">`,
		`<header><a href="/">Home</a></header>`,
		`<main><div class="card hot"><h2>News</h2><p>body</p></div></main>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}
