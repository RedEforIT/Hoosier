package luaapi

import (
	"bytes"
	gohtml "html"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"

	lua "github.com/yuin/gopher-lua"
)

// The html module builds an immutable node tree in Go. Text and attribute
// values are escaped at render time, so Lua code never concatenates HTML.
//
// Escape hatches are explicit and greppable: html.raw(...). Content of
// <script> and <style> can only be given with html.raw because text cannot be
// escaped safely in those contexts.

const (
	nodeTypeName    = "hoosier.html.node"
	maxNestingDepth = 64
)

type nodeKind uint8

const (
	kindElement nodeKind = iota
	kindText
	kindRaw
	kindFragment
	kindPage
)

type attr struct {
	name    string
	value   string
	boolean bool
}

type node struct {
	kind     nodeKind
	tag      string
	attrs    []attr
	children []*node
	text     string // kindText, kindRaw
	origin   string // kindRaw: "" for html.raw, "css" or "js" for code values
	title    string // kindPage
	lang     string // kindPage
	head     []*node
	body     []attr // kindPage: attributes of <body>
}

var elements = setOf(
	"a", "abbr", "address", "area", "article", "aside", "audio", "b", "base", "bdi", "bdo",
	"blockquote", "body", "br", "button", "canvas", "caption", "cite", "code", "col", "colgroup",
	"data", "datalist", "dd", "del", "details", "dfn", "dialog", "div", "dl", "dt", "em",
	"fieldset", "figcaption", "figure", "footer", "form", "h1", "h2", "h3", "h4", "h5", "h6",
	"head", "header", "hgroup", "hr", "html", "i", "iframe", "img", "input", "ins", "kbd",
	"label", "legend", "li", "link", "main", "map", "mark", "menu", "meta", "meter", "nav",
	"noscript", "ol", "optgroup", "option", "output", "p", "picture", "pre", "progress", "q",
	"rp", "rt", "ruby", "s", "samp", "script", "section", "select", "slot", "small", "source",
	"span", "strong", "style", "sub", "summary", "sup", "table", "tbody", "td", "template",
	"textarea", "tfoot", "th", "thead", "time", "title", "tr", "track", "u", "ul", "var",
	"video", "wbr",
)

var voidElements = setOf(
	"area", "base", "br", "col", "hr", "img", "input", "link", "meta", "source", "track", "wbr",
)

// URL-valued attributes are checked against an allowlist of schemes.
var urlAttrs = setOf("href", "src", "action", "formaction", "cite", "poster")

var forbiddenAttrs = map[string]string{
	"srcdoc": "it injects a whole HTML document; use html.raw if you really need it",
	"srcset": "its URL list is not validated; use html.raw if you really need it",
}

var (
	attrNameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_:.-]*$`)
	langRE     = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)
)

func setOf(items ...string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, s := range items {
		m[s] = true
	}
	return m
}

// safeURL allows relative URLs and the schemes http, https, mailto and tel.
// It strips characters browsers ignore inside URLs before looking at the
// scheme, so "java\tscript:" is still recognised.
func safeURL(s string) bool {
	var b strings.Builder
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	t := strings.ToLower(b.String())
	i := strings.IndexAny(t, ":/?#")
	if i < 0 || t[i] != ':' {
		return true // relative reference
	}
	switch t[:i] {
	case "http", "https", "mailto", "tel":
		return true
	}
	return false
}

func writeAttrs(b *bytes.Buffer, attrs []attr) {
	for _, a := range attrs {
		b.WriteByte(' ')
		b.WriteString(a.name)
		if !a.boolean {
			b.WriteString(`="`)
			b.WriteString(gohtml.EscapeString(a.value))
			b.WriteByte('"')
		}
	}
}

func (n *node) render(b *bytes.Buffer) {
	switch n.kind {
	case kindText:
		b.WriteString(gohtml.EscapeString(n.text))
	case kindRaw:
		b.WriteString(n.text)
	case kindFragment:
		for _, c := range n.children {
			c.render(b)
		}
	case kindElement:
		b.WriteByte('<')
		b.WriteString(n.tag)
		writeAttrs(b, n.attrs)
		b.WriteByte('>')
		if voidElements[n.tag] {
			return
		}
		for _, c := range n.children {
			c.render(b)
		}
		b.WriteString("</")
		b.WriteString(n.tag)
		b.WriteByte('>')
	case kindPage:
		b.WriteString("<!DOCTYPE html>\n<html lang=\"")
		b.WriteString(gohtml.EscapeString(n.lang))
		b.WriteString(`"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">`)
		if n.title != "" {
			b.WriteString("<title>")
			b.WriteString(gohtml.EscapeString(n.title))
			b.WriteString("</title>")
		}
		for _, c := range n.head {
			c.render(b)
		}
		b.WriteString("</head><body")
		writeAttrs(b, n.body)
		b.WriteByte('>')
		for _, c := range n.children {
			c.render(b)
		}
		b.WriteString("</body></html>")
	}
}

// RenderHTML renders v if it is an html node userdata.
func RenderHTML(v lua.LValue) ([]byte, bool) {
	ud, ok := v.(*lua.LUserData)
	if !ok {
		return nil, false
	}
	n, ok := ud.Value.(*node)
	if !ok {
		return nil, false
	}
	var b bytes.Buffer
	n.render(&b)
	return b.Bytes(), true
}

func newNode(L *lua.LState, n *node) *lua.LUserData {
	ud := L.NewUserData()
	ud.Value = n
	L.SetMetatable(ud, L.GetTypeMetatable(nodeTypeName))
	return ud
}

func checkAttrName(L *lua.LState, name string) {
	lower := strings.ToLower(name)
	if !attrNameRE.MatchString(name) {
		L.RaiseError("html: invalid attribute name %q", name)
	}
	if strings.HasPrefix(lower, "on") {
		L.RaiseError("html: event-handler attribute %q is not allowed; attach handlers from a script file instead", name)
	}
	if why, bad := forbiddenAttrs[lower]; bad {
		L.RaiseError("html: attribute %q is not allowed: %s", name, why)
	}
}

type parsedArgs struct {
	attrs    map[string]lua.LValue
	children []*node
}

// parseArgs reads constructor arguments starting at stack index first.
// Each table argument contributes its array part as children and its string
// keys as attributes; any other argument is a child.
func parseArgs(L *lua.LState, first int) *parsedArgs {
	p := &parsedArgs{} // attrs stays nil until an attribute shows up (reads of a nil map are fine)
	top := L.GetTop()
	for i := first; i <= top; i++ {
		v := L.Get(i)
		tbl, ok := v.(*lua.LTable)
		if !ok {
			appendChild(L, &p.children, v, 0)
			continue
		}
		n := tbl.Len()
		for j := 1; j <= n; j++ {
			appendChild(L, &p.children, tbl.RawGetInt(j), 1)
		}
		tbl.ForEach(func(k, val lua.LValue) {
			switch key := k.(type) {
			case lua.LString:
				if p.attrs == nil {
					p.attrs = make(map[string]lua.LValue, 4)
				}
				p.attrs[string(key)] = val
			case lua.LNumber:
				f := float64(key)
				if f != math.Trunc(f) || f < 1 || f > float64(n) {
					L.RaiseError("html: table has a non-sequential numeric key %v (a nil inside a list?)", f)
				}
			default:
				L.RaiseError("html: unsupported table key of type %s", k.Type())
			}
		})
	}
	return p
}

func appendChild(L *lua.LState, dst *[]*node, v lua.LValue, depth int) {
	if depth > maxNestingDepth {
		L.RaiseError("html: children nested too deeply (cyclic table?)")
	}
	switch val := v.(type) {
	case *lua.LNilType:
		// skipped, so `cond and html.p("x") or nil` works
	case lua.LBool:
		if bool(val) {
			L.RaiseError("html: unexpected boolean child true")
		}
	case lua.LString:
		*dst = append(*dst, &node{kind: kindText, text: string(val)})
	case lua.LNumber:
		*dst = append(*dst, &node{kind: kindText, text: val.String()})
	case *lua.LUserData:
		n, ok := val.Value.(*node)
		if !ok || n.kind == kindPage {
			L.RaiseError("html: cannot use that value as a child")
		}
		*dst = append(*dst, n)
	case *lua.LTable:
		n := val.Len()
		for j := 1; j <= n; j++ {
			appendChild(L, dst, val.RawGetInt(j), depth+1)
		}
		val.ForEach(func(k, _ lua.LValue) {
			num, ok := k.(lua.LNumber)
			if !ok || float64(num) != math.Trunc(float64(num)) || num < 1 || int(num) > n {
				L.RaiseError("html: nested tables may only be plain lists of children; attributes belong in the element's own table")
			}
		})
	default:
		L.RaiseError("html: cannot use a %s as a child", v.Type())
	}
}

func buildAttrs(L *lua.LState, m map[string]lua.LValue) []attr {
	if len(m) == 0 {
		return nil
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names) // deterministic output
	out := make([]attr, 0, len(names))
	for _, name := range names {
		checkAttrName(L, name)
		var s string
		switch v := m[name].(type) {
		case lua.LBool:
			if bool(v) {
				out = append(out, attr{name: name, boolean: true})
			}
			continue
		case lua.LString:
			s = string(v)
		case lua.LNumber:
			s = v.String()
		default:
			L.RaiseError("html: attribute %q must be a string, number or boolean, got %s", name, v.Type())
		}
		if urlAttrs[strings.ToLower(name)] && !safeURL(s) {
			L.RaiseError("html: attribute %q has a URL with a disallowed scheme (allowed: http, https, mailto, tel, relative)", name)
		}
		out = append(out, attr{name: name, value: s})
	}
	return out
}

func makeElement(tag string) lua.LGFunction {
	return func(L *lua.LState) int {
		args := parseArgs(L, 1)
		n := &node{kind: kindElement, tag: tag, children: args.children}
		n.attrs = buildAttrs(L, args.attrs)
		if voidElements[tag] && len(n.children) > 0 {
			L.RaiseError("html.%s is a void element and cannot have children", tag)
		}
		switch tag {
		case "script", "style":
			own := originJS
			if tag == "style" {
				own = originCSS
			}
			for _, c := range n.children {
				if c.kind != kindRaw {
					L.RaiseError("html.%s content must be given with html.raw(...) or a %s value; text cannot be escaped safely inside <%s>", tag, own, tag)
				}
				if c.origin != "" && c.origin != own {
					L.RaiseError("html.%s cannot contain %s code", tag, c.origin)
				}
			}
		default:
			forbidCode(L, "html."+tag, n.children)
		}
		L.Push(newNode(L, n))
		return 1
	}
}

func htmlRaw(L *lua.LState) int {
	L.Push(newNode(L, &node{kind: kindRaw, text: L.CheckString(1)}))
	return 1
}

func htmlText(L *lua.LState) int {
	L.Push(newNode(L, &node{kind: kindText, text: L.CheckString(1)}))
	return 1
}

func htmlFragment(L *lua.LState) int {
	args := parseArgs(L, 1)
	if len(args.attrs) > 0 {
		L.RaiseError("html.fragment does not take attributes")
	}
	forbidCode(L, "html.fragment", args.children)
	L.Push(newNode(L, &node{kind: kindFragment, children: args.children}))
	return 1
}

func htmlPage(L *lua.LState) int {
	args := parseArgs(L, 1)
	n := &node{kind: kindPage, children: args.children, lang: "en"}
	for k, v := range args.attrs {
		switch k {
		case "title":
			s, ok := v.(lua.LString)
			if !ok {
				L.RaiseError("html.page: title must be a string")
			}
			n.title = string(s)
		case "lang":
			s, ok := v.(lua.LString)
			if !ok || !langRE.MatchString(string(s)) {
				L.RaiseError("html.page: lang must be a language tag such as \"en\" or \"pt-BR\"")
			}
			n.lang = string(s)
		case "head":
			appendChild(L, &n.head, v, 0)
		case "body":
			tbl, ok := v.(*lua.LTable)
			if !ok {
				L.RaiseError("html.page: body must be a table of attributes")
			}
			m := map[string]lua.LValue{}
			tbl.ForEach(func(bk, bv lua.LValue) {
				name, ok := bk.(lua.LString)
				if !ok {
					L.RaiseError("html.page: body takes attributes only (string keys); put content in the page's own list")
				}
				m[string(name)] = bv
			})
			n.body = buildAttrs(L, m)
		default:
			L.RaiseError("html.page: unknown option %q (expected title, lang, head, body)", k)
		}
	}
	forbidCode(L, "html.page", n.children)
	forbidCode(L, "html.page", n.head)
	L.Push(newNode(L, n))
	return 1
}

// htmlClasses joins class names: strings (split on whitespace), lists of
// them, and tables whose string keys are included when their value is truthy.
// Duplicates are dropped. Within one table the list part comes first, then the
// keys in sorted order. It returns nil when there is nothing to join, so that
// `class = html.classes(...)` leaves the attribute out instead of writing
// class="".
func htmlClasses(L *lua.LState) int {
	// A class list is short, so a linear scan for duplicates beats allocating a
	// set on every call.
	var out []string
	add := func(s string) {
		for _, tok := range strings.Fields(s) {
			if !slices.Contains(out, tok) {
				out = append(out, tok)
			}
		}
	}
	var walk func(v lua.LValue, depth int)
	walk = func(v lua.LValue, depth int) {
		if depth > maxNestingDepth {
			L.RaiseError("html.classes: tables nested too deeply (cyclic table?)")
		}
		switch val := v.(type) {
		case *lua.LNilType:
			// skipped, so `cond and "x"` works
		case lua.LBool:
			if bool(val) {
				L.RaiseError("html.classes: unexpected boolean true")
			}
		case lua.LString:
			add(string(val))
		case *lua.LTable:
			n := val.Len()
			for i := 1; i <= n; i++ {
				walk(val.RawGetInt(i), depth+1)
			}
			var names []string
			val.ForEach(func(k, x lua.LValue) {
				switch key := k.(type) {
				case lua.LString:
					if lua.LVAsBool(x) {
						names = append(names, string(key))
					}
				case lua.LNumber:
					f := float64(key)
					if f != math.Trunc(f) || f < 1 || f > float64(n) {
						L.RaiseError("html.classes: table has a non-sequential numeric key %v", f)
					}
				default:
					L.RaiseError("html.classes: unsupported table key of type %s", k.Type())
				}
			})
			sort.Strings(names)
			for _, name := range names {
				add(name)
			}
		default:
			L.RaiseError("html.classes: cannot use a %s", v.Type())
		}
	}
	top := L.GetTop()
	for i := 1; i <= top; i++ {
		walk(L.Get(i), 0)
	}
	if len(out) == 0 {
		L.Push(lua.LNil)
	} else {
		L.Push(lua.LString(strings.Join(out, " ")))
	}
	return 1
}

// htmlEach calls fn(item, index) for every element of a list and returns the
// results as one fragment. Results follow the usual child rules: strings are
// escaped, nil is skipped, nodes and plain lists of children are kept.
func htmlEach(L *lua.LState) int {
	list := L.CheckTable(1)
	fn := L.CheckFunction(2)
	n := list.Len()
	children := make([]*node, 0, n) // at least one child per item in the common case
	for i := 1; i <= n; i++ {
		L.Push(fn)
		L.Push(list.RawGetInt(i))
		L.Push(lua.LNumber(i))
		L.Call(2, 1)
		ret := L.Get(-1)
		L.Pop(1)
		appendChild(L, &children, ret, 0)
	}
	forbidCode(L, "html.each", children)
	L.Push(newNode(L, &node{kind: kindFragment, children: children}))
	return 1
}

func installHTML(L *lua.LState) {
	nodeMeta := L.NewTypeMetatable(nodeTypeName)
	nodeMeta.RawSetString("__tostring", L.NewFunction(func(L *lua.LState) int {
		out, ok := RenderHTML(L.Get(1))
		if !ok {
			L.ArgError(1, "html node expected")
		}
		L.Push(lua.LString(string(out)))
		return 1
	}))
	nodeMeta.RawSetString("__concat", L.NewFunction(func(L *lua.LState) int {
		L.RaiseError("html nodes cannot be concatenated with strings; pass them as children instead")
		return 0
	}))
	nodeMeta.RawSetString("__metatable", lua.LString("locked"))

	mod := L.NewTable()
	L.SetFuncs(mod, map[string]lua.LGFunction{
		"raw":      htmlRaw,
		"text":     htmlText,
		"fragment": htmlFragment,
		"page":     htmlPage,
		"classes":  htmlClasses,
		"each":     htmlEach,
	})
	meta := L.NewTable()
	meta.RawSetString("__index", L.NewFunction(func(L *lua.LState) int {
		tbl := L.CheckTable(1)
		key := L.CheckString(2)
		if !elements[key] {
			L.RaiseError("html.%s is not a known element (use html.raw for unsupported markup)", key)
		}
		fn := L.NewFunction(makeElement(key))
		tbl.RawSetString(key, fn) // cache
		L.Push(fn)
		return 1
	}))
	meta.RawSetString("__newindex", L.NewFunction(func(L *lua.LState) int {
		L.RaiseError("the html module is read-only")
		return 0
	}))
	meta.RawSetString("__metatable", lua.LString("locked"))
	L.SetMetatable(mod, meta)
	L.SetGlobal("html", mod)
}
