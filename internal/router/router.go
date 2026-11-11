// Package router matches HTTP method + path against registered patterns.
//
// Patterns:
//
//	/                     the root
//	/users                literal segments
//	/users/:id            ":name" matches exactly one segment
//	/files/*path          "*name" must be last; matches zero or more segments
//
// Routes are tried in registration order and the first match wins. Matching
// is done on the already-decoded URL path, so an encoded slash (%2F) is seen
// as a real separator.
package router

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

var nameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type segKind uint8

const (
	segLiteral segKind = iota
	segParam
	segWildcard
)

type segment struct {
	kind  segKind
	value string // literal text, or parameter name
}

type route struct {
	method  string
	pattern string
	segs    []segment
	index   int
}

// Router is not safe for concurrent mutation; build it once, then only Match.
type Router struct {
	routes []*route
}

// Result describes the outcome of Match.
type Result struct {
	Found            bool
	Index            int // index passed to Add for the matching route
	Params           map[string]string
	MethodNotAllowed bool     // path matched, method did not
	Allow            []string // methods to advertise when MethodNotAllowed
}

func New() *Router { return &Router{} }

func parsePattern(pattern string) ([]segment, error) {
	if !strings.HasPrefix(pattern, "/") {
		return nil, fmt.Errorf("pattern %q must start with '/'", pattern)
	}
	if pattern == "/" {
		return nil, nil
	}
	parts := strings.Split(pattern[1:], "/")
	segs := make([]segment, 0, len(parts))
	seen := map[string]bool{}
	for i, p := range parts {
		switch {
		case p == "":
			return nil, fmt.Errorf("pattern %q contains an empty segment (no trailing or double slashes)", pattern)
		case p[0] == ':' || p[0] == '*':
			name := p[1:]
			if !nameRE.MatchString(name) {
				return nil, fmt.Errorf("pattern %q: invalid parameter name %q", pattern, name)
			}
			if seen[name] {
				return nil, fmt.Errorf("pattern %q: duplicate parameter %q", pattern, name)
			}
			seen[name] = true
			if p[0] == '*' {
				if i != len(parts)-1 {
					return nil, fmt.Errorf("pattern %q: wildcard must be the last segment", pattern)
				}
				segs = append(segs, segment{segWildcard, name})
			} else {
				segs = append(segs, segment{segParam, name})
			}
		default:
			if strings.ContainsAny(p, ":*") {
				return nil, fmt.Errorf("pattern %q: ':' and '*' are only allowed at the start of a segment", pattern)
			}
			segs = append(segs, segment{segLiteral, p})
		}
	}
	return segs, nil
}

// ValidatePattern reports whether pattern is syntactically valid.
func ValidatePattern(pattern string) error {
	_, err := parsePattern(pattern)
	return err
}

// Add registers a route. index is returned in Result so callers can map the
// match back to their own handler table.
func (r *Router) Add(method, pattern string, index int) error {
	segs, err := parsePattern(pattern)
	if err != nil {
		return err
	}
	for _, rt := range r.routes {
		if rt.method == method && rt.pattern == pattern {
			return fmt.Errorf("duplicate route %s %s", method, pattern)
		}
	}
	r.routes = append(r.routes, &route{method: method, pattern: pattern, segs: segs, index: index})
	return nil
}

func splitPath(path string) ([]string, bool) {
	if !strings.HasPrefix(path, "/") {
		return nil, false
	}
	if path == "/" {
		return nil, true
	}
	parts := strings.Split(strings.TrimSuffix(path[1:], "/"), "/")
	for _, p := range parts {
		if p == "" {
			return nil, false
		}
	}
	return parts, true
}

func (rt *route) match(parts []string) (map[string]string, bool) {
	params := map[string]string{}
	i := 0
	for _, s := range rt.segs {
		if s.kind == segWildcard {
			params[s.value] = strings.Join(parts[i:], "/")
			return params, true
		}
		if i >= len(parts) {
			return nil, false
		}
		if s.kind == segParam {
			params[s.value] = parts[i]
		} else if s.value != parts[i] {
			return nil, false
		}
		i++
	}
	if i != len(parts) {
		return nil, false
	}
	return params, true
}

// Match finds the route for method and path. HEAD requests match GET routes.
func (r *Router) Match(method, path string) Result {
	parts, ok := splitPath(path)
	if !ok {
		return Result{}
	}
	lookup := method
	if method == "HEAD" {
		lookup = "GET"
	}
	var allow []string
	for _, rt := range r.routes {
		params, ok := rt.match(parts)
		if !ok {
			continue
		}
		if rt.method == lookup {
			return Result{Found: true, Index: rt.index, Params: params}
		}
		allow = appendUnique(allow, rt.method)
	}
	if len(allow) > 0 {
		if contains(allow, "GET") {
			allow = appendUnique(allow, "HEAD")
		}
		sort.Strings(allow)
		return Result{MethodNotAllowed: true, Allow: allow}
	}
	return Result{}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func appendUnique(s []string, v string) []string {
	if contains(s, v) {
		return s
	}
	return append(s, v)
}
