package server

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"

	"git.initstack.org/initstack/Hoosier/internal/appmgr"
	"git.initstack.org/initstack/Hoosier/internal/config"
)

// Site is one application together with where it is reachable.
type Site struct {
	App   *appmgr.App
	Mount config.Mount // zero value: any host, the root
}

type site struct {
	name   string
	app    *appmgr.App
	static *staticHandler
	host   string // lower-case, "" = any host
	prefix string // "" or "/blog"
}

// buildSites validates the mounts and returns them in lookup order.
//
// Lookup order: sites bound to a host come before sites that accept any host;
// within each group the longest prefix wins. A request that matches no
// host-bound site falls through to the any-host sites.
func buildSites(in []Site) ([]*site, error) {
	if len(in) == 0 {
		return nil, errors.New("server: App or Sites is required")
	}
	out := make([]*site, 0, len(in))
	seenMount := map[string]bool{}
	seenName := map[string]bool{}
	for i, s := range in {
		if s.App == nil {
			return nil, fmt.Errorf("server: site #%d has no application", i+1)
		}
		host := strings.ToLower(s.Mount.Host)
		prefix := s.Mount.Prefix
		if prefix == "/" {
			prefix = ""
		}
		if prefix != "" && (!strings.HasPrefix(prefix, "/") || strings.HasSuffix(prefix, "/")) {
			return nil, fmt.Errorf("server: mount prefix %q must start with '/' and not end with '/'", prefix)
		}
		name := s.App.Name()
		key := host + "\x00" + prefix
		if seenMount[key] {
			return nil, fmt.Errorf("server: two applications are mounted at host %q prefix %q", host, prefix)
		}
		seenMount[key] = true
		if name != "" {
			if seenName[name] {
				return nil, fmt.Errorf("server: two applications are named %q", name)
			}
			seenName[name] = true
		}
		out = append(out, &site{
			name:   name,
			app:    s.App,
			static: newStatic(s.App.Root(), staticPrefix),
			host:   host,
			prefix: prefix,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.host != "") != (b.host != "") {
			return a.host != ""
		}
		return len(a.prefix) > len(b.prefix)
	})
	return out, nil
}

// find picks the site for a request and returns the path as that site sees
// it, with the mount prefix removed.
func (s *Server) find(r *http.Request) (*site, string, bool) {
	host := requestHost(r.Host)
	for _, st := range s.sites {
		if st.host != "" && st.host != host {
			continue
		}
		if p, ok := stripPrefix(st.prefix, r.URL.Path); ok {
			return st, p, true
		}
	}
	return nil, "", false
}

// stripPrefix removes a mount prefix on a path-segment boundary:
// "/blog" matches "/blog" (seen as "/") and "/blog/x" (seen as "/x"),
// but not "/blogx".
func stripPrefix(prefix, p string) (string, bool) {
	if prefix == "" {
		return p, true
	}
	if p == prefix {
		return "/", true
	}
	if strings.HasPrefix(p, prefix+"/") {
		return p[len(prefix):], true
	}
	return "", false
}

// requestHost returns the lower-case host name of a Host header value without
// the port and without a trailing dot.
func requestHost(h string) string {
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	h = strings.Trim(strings.ToLower(h), "[]")
	return strings.TrimSuffix(h, ".")
}
