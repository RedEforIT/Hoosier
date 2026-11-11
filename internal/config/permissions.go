package config

import (
	"fmt"
	"sort"
	"strings"
)

// Rule is one explicit grant: application From may call application To,
// optionally only with certain methods and only under a path prefix.
type Rule struct {
	From       string
	To         string
	Methods    []string // upper-case; empty means every method
	PathPrefix string   // "" means every path; otherwise starts with "/"
}

// Permissions is the parsed global permissions file. The zero value, and a nil
// *Permissions, grant nothing.
type Permissions struct {
	rules []Rule
}

var validMethods = map[string]bool{
	"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true,
}

type rawPermissions struct {
	Allow []struct {
		From       string   `toml:"from"`
		To         string   `toml:"to"`
		Methods    []string `toml:"methods"`
		PathPrefix string   `toml:"path_prefix"`
	} `toml:"allow"`
}

// LoadPermissions reads the global permissions file at file. The file must
// exist: if you do not want any cross-application access, do not pass one.
func LoadPermissions(file string) (*Permissions, error) {
	data, err := readLimited(file)
	if err != nil {
		return nil, fmt.Errorf("permissions file: %w", err)
	}
	return ParsePermissions(data)
}

// ParsePermissions validates permissions TOML. Example:
//
//	[[allow]]
//	from = "shop"
//	to = "payments"
//	methods = ["GET", "POST"]   # optional
//	path_prefix = "/api/"       # optional
func ParsePermissions(data []byte) (*Permissions, error) {
	var raw rawPermissions
	if err := decodeStrict(data, &raw); err != nil {
		return nil, fmt.Errorf("permissions: %w", err)
	}
	p := &Permissions{}
	seen := map[string]bool{}
	for i, a := range raw.Allow {
		where := fmt.Sprintf("permissions: allow #%d", i+1)
		if !nameRE.MatchString(a.From) {
			return nil, fmt.Errorf("%s: from %q is not a valid application name", where, a.From)
		}
		if !nameRE.MatchString(a.To) {
			return nil, fmt.Errorf("%s: to %q is not a valid application name", where, a.To)
		}
		if a.From == a.To {
			return nil, fmt.Errorf("%s: an application does not need permission to call itself", where)
		}
		methods := make([]string, 0, len(a.Methods))
		dup := map[string]bool{}
		for _, m := range a.Methods {
			m = strings.ToUpper(m)
			if !validMethods[m] {
				return nil, fmt.Errorf("%s: unknown method %q", where, m)
			}
			if !dup[m] {
				dup[m] = true
				methods = append(methods, m)
			}
		}
		sort.Strings(methods)
		prefix, err := cleanGrantPrefix(a.PathPrefix)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		key := strings.Join([]string{a.From, a.To, strings.Join(methods, ","), prefix}, "\x00")
		if seen[key] {
			return nil, fmt.Errorf("%s: duplicate of an earlier rule", where)
		}
		seen[key] = true
		p.rules = append(p.rules, Rule{From: a.From, To: a.To, Methods: methods, PathPrefix: prefix})
	}
	return p, nil
}

// cleanGrantPrefix validates path_prefix. A trailing slash is allowed and
// means "everything below this directory".
func cleanGrantPrefix(s string) (string, error) {
	if s == "" || s == "/" {
		return "", nil
	}
	if !strings.HasPrefix(s, "/") {
		return "", fmt.Errorf("path_prefix %q must start with '/'", s)
	}
	for _, seg := range strings.Split(strings.TrimSuffix(s[1:], "/"), "/") {
		if seg == "." || seg == ".." || !segRE.MatchString(seg) {
			return "", fmt.Errorf("path_prefix %q has an invalid path segment %q", s, seg)
		}
	}
	return s, nil
}

// Validate checks that every application named in a rule exists.
func (p *Permissions) Validate(apps []string) error {
	if p == nil {
		return nil
	}
	known := make(map[string]bool, len(apps))
	for _, a := range apps {
		known[a] = true
	}
	var unknown []string
	seen := map[string]bool{}
	for _, r := range p.rules {
		for _, n := range []string{r.From, r.To} {
			if !known[n] && !seen[n] {
				seen[n] = true
				unknown = append(unknown, n)
			}
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("permissions mention unknown application(s): %s", strings.Join(unknown, ", "))
	}
	return nil
}

// Allowed reports whether application from may make a call to application to
// with the given method and path. Anything not explicitly granted is denied.
// path must be an absolute, already-decoded URL path without ".." segments.
func (p *Permissions) Allowed(from, to, method, path string) bool {
	if p == nil || from == to {
		return false
	}
	if !strings.HasPrefix(path, "/") {
		return false
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == ".." {
			return false
		}
	}
	method = strings.ToUpper(method)
	for _, r := range p.rules {
		if r.From != from || r.To != to {
			continue
		}
		if !methodAllowed(r.Methods, method) || !prefixAllowed(r.PathPrefix, path) {
			continue
		}
		return true
	}
	return false
}

// Targets lists the applications that from may call at all (under any rule),
// sorted. An empty result means the application gets no cross-application
// module.
func (p *Permissions) Targets(from string) []string {
	if p == nil {
		return nil
	}
	set := map[string]bool{}
	for _, r := range p.rules {
		if r.From == from {
			set[r.To] = true
		}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Rules returns a copy of the rules, mainly for logging and tests.
func (p *Permissions) Rules() []Rule {
	if p == nil {
		return nil
	}
	out := make([]Rule, len(p.rules))
	for i, r := range p.rules {
		r.Methods = append([]string(nil), r.Methods...)
		out[i] = r
	}
	return out
}

func methodAllowed(allowed []string, method string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, m := range allowed {
		// HEAD is a GET without a body, as in the router.
		if m == method || (method == "HEAD" && m == "GET") {
			return true
		}
	}
	return false
}

func prefixAllowed(prefix, path string) bool {
	switch {
	case prefix == "":
		return true
	case strings.HasSuffix(prefix, "/"):
		return strings.HasPrefix(path, prefix)
	default:
		// "/api" matches "/api" and "/api/x" but not "/apix".
		return strings.HasPrefix(path, prefix+"/") || path == prefix
	}
}
