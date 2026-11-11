package server

import (
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"git.initstack.org/initstack/Hoosier/internal/safepath"
	"git.initstack.org/initstack/Hoosier/internal/staticfile"
)

func init() {
	// Not all systems ship a complete MIME database.
	for ext, typ := range map[string]string{
		".woff2": "font/woff2",
		".woff":  "font/woff",
		".ttf":   "font/ttf",
		".otf":   "font/otf",
		".ico":   "image/x-icon",
		".txt":   "text/plain; charset=utf-8",
		".map":   "application/json",
	} {
		_ = mime.AddExtensionType(ext, typ)
	}
}

// staticHandler serves files from one directory, read-only. It refuses
// directory listings, hidden files, ".." and symlinks that leave the root.
type staticHandler struct {
	root   string // resolved; empty means "no static directory"
	prefix string // URL prefix, e.g. "/static/"
}

// newStatic serves <appRoot>/static under prefix. A missing static directory
// is fine: every request then gets 404.
func newStatic(appRoot, prefix string) *staticHandler {
	h := &staticHandler{prefix: prefix}
	root, err := safepath.ResolveRoot(filepath.Join(appRoot, "static"))
	if err != nil || !safepath.Within(appRoot, root) {
		return h
	}
	h.root = root
	return h
}

func (h *staticHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.root == "" {
		http.NotFound(w, r)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, h.prefix)
	p, err := safepath.Resolve(h.root, rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		http.NotFound(w, r)
		return
	}

	ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(p)))
	if ct == "" {
		ct = "application/octet-stream"
	}
	// Validators, Range, If-None-Match, If-Modified-Since and gzip.
	staticfile.Default.Serve(w, r, f, fi, ct, "public, max-age=300")
}
