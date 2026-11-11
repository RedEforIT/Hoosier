package luaapi

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	lua "github.com/yuin/gopher-lua"
)

// The css and js modules produce "code values": raw nodes tagged with the
// language they hold (node.origin). html.style accepts only css values and
// html.script only js values (or html.raw, as before), and a code value cannot
// be used as a child of any other element. That keeps stylesheet text out of
// the page body and script text out of <style>.
//
// css values are built from validated pieces: selectors, property names and
// values are checked, so data can be put into a declaration without being able
// to close the rule, start a new one or break out of the <style> element.
// css.raw is the explicit escape hatch for anything the builders refuse.

const (
	originCSS = "css"
	originJS  = "js"

	maxCSSPiece = 2000 // bytes per selector, value or media query
	maxCSSDecls = 500  // declarations per rule
)

var (
	cssPropRE     = regexp.MustCompile(`^-{0,2}[A-Za-z][A-Za-z0-9-]*$`)
	cssSelectorRE = regexp.MustCompile(`^[A-Za-z0-9\s.#:,>+~*\[\]="'()_^$|%-]+$`)
	cssMediaRE    = regexp.MustCompile(`^[A-Za-z0-9\s.,:()_/>=-]+$`)
)

var cssBannedProps = setOf("behavior", "-moz-binding")

var cssBannedValueParts = []string{"expression(", "@import", "javascript:", "vbscript:"}

func newCodeNode(L *lua.LState, origin, text string) *lua.LUserData {
	return newNode(L, &node{kind: kindRaw, origin: origin, text: text})
}

// forbidCode refuses css and js values among the children of elements that
// are not <style> or <script>.
func forbidCode(L *lua.LState, who string, children []*node) {
	for _, c := range children {
		if c.kind == kindRaw && c.origin != "" {
			L.RaiseError("%s: css and js values can only be children of html.style and html.script", who)
		}
	}
}

// collectCode gathers the text of code values of one language from v, which
// may be a code value or a plain list of them. nil is skipped.
func collectCode(L *lua.LState, v lua.LValue, origin string, depth int, out *[]string) {
	if depth > maxNestingDepth {
		L.RaiseError("%s: lists nested too deeply (cyclic table?)", origin)
	}
	switch val := v.(type) {
	case *lua.LNilType:
	case *lua.LUserData:
		n, ok := val.Value.(*node)
		if !ok || n.kind != kindRaw || n.origin != origin {
			L.RaiseError("%s: expected a %s value (for example from %s.raw), got something else", origin, origin, origin)
		}
		*out = append(*out, n.text)
	case *lua.LTable:
		n := val.Len()
		for j := 1; j <= n; j++ {
			collectCode(L, val.RawGetInt(j), origin, depth+1, out)
		}
		val.ForEach(func(k, _ lua.LValue) {
			num, ok := k.(lua.LNumber)
			if !ok || float64(num) != math.Trunc(float64(num)) || num < 1 || int(num) > n {
				L.RaiseError("%s: tables of %s values must be plain lists", origin, origin)
			}
		})
	default:
		L.RaiseError("%s: expected a %s value, got %s", origin, origin, v.Type())
	}
}

// cssCheckText applies the checks every piece of generated CSS must pass.
func cssCheckText(L *lua.LState, what, s string) {
	if s == "" || len(s) > maxCSSPiece {
		L.RaiseError("css: %s must be 1 to %d bytes long", what, maxCSSPiece)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			L.RaiseError("css: %s contains a control character", what)
		}
	}
	if strings.ContainsAny(s, "{};<\\") || strings.Contains(s, "/*") {
		L.RaiseError("css: %s contains a character that is not allowed ({ } ; < \\ or a comment); use css.raw if you really need it", what)
	}
	if strings.Count(s, `"`)%2 != 0 || strings.Count(s, "'")%2 != 0 {
		L.RaiseError("css: %s has unbalanced quotes", what)
	}
	if strings.Count(s, "(") != strings.Count(s, ")") {
		L.RaiseError("css: %s has unbalanced parentheses", what)
	}
}

func cssCheckSelector(L *lua.LState, sel string) {
	cssCheckText(L, "selector", sel)
	if !cssSelectorRE.MatchString(sel) {
		L.RaiseError("css: selector %q is not allowed", sel)
	}
}

func cssCheckProp(L *lua.LState, name string) {
	if !cssPropRE.MatchString(name) {
		L.RaiseError("css: invalid property name %q", name)
	}
	if cssBannedProps[strings.ToLower(name)] {
		L.RaiseError("css: property %q is not allowed", name)
	}
}

func cssCheckValue(L *lua.LState, prop, s string) {
	cssCheckText(L, "value of "+prop, s)
	low := strings.ToLower(s)
	for _, bad := range cssBannedValueParts {
		if strings.Contains(low, bad) {
			L.RaiseError("css: value of %q is not allowed (it contains %q)", prop, bad)
		}
	}
	rest := low
	for {
		i := strings.Index(rest, "url(")
		if i < 0 {
			break
		}
		rest = rest[i+len("url("):]
		j := strings.Index(rest, ")")
		if j < 0 {
			L.RaiseError("css: value of %q has an unterminated url()", prop)
		}
		inner := strings.Trim(strings.TrimSpace(rest[:j]), `"'`)
		if !safeURL(inner) {
			L.RaiseError("css: value of %q has a url() with a disallowed scheme (same rules as href); use css.raw if you really need it", prop)
		}
		rest = rest[j+1:]
	}
}

func cssValueString(L *lua.LState, prop string, v lua.LValue) string {
	var s string
	switch val := v.(type) {
	case lua.LString:
		s = string(val)
	case lua.LNumber:
		f := float64(val)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			L.RaiseError("css: value of %q must be a finite number", prop)
		}
		s = strconv.FormatFloat(f, 'f', -1, 64)
	default:
		L.RaiseError("css: value of %q must be a string or number, got %s", prop, v.Type())
	}
	cssCheckValue(L, prop, s)
	return s
}

// cssDecls renders a declaration table. Array entries are {property, value}
// pairs and keep their order (use them when order matters, such as fallback
// values); string keys are added afterwards, sorted by name.
func cssDecls(L *lua.LState, tbl *lua.LTable) string {
	var b strings.Builder
	count := 0
	add := func(prop string, v lua.LValue) {
		count++
		if count > maxCSSDecls {
			L.RaiseError("css: a rule may have at most %d declarations", maxCSSDecls)
		}
		cssCheckProp(L, prop)
		b.WriteString(prop)
		b.WriteByte(':')
		b.WriteString(cssValueString(L, prop, v))
		b.WriteByte(';')
	}

	n := tbl.Len()
	for i := 1; i <= n; i++ {
		pair, ok := tbl.RawGetInt(i).(*lua.LTable)
		if !ok || pair.Len() != 2 {
			L.RaiseError("css: array entries must be {property, value} pairs")
		}
		name, ok := pair.RawGetInt(1).(lua.LString)
		if !ok {
			L.RaiseError("css: the property name in a {property, value} pair must be a string")
		}
		add(string(name), pair.RawGetInt(2))
	}

	var names []string
	tbl.ForEach(func(k, _ lua.LValue) {
		switch key := k.(type) {
		case lua.LString:
			names = append(names, string(key))
		case lua.LNumber:
			f := float64(key)
			if f != math.Trunc(f) || f < 1 || f > float64(n) {
				L.RaiseError("css: declaration table has a non-sequential numeric key %v", f)
			}
		default:
			L.RaiseError("css: unsupported key of type %s in a declaration table", k.Type())
		}
	})
	sort.Strings(names)
	for _, name := range names {
		add(name, tbl.RawGetString(name))
	}

	if count == 0 {
		L.RaiseError("css: a rule needs at least one declaration")
	}
	return b.String()
}

func cssRule(L *lua.LState) int {
	sel := L.CheckString(1)
	decls := L.CheckTable(2)
	cssCheckSelector(L, sel)
	text := sel + "{" + cssDecls(L, decls) + "}\n"
	L.Push(newCodeNode(L, originCSS, text))
	return 1
}

func cssMedia(L *lua.LState) int {
	q := L.CheckString(1)
	cssCheckText(L, "media query", q)
	if !cssMediaRE.MatchString(q) {
		L.RaiseError("css: media query %q is not allowed", q)
	}
	var parts []string
	for i := 2; i <= L.GetTop(); i++ {
		collectCode(L, L.Get(i), originCSS, 0, &parts)
	}
	if len(parts) == 0 {
		L.RaiseError("css.media: needs at least one rule")
	}
	L.Push(newCodeNode(L, originCSS, "@media "+q+"{"+strings.Join(parts, "")+"}\n"))
	return 1
}

func cssSheet(L *lua.LState) int {
	var parts []string
	for i := 1; i <= L.GetTop(); i++ {
		collectCode(L, L.Get(i), originCSS, 0, &parts)
	}
	L.Push(newCodeNode(L, originCSS, strings.Join(parts, "")))
	return 1
}

func cssRaw(L *lua.LState) int {
	s := L.CheckString(1)
	if strings.Contains(strings.ToLower(s), "</style") {
		L.RaiseError("css.raw: text may not contain \"</style\" (it would end the style element)")
	}
	L.Push(newCodeNode(L, originCSS, s))
	return 1
}

// installLocked registers a read-only module table as a global.
func installLocked(L *lua.LState, name string, fns map[string]lua.LGFunction) {
	mod := L.NewTable()
	L.SetFuncs(mod, fns)
	meta := L.NewTable()
	meta.RawSetString("__newindex", L.NewFunction(func(L *lua.LState) int {
		L.RaiseError("the %s module is read-only", name)
		return 0
	}))
	meta.RawSetString("__metatable", lua.LString("locked"))
	L.SetMetatable(mod, meta)
	L.SetGlobal(name, mod)
}

func installCSS(L *lua.LState) {
	installLocked(L, "css", map[string]lua.LGFunction{
		"raw":   cssRaw,
		"rule":  cssRule,
		"media": cssMedia,
		"sheet": cssSheet,
	})
}
