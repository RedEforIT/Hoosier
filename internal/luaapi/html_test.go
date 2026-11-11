package luaapi_test

import (
	"io"
	"log/slog"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/luavm"
)

func newState(t *testing.T) *lua.LState {
	t.Helper()
	L := luavm.New(t.TempDir())
	luaapi.Install(L, luaapi.Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	t.Cleanup(L.Close)
	return L
}

// eval runs "return <expr>" and leaves the first result readable via L.Get(-1).
func eval(t *testing.T, L *lua.LState, expr string) lua.LValue {
	t.Helper()
	if err := L.DoString("return " + expr); err != nil {
		t.Fatalf("lua error in %q: %v", expr, err)
	}
	v := L.Get(-1)
	L.Pop(1)
	return v
}

func render(t *testing.T, L *lua.LState, expr string) string {
	t.Helper()
	b, ok := luaapi.RenderHTML(eval(t, L, expr))
	if !ok {
		t.Fatalf("%q did not return an html node", expr)
	}
	return string(b)
}

func mustFail(t *testing.T, L *lua.LState, code, want string) {
	t.Helper()
	err := L.DoString(code)
	if err == nil {
		t.Fatalf("expected an error containing %q for: %s", want, code)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err.Error(), want)
	}
}

func TestHTMLEscapesText(t *testing.T) {
	L := newState(t)
	got := render(t, L, `html.p("<b>hi</b> & 'you'")`)
	want := `<p>&lt;b&gt;hi&lt;/b&gt; &amp; &#39;you&#39;</p>`
	if got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
}

func TestHTMLEscapesAttributesAndSortsThem(t *testing.T) {
	L := newState(t)
	got := render(t, L, `html.a({href = "/x?a=1&b=2", class = 'a"b'}, "x")`)
	want := `<a class="a&#34;b" href="/x?a=1&amp;b=2">x</a>`
	if got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
}

func TestHTMLStructure(t *testing.T) {
	L := newState(t)
	cases := map[string]string{
		`html.br()`:                           `<br>`,
		`html.img{src = "/a.png", alt = "x"}`: `<img alt="x" src="/a.png">`,
		`html.input{type = "checkbox", checked = true, disabled = false}`: `<input checked type="checkbox">`,
		`html.ul{ {html.li("a"), html.li("b")} }`:                         `<ul><li>a</li><li>b</li></ul>`,
		`html.p(42)`:                                 `<p>42</p>`,
		`html.div(html.raw("<b>x</b>"))`:             `<div><b>x</b></div>`,
		`html.script(html.raw("var a = 1;"))`:        `<script>var a = 1;</script>`,
		`html.fragment(html.b("a"), "c")`:            `<b>a</b>c`,
		`html.div(nil, false, "ok")`:                 `<div>ok</div>`,
		`html.div{class = "c", html.span("1"), "2"}`: `<div class="c"><span>1</span>2</div>`,
		`html.text("<")`:                             `&lt;`,
	}
	for expr, want := range cases {
		if got := render(t, L, expr); got != want {
			t.Errorf("%s\n got %s\nwant %s", expr, got, want)
		}
	}
}

func TestHTMLPage(t *testing.T) {
	L := newState(t)
	got := render(t, L, `html.page{ title = "A & B", lang = "pt-BR", head = { html.link{rel = "stylesheet", href = "/s.css"} }, html.p("hi") }`)
	for _, want := range []string{
		"<!DOCTYPE html>",
		`<html lang="pt-BR">`,
		`<meta charset="utf-8">`,
		"<title>A &amp; B</title>",
		`<link href="/s.css" rel="stylesheet">`,
		"<body><p>hi</p></body></html>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("page missing %q in:\n%s", want, got)
		}
	}
}

func TestHTMLRejectsUnsafeConstructs(t *testing.T) {
	L := newState(t)
	cases := []struct{ code, want string }{
		{`return html.a({href = "javascript:alert(1)"}, "x")`, "disallowed scheme"},
		{`return html.a({href = " JaVa\tScript:alert(1)"}, "x")`, "disallowed scheme"},
		{`return html.a({href = "data:text/html,<script>"}, "x")`, "disallowed scheme"},
		{`return html.img({src = "vbscript:x"})`, "disallowed scheme"},
		{`return html.div({onclick = "x()"})`, "event-handler"},
		{`return html.div({OnMouseOver = "x()"})`, "event-handler"},
		{`return html.iframe({srcdoc = "<script>"})`, "not allowed"},
		{`return html.div({["a b"] = "x"})`, "invalid attribute name"},
		{`return html.div({["x\"y"] = "x"})`, "invalid attribute name"},
		{`return html.script("alert(1)")`, "html.raw"},
		{`return html.style("a{}")`, "html.raw"},
		{`return html.br("x")`, "void element"},
		{`return html.blink("x")`, "not a known element"},
		{`return html.p("a" .. html.p("b"))`, "cannot be concatenated"},
		{`return html.p({class = "x"}, {id = "nested"})`, ""}, // second table is merged: allowed
		{`return html.p({ {id = "nested"} })`, "plain lists"},
		{`return html.p(true)`, "boolean"},
		{`return html.p(function() end)`, "cannot use a function"},
		{`html.custom = 1`, "read-only"},
		{`return html.page{ bogus = 1 }`, "unknown option"},
		{`return html.page{ lang = "en\"><script>" }`, "lang must be"},
	}
	for _, tc := range cases {
		if tc.want == "" {
			if err := L.DoString(tc.code); err != nil {
				t.Errorf("%s: unexpected error %v", tc.code, err)
			}
			continue
		}
		mustFail(t, L, tc.code, tc.want)
	}
}

func TestHTMLAllowsSafeURLs(t *testing.T) {
	L := newState(t)
	for _, href := range []string{"/a:b", "//cdn.example/x", "mailto:a@b.c", "tel:+15551234", "https://x.example/?q=a:b", "#frag", "page.html", ""} {
		code := `return html.a({href = [==[` + href + `]==]}, "x")`
		if err := L.DoString(code); err != nil {
			t.Errorf("href %q rejected: %v", href, err)
		}
	}
}

func TestHTMLCyclicChildrenAreRejected(t *testing.T) {
	L := newState(t)
	mustFail(t, L, `local t = {}; t[1] = t; return html.div(t)`, "nested too deeply")
}

func TestHTMLNodeToString(t *testing.T) {
	L := newState(t)
	if got := eval(t, L, `tostring(html.b("x"))`); got.String() != "<b>x</b>" {
		t.Errorf("tostring = %s", got)
	}
}
