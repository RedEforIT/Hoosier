package appmgr

import (
	"mime"
	"net/http"
	"net/url"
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
		".mjs":   "text/javascript; charset=utf-8",
	} {
		_ = mime.AddExtensionType(ext, typ)
	}
}

// staticExts is the whitelist of file types a document root serves as-is.
// Anything else (including backup files such as "page.html~") is a 404.
// ".lua" is not here on purpose: Lua files are run, never served.
var staticExts = map[string]bool{
	".html": true, ".htm": true, ".css": true, ".js": true, ".mjs": true,
	".json": true, ".txt": true, ".xml": true, ".map": true,
	".svg": true, ".png": true, ".jpg": true, ".jpeg": true, ".gif": true,
	".webp": true, ".ico": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true,
}

// docroot is an nginx-style document root: a directory whose files are served
// at the URL that matches their path. Files ending in .lua run as request
// handlers, a whitelist of other types is served as-is, and a request for a
// directory is answered by the first existing file from index.
//
// The directory is resolved once when the application loads. It is optional;
// without it every lookup misses.
type docroot struct {
	root  string   // resolved absolute path, "" when there is no document root
	index []string // index file names, in order
}

func newDocroot(appRoot, rel string, index []string) docroot {
	d := docroot{index: index}
	root, err := safepath.ResolveRoot(filepath.Join(appRoot, filepath.FromSlash(rel)))
	if err != nil || !safepath.Within(appRoot, root) {
		return d
	}
	d.root = root
	return d
}

type docKind int

const (
	docMiss     docKind = iota // nothing here
	docStatic                  // serve the file as-is
	docLua                     // run the file as a handler
	docRedirect                // a directory requested without a trailing slash
)

type docResult struct {
	kind docKind
	rel  string      // slash-separated path inside the document root
	path string      // resolved absolute path (docStatic)
	info os.FileInfo // docStatic
}

// lookup maps a URL path onto the document root. It never returns anything
// outside the root: safepath rejects "..", hidden names, empty segments and
// symlinks that leave the root.
func (d *docroot) lookup(urlPath string) docResult {
	if d.root == "" || !strings.HasPrefix(urlPath, "/") {
		return docResult{}
	}
	trimmed := strings.TrimPrefix(urlPath, "/")
	wantDir := trimmed == "" || strings.HasSuffix(trimmed, "/")
	rel := strings.TrimSuffix(trimmed, "/")

	if rel == "" {
		return d.findIndex("")
	}
	p, err := safepath.Resolve(d.root, rel)
	if err != nil {
		return docResult{}
	}
	fi, err := os.Stat(p)
	if err != nil {
		return docResult{}
	}
	if fi.IsDir() {
		res := d.findIndex(rel)
		if res.kind == docMiss {
			return res
		}
		if !wantDir {
			return docResult{kind: docRedirect}
		}
		return res
	}
	if wantDir || !fi.Mode().IsRegular() {
		return docResult{}
	}
	return classify(rel, p, fi)
}

// findIndex finds the index file of directory dir ("" is the root).
func (d *docroot) findIndex(dir string) docResult {
	for _, name := range d.index {
		rel := name
		if dir != "" {
			rel = dir + "/" + name
		}
		p, err := safepath.Resolve(d.root, rel)
		if err != nil {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if res := classify(rel, p, fi); res.kind != docMiss {
			return res
		}
	}
	return docResult{}
}

// classify decides by the extension of the resolved file, so a symlink with a
// harmless name cannot be used to read Lua source.
func classify(rel, resolved string, fi os.FileInfo) docResult {
	ext := strings.ToLower(filepath.Ext(resolved))
	switch {
	case ext == ".lua":
		return docResult{kind: docLua, rel: rel}
	case staticExts[ext]:
		return docResult{kind: docStatic, rel: rel, path: resolved, info: fi}
	}
	return docResult{}
}

// serveFile writes a static file from the document root.
func serveFile(w http.ResponseWriter, r *http.Request, d docResult) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		plain(w, http.StatusMethodNotAllowed, "Method Not Allowed")
		return
	}
	f, err := os.Open(d.path)
	if err != nil {
		plain(w, http.StatusNotFound, "Not Found")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		plain(w, http.StatusNotFound, "Not Found")
		return
	}
	ext := strings.ToLower(filepath.Ext(d.path))
	ct := mime.TypeByExtension(ext)
	if ct == "" {
		ct = "application/octet-stream"
	}
	cacheControl := "public, max-age=300"
	if ext == ".html" || ext == ".htm" {
		cacheControl = "no-cache"
	}
	// Validators, Range, If-None-Match, If-Modified-Since and gzip.
	staticfile.Default.Serve(w, r, f, fi, ct, cacheControl)
}

// redirectToDir sends "/docs" to "/docs/" so relative links in an index page
// resolve inside the directory.
func redirectToDir(w http.ResponseWriter, r *http.Request) {
	u := url.URL{Path: r.URL.Path + "/", RawQuery: r.URL.RawQuery}
	http.Redirect(w, r, u.String(), http.StatusMovedPermanently)
}
