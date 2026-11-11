package luaapi

import (
	"regexp"
	"strings"

	lua "github.com/yuin/gopher-lua"
)

// The js module builds script text for html.script. js.data and js.assign are
// the safe way to hand application data to a script: the value is encoded as
// JSON, and the characters that could end the <script> element or confuse the
// HTML parser (< > &) and the two line separators that older JavaScript
// treats as newlines are written as \u escapes. js.raw is the explicit escape
// hatch for source text.

var jsIdentRE = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*(\.[A-Za-z_$][A-Za-z0-9_$]*)*$`)

// encoding/json already escapes these; doing it again is cheap insurance in
// case that ever changes.
var jsEscaper = strings.NewReplacer(
	"<", `\u003c`,
	">", `\u003e`,
	"&", `\u0026`,
	"\u2028", `\u2028`,
	"\u2029", `\u2029`,
)

func jsEncode(L *lua.LState, who string, v lua.LValue) string {
	b, err := encodeJSON(v)
	if err != nil {
		L.RaiseError("%s: %v", who, err)
	}
	return jsEscaper.Replace(string(b))
}

func jsRaw(L *lua.LState) int {
	s := L.CheckString(1)
	low := strings.ToLower(s)
	if strings.Contains(low, "</script") || strings.Contains(low, "<!--") {
		L.RaiseError("js.raw: text may not contain \"</script\" or \"<!--\" (they interfere with the script element)")
	}
	L.Push(newCodeNode(L, originJS, s))
	return 1
}

// jsData(v) is a JavaScript expression holding v. Use it inside js.raw-free
// code through js.assign; on its own it is only an expression.
func jsData(L *lua.LState) int {
	L.Push(newCodeNode(L, originJS, jsEncode(L, "js.data", L.Get(1))))
	return 1
}

// jsAssign(name, v) defines a variable: `const name = <json>;`, or an
// assignment when name is dotted (for example "window.config").
func jsAssign(L *lua.LState) int {
	name := L.CheckString(1)
	if !jsIdentRE.MatchString(name) {
		L.ArgError(1, "must be a valid identifier, optionally dotted (for example config or window.config)")
	}
	value := jsEncode(L, "js.assign", L.Get(2))
	var text string
	if strings.Contains(name, ".") {
		text = name + " = " + value + ";\n"
	} else {
		text = "const " + name + " = " + value + ";\n"
	}
	L.Push(newCodeNode(L, originJS, text))
	return 1
}

// jsBlock joins js values, one per line.
func jsBlock(L *lua.LState) int {
	var parts []string
	for i := 1; i <= L.GetTop(); i++ {
		collectCode(L, L.Get(i), originJS, 0, &parts)
	}
	L.Push(newCodeNode(L, originJS, strings.Join(parts, "\n")))
	return 1
}

func installJS(L *lua.LState) {
	installLocked(L, "js", map[string]lua.LGFunction{
		"raw":    jsRaw,
		"data":   jsData,
		"assign": jsAssign,
		"block":  jsBlock,
	})
}
