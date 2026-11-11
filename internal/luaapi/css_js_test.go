package luaapi_test

import "testing"

func TestCSSBuilders(t *testing.T) {
	L := newState(t)
	cases := map[string]string{
		`css.rule("body", {color = "red", margin = 0})`:                         "body{color:red;margin:0;}\n",
		`css.rule("p", {opacity = 0.5, ["z-index"] = 3})`:                       "p{opacity:0.5;z-index:3;}\n",
		`css.rule("a", { {"color", "red"}, {"color", "blue"} })`:                "a{color:red;color:blue;}\n",
		`css.rule(".a > .b, a[href^='http']", {["--gap"] = "4px"})`:             ".a > .b, a[href^='http']{--gap:4px;}\n",
		`css.rule("p", {["font-family"] = '"Helvetica Neue", sans-serif'})`:     "p{font-family:\"Helvetica Neue\", sans-serif;}\n",
		`css.rule("div", {["background-image"] = "url(/img/a.png)"})`:           "div{background-image:url(/img/a.png);}\n",
		`css.media("(min-width: 600px)", css.rule("p", {color = "red"}))`:       "@media (min-width: 600px){p{color:red;}\n}\n",
		`css.sheet(css.rule("a", {color = "red"}), {css.rule("b", {top = 0})})`: "a{color:red;}\nb{top:0;}\n",
		`css.sheet()`:                  "",
		`css.raw("a { color: red; }")`: "a { color: red; }",
		`html.style(css.sheet(css.rule("body", {color = "red"})))`: "<style>body{color:red;}\n</style>",
		`html.script(js.raw("a()"))`:                               "<script>a()</script>",
		`html.style(html.raw("a{}"))`:                              "<style>a{}</style>",
		`html.style(css.raw("a{}"))`:                               "<style>a{}</style>",
	}
	for expr, want := range cases {
		if got := render(t, L, expr); got != want {
			t.Errorf("%s\n got %q\nwant %q", expr, got, want)
		}
	}
}

func TestCSSRejectsUnsafeInput(t *testing.T) {
	L := newState(t)
	cases := []struct{ code, want string }{
		{`return css.rule("a{}", {color = "red"})`, "not allowed"},
		{`return css.rule("a, b{x", {color = "red"})`, "not allowed"},
		{`return css.rule("a /* x */", {color = "red"})`, "not allowed"},
		{`return css.rule("@import 'x'", {color = "red"})`, "not allowed"},
		{`return css.rule("", {color = "red"})`, "bytes long"},
		{`return css.rule("a", {color = "red;} body{display:none"})`, "not allowed"},
		{`return css.rule("a", {color = "red}"})`, "not allowed"},
		{`return css.rule("a", {color = "</style><script>x()</script>"})`, "not allowed"},
		{`return css.rule("a", {color = "red\\41"})`, "not allowed"},
		{`return css.rule("a", {color = "red\nblue"})`, "control character"},
		{`return css.rule("a", {width = "expression(alert(1))"})`, "not allowed"},
		{`return css.rule("a", {background = "url(javascript:alert(1))"})`, "not allowed"},
		{`return css.rule("a", {background = 'url("data:text/html,x")'})`, "disallowed scheme"},
		{`return css.rule("a", {background = "url(/x"})`, "unbalanced"},
		{`return css.rule("a", {content = '"abc'})`, "unbalanced quotes"},
		{`return css.rule("a", {color = true})`, "string or number"},
		{`return css.rule("a", {opacity = 0/0})`, "finite"},
		{`return css.rule("a", {["color:red;x"] = "1"})`, "invalid property"},
		{`return css.rule("a", {["behavior"] = "url(x.htc)"})`, "not allowed"},
		{`return css.rule("a", {["-moz-binding"] = "x"})`, "not allowed"},
		{`return css.rule("a", {})`, "at least one declaration"},
		{`return css.rule("a", { "color" })`, "pairs"},
		{`return css.media("(min-width: 1px){} a", css.rule("p", {color = "red"}))`, "not allowed"},
		{`return css.media("print")`, "at least one rule"},
		{`return css.sheet("a{}")`, "expected a css value"},
		{`return css.sheet(html.raw("a{}"))`, "expected a css value"},
		{`return css.sheet(js.raw("a()"))`, "expected a css value"},
		{`return css.sheet({a = css.rule("p", {color = "red"})})`, "plain lists"},
		{`return css.raw("a{}</STYLE><script>")`, "</style"},
		{`css.custom = 1`, "read-only"},
	}
	for _, tc := range cases {
		mustFail(t, L, tc.code, tc.want)
	}
}

func TestCSSAndJSValuesStayInTheirElements(t *testing.T) {
	L := newState(t)
	cases := []struct{ code, want string }{
		{`return html.div(css.rule("a", {color = "red"}))`, "only be children"},
		{`return html.div(js.raw("a()"))`, "only be children"},
		{`return html.fragment(css.raw("a{}"))`, "only be children"},
		{`return html.page{ css.raw("a{}") }`, "only be children"},
		{`return html.page{ head = { js.raw("a()") }, html.p("x") }`, "only be children"},
		{`return html.script(css.rule("a", {color = "red"}))`, "cannot contain css"},
		{`return html.style(js.raw("a()"))`, "cannot contain js"},
		{`return html.style("a{}")`, "html.raw"},
		{`return html.script("a()")`, "html.raw"},
	}
	for _, tc := range cases {
		mustFail(t, L, tc.code, tc.want)
	}
}

func TestJSBuilders(t *testing.T) {
	L := newState(t)
	cases := map[string]string{
		`js.raw("run();")`:                                           "run();",
		`js.data({a = "</script><script>alert(1)"})`:                 `{"a":"\u003c/script\u003e\u003cscript\u003ealert(1)"}`,
		`js.data("a&b")`:                                             `"a\u0026b"`,
		"js.data(\"a\\226\\128\\168b\")":                             `"a\u2028b"`,
		`js.data(nil)`:                                               `null`,
		`js.data({1, 2, 3})`:                                         `[1,2,3]`,
		`js.assign("config", {n = 1})`:                               "const config = {\"n\":1};\n",
		`js.assign("window.cfg", {1, 2})`:                            "window.cfg = [1,2];\n",
		`js.block(js.raw("a()"), js.raw("b()"))`:                     "a()\nb()",
		`js.block({js.raw("a()"), js.raw("b()")})`:                   "a()\nb()",
		`html.script(js.assign("x", "hi"))`:                          "<script>const x = \"hi\";\n</script>",
		`html.script(js.assign("d", "</script>"), js.raw("go(d);"))`: "<script>const d = \"\\u003c/script\\u003e\";\ngo(d);</script>",
	}
	for expr, want := range cases {
		if got := render(t, L, expr); got != want {
			t.Errorf("%s\n got %q\nwant %q", expr, got, want)
		}
	}
}

func TestJSRejectsUnsafeInput(t *testing.T) {
	L := newState(t)
	cases := []struct{ code, want string }{
		{`return js.assign("a b", 1)`, "valid identifier"},
		{`return js.assign("1x", 1)`, "valid identifier"},
		{`return js.assign("a;alert(1)//", 1)`, "valid identifier"},
		{`return js.assign("a.", 1)`, "valid identifier"},
		{`return js.assign("", 1)`, "valid identifier"},
		{`return js.raw("x</script>")`, "</script"},
		{`return js.raw("x</SCRIPT >")`, "</script"},
		{`return js.raw("<!-- x")`, "<!--"},
		{`return js.data(function() end)`, "js.data"},
		{`return js.data(0/0)`, "js.data"},
		{`return js.assign("x", function() end)`, "js.assign"},
		{`return js.block("a()")`, "expected a js value"},
		{`return js.block(css.raw("a{}"))`, "expected a js value"},
		{`return js.block(html.raw("a()"))`, "expected a js value"},
		{`js.custom = 1`, "read-only"},
	}
	for _, tc := range cases {
		mustFail(t, L, tc.code, tc.want)
	}
}
