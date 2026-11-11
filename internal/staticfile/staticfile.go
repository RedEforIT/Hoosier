// Package staticfile serves one already opened file for Hoosier's static
// handlers (the app's static/ directory and the document root).
//
// Validators, conditional requests and ranges are left to net/http
// (http.ServeContent). On top of that, text-like files are compressed with
// gzip when the client accepts it. The compressed bytes are kept in a small
// in-memory cache keyed by file path, size and modification time, so a file is
// compressed once, and a changed file is compressed again.
//
// Only static files go through here. Responses produced by Lua are never
// compressed by Hoosier.
package staticfile

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"io"
	"mime"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

const (
	// Files outside [minGzipSize, maxGzipSize] are always sent as they are:
	// tiny files gain nothing, huge ones would take too much memory to cache.
	minGzipSize = 1024
	maxGzipSize = 4 << 20

	// DefaultCacheBytes is the size of Default.
	DefaultCacheBytes = 32 << 20

	// entryOverhead is charged per cache entry on top of its data, so that
	// many entries for files that do not compress cannot grow without bound.
	entryOverhead = 256
)

// Default is shared by all applications. Entries are keyed by the absolute
// path of the file, so applications cannot see each other's data through it.
var Default = NewCache(DefaultCacheBytes)

type cacheKey struct {
	path string
	size int64
	mod  int64 // modification time, UnixNano
}

type entry struct {
	key  cacheKey
	data []byte // nil: the file does not get smaller, send it as it is
	cost int64
}

// Cache holds gzip-compressed copies of static files, up to a total size. A
// nil *Cache is valid and never compresses.
type Cache struct {
	mu   sync.Mutex
	max  int64
	used int64
	m    map[cacheKey]*list.Element
	lru  *list.List    // of *entry; the front is the most recently used
	sem  chan struct{} // bounds concurrent compressions
}

// NewCache returns a cache that holds at most maxBytes. With maxBytes <= 0 it
// returns nil, which disables compression.
func NewCache(maxBytes int64) *Cache {
	if maxBytes <= 0 {
		return nil
	}
	return &Cache{
		max: maxBytes,
		m:   make(map[cacheKey]*list.Element),
		lru: list.New(),
		sem: make(chan struct{}, runtime.GOMAXPROCS(0)),
	}
}

// Serve writes f as the response to r. fi must be f's Stat result. The
// content type and Cache-Control value are chosen by the caller.
//
// Compression is used when all of these hold: the cache is not nil, the client
// accepts gzip, the type is text-like, the size is between 1 KiB and 4 MiB,
// the request has no Range header, and the result is actually smaller. Types
// that are compressible always get "Vary: Accept-Encoding", whether or not
// this particular response is compressed. The compressed variant has its own
// (weak) ETag.
func (c *Cache) Serve(w http.ResponseWriter, r *http.Request, f *os.File, fi os.FileInfo, contentType, cacheControl string) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", cacheControl)
	etag := `W/"` + strconv.FormatInt(fi.Size(), 16) + "-" + strconv.FormatInt(fi.ModTime().UnixNano(), 16)
	h.Set("ETag", etag+`"`)

	if compressible(contentType) {
		h.Add("Vary", "Accept-Encoding")
		if c != nil && wantsGzip(r) && r.Header.Get("Range") == "" &&
			fi.Size() >= minGzipSize && fi.Size() <= maxGzipSize {
			if data := c.gzipped(f, fi); data != nil {
				h.Set("Content-Encoding", "gzip")
				h.Set("ETag", etag+`-gz"`)
				// net/http leaves Content-Length alone when Content-Encoding is set.
				h.Set("Content-Length", strconv.Itoa(len(data)))
				http.ServeContent(w, r, fi.Name(), fi.ModTime(), bytes.NewReader(data))
				return
			}
		}
	}
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

// gzipped returns the compressed bytes of f, or nil when the response should
// be sent uncompressed (no gain, error, or too many compressions running).
func (c *Cache) gzipped(f *os.File, fi os.FileInfo) []byte {
	key := cacheKey{path: f.Name(), size: fi.Size(), mod: fi.ModTime().UnixNano()}
	if data, ok := c.get(key); ok {
		return data
	}
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	default:
		return nil // busy: this response goes out as it is, and is not remembered
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil
	}
	data, ok := compress(f, fi.Size())
	if !ok {
		return nil
	}
	c.put(key, data)
	return data
}

// compress gzips exactly size bytes from r. ok is false when reading failed or
// the file changed length underneath us; data is nil when the result would not
// be smaller than the input.
func compress(r io.Reader, size int64) (data []byte, ok bool) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
	if err != nil {
		return nil, false
	}
	n, err := io.Copy(zw, io.LimitReader(r, size))
	if err != nil || n != size {
		return nil, false
	}
	if err := zw.Close(); err != nil {
		return nil, false
	}
	if int64(buf.Len()) >= size {
		return nil, true
	}
	return buf.Bytes(), true
}

func (c *Cache) get(k cacheKey) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.m[k]
	if !ok {
		return nil, false
	}
	c.lru.MoveToFront(el)
	return el.Value.(*entry).data, true
}

func (c *Cache) put(k cacheKey, data []byte) {
	cost := int64(len(data)) + entryOverhead
	if cost > c.max {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[k]; ok { // another request got here first
		c.lru.MoveToFront(el)
		return
	}
	for c.used+cost > c.max {
		back := c.lru.Back()
		if back == nil {
			break
		}
		e := c.lru.Remove(back).(*entry)
		delete(c.m, e.key)
		c.used -= e.cost
	}
	c.m[k] = c.lru.PushFront(&entry{key: k, data: data, cost: cost})
	c.used += cost
}

// compressible reports whether a content type is worth compressing. Formats
// that are already compressed (images other than SVG and ICO, woff, woff2)
// are not.
func compressible(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	mt = strings.ToLower(mt)
	switch {
	case strings.HasPrefix(mt, "text/"),
		strings.HasSuffix(mt, "+xml"),
		strings.HasSuffix(mt, "+json"):
		return true
	}
	switch mt {
	case "application/json", "application/javascript", "application/xml",
		"image/svg+xml", "image/x-icon", "image/vnd.microsoft.icon",
		"font/ttf", "font/otf":
		return true
	}
	return false
}

// wantsGzip reports whether the request's Accept-Encoding allows gzip. An
// explicit "gzip" (or "x-gzip") entry decides, including "gzip;q=0"; without
// one, "*" decides.
func wantsGzip(r *http.Request) bool {
	gz, star := -1.0, -1.0
	for _, line := range r.Header.Values("Accept-Encoding") {
		for _, part := range strings.Split(line, ",") {
			name, params, _ := strings.Cut(part, ";")
			name = strings.ToLower(strings.TrimSpace(name))
			if name != "gzip" && name != "x-gzip" && name != "*" {
				continue
			}
			q := 1.0
			for _, p := range strings.Split(params, ";") {
				k, v, ok := strings.Cut(p, "=")
				if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
					continue
				}
				f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				if err != nil {
					f = 0
				}
				q = f
			}
			if name == "*" {
				star = q
			} else {
				gz = q
			}
		}
	}
	if gz >= 0 {
		return gz > 0
	}
	return star > 0
}
