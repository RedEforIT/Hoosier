package staticfile

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const cc = "public, max-age=300"

func writeFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// textData is compressible and longer than minGzipSize.
func textData(n int) []byte {
	unit := []byte("body { margin: 0; padding: 0 }\n")
	return bytes.Repeat(unit, n/len(unit)+1)[:n]
}

func do(t *testing.T, c *Cache, path, contentType, method string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, "/x", nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	c.Serve(w, r, f, fi, contentType, cc)
	return w
}

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("not gzip: %v", err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

const css = "text/css; charset=utf-8"

func TestGzipWhenAccepted(t *testing.T) {
	data := textData(5000)
	p := writeFile(t, "a.css", data)
	c := NewCache(1 << 20)
	w := do(t, c, p, css, "GET", map[string]string{"Accept-Encoding": "gzip, deflate"})
	if w.Code != 200 {
		t.Fatalf("status = %d", w.Code)
	}
	h := w.Header()
	if h.Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q", h.Get("Content-Encoding"))
	}
	if got := h.Get("Vary"); got != "Accept-Encoding" {
		t.Errorf("Vary = %q", got)
	}
	if !strings.HasSuffix(h.Get("ETag"), `-gz"`) || !strings.HasPrefix(h.Get("ETag"), `W/"`) {
		t.Errorf("ETag = %q", h.Get("ETag"))
	}
	if h.Get("Content-Type") != css || h.Get("Cache-Control") != cc {
		t.Errorf("headers: %v", h)
	}
	body := w.Body.Bytes()
	if h.Get("Content-Length") != fmt.Sprint(len(body)) {
		t.Errorf("Content-Length = %q, body is %d bytes", h.Get("Content-Length"), len(body))
	}
	if len(body) >= len(data) {
		t.Errorf("compressed body (%d) is not smaller than the file (%d)", len(body), len(data))
	}
	if !bytes.Equal(gunzip(t, body), data) {
		t.Error("decompressed body differs from the file")
	}
}

func TestIdentityWithoutAcceptEncoding(t *testing.T) {
	data := textData(5000)
	p := writeFile(t, "a.css", data)
	c := NewCache(1 << 20)
	w := do(t, c, p, css, "GET", nil)
	h := w.Header()
	if h.Get("Content-Encoding") != "" {
		t.Errorf("Content-Encoding = %q", h.Get("Content-Encoding"))
	}
	if h.Get("Vary") != "Accept-Encoding" {
		t.Errorf("Vary = %q (must be set for compressible types even when not compressing)", h.Get("Vary"))
	}
	if strings.HasSuffix(h.Get("ETag"), `-gz"`) {
		t.Errorf("identity response has the gzip ETag %q", h.Get("ETag"))
	}
	if h.Get("Content-Length") != fmt.Sprint(len(data)) {
		t.Errorf("Content-Length = %q", h.Get("Content-Length"))
	}
	if !bytes.Equal(w.Body.Bytes(), data) {
		t.Error("body differs from the file")
	}
}

func TestWantsGzip(t *testing.T) {
	tests := []struct {
		header string
		want   bool
	}{
		{"", false},
		{"gzip", true},
		{"GZIP", true},
		{"deflate, gzip;q=0.5", true},
		{"gzip;q=0", false},
		{"gzip; q=0.0", false},
		{"gzip;q=banana", false},
		{"x-gzip", true},
		{"*", true},
		{"*;q=0", false},
		{"gzip;q=0, *", false}, // an explicit entry wins over "*"
		{"identity", false},
		{"br, deflate", false},
		{"gzipx", false},
	}
	for _, tc := range tests {
		r := httptest.NewRequest("GET", "/", nil)
		if tc.header != "" {
			r.Header.Set("Accept-Encoding", tc.header)
		}
		if got := wantsGzip(r); got != tc.want {
			t.Errorf("wantsGzip(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}

func TestNotCompressedCases(t *testing.T) {
	gz := map[string]string{"Accept-Encoding": "gzip"}
	c := NewCache(1 << 20)

	t.Run("too small", func(t *testing.T) {
		p := writeFile(t, "s.css", textData(minGzipSize-1))
		w := do(t, c, p, css, "GET", gz)
		if w.Header().Get("Content-Encoding") != "" {
			t.Error("a file under the minimum size was compressed")
		}
	})
	t.Run("too large", func(t *testing.T) {
		p := writeFile(t, "l.css", textData(maxGzipSize+1))
		w := do(t, c, p, css, "GET", gz)
		if w.Header().Get("Content-Encoding") != "" {
			t.Error("a file over the maximum size was compressed")
		}
		if len(w.Body.Bytes()) != maxGzipSize+1 {
			t.Errorf("body is %d bytes", len(w.Body.Bytes()))
		}
	})
	t.Run("already compressed type", func(t *testing.T) {
		p := writeFile(t, "i.png", textData(5000))
		w := do(t, c, p, "image/png", "GET", gz)
		if w.Header().Get("Content-Encoding") != "" {
			t.Error("a PNG was compressed")
		}
		if w.Header().Get("Vary") != "" {
			t.Errorf("Vary = %q for a type that is never compressed", w.Header().Get("Vary"))
		}
	})
	t.Run("does not shrink", func(t *testing.T) {
		random := make([]byte, 4096)
		rand.New(rand.NewSource(1)).Read(random)
		p := writeFile(t, "r.txt", random)
		w := do(t, c, p, "text/plain; charset=utf-8", "GET", gz)
		if w.Header().Get("Content-Encoding") != "" {
			t.Error("incompressible data was sent compressed")
		}
		if !bytes.Equal(w.Body.Bytes(), random) {
			t.Error("body differs from the file")
		}
		if w.Header().Get("Content-Length") != "4096" {
			t.Errorf("Content-Length = %q", w.Header().Get("Content-Length"))
		}
	})
	t.Run("range request", func(t *testing.T) {
		data := textData(5000)
		p := writeFile(t, "g.css", data)
		w := do(t, c, p, css, "GET", map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=0-9"})
		if w.Code != http.StatusPartialContent {
			t.Fatalf("status = %d, want 206", w.Code)
		}
		if w.Header().Get("Content-Encoding") != "" {
			t.Error("a range response was compressed")
		}
		if !bytes.Equal(w.Body.Bytes(), data[:10]) {
			t.Errorf("range body = %q", w.Body.Bytes())
		}
	})
	t.Run("nil cache", func(t *testing.T) {
		p := writeFile(t, "n.css", textData(5000))
		var nilCache *Cache
		w := do(t, nilCache, p, css, "GET", gz)
		if w.Header().Get("Content-Encoding") != "" || w.Code != 200 {
			t.Errorf("nil cache: status %d, encoding %q", w.Code, w.Header().Get("Content-Encoding"))
		}
		if NewCache(0) != nil || NewCache(-1) != nil {
			t.Error("NewCache with a non-positive size should be nil")
		}
	})
}

func TestHead(t *testing.T) {
	data := textData(5000)
	p := writeFile(t, "h.css", data)
	c := NewCache(1 << 20)
	get := do(t, c, p, css, "GET", map[string]string{"Accept-Encoding": "gzip"})
	head := do(t, c, p, css, "HEAD", map[string]string{"Accept-Encoding": "gzip"})
	if head.Body.Len() != 0 {
		t.Errorf("HEAD returned %d body bytes", head.Body.Len())
	}
	if head.Header().Get("Content-Encoding") != "gzip" {
		t.Errorf("HEAD Content-Encoding = %q", head.Header().Get("Content-Encoding"))
	}
	if head.Header().Get("Content-Length") != get.Header().Get("Content-Length") {
		t.Errorf("HEAD Content-Length %q, GET %q", head.Header().Get("Content-Length"), get.Header().Get("Content-Length"))
	}
	if head.Header().Get("ETag") != get.Header().Get("ETag") {
		t.Error("HEAD and GET ETags differ")
	}
}

func TestConditionalRequest(t *testing.T) {
	p := writeFile(t, "c.css", textData(5000))
	c := NewCache(1 << 20)
	first := do(t, c, p, css, "GET", map[string]string{"Accept-Encoding": "gzip"})
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}
	w := do(t, c, p, css, "GET", map[string]string{"Accept-Encoding": "gzip", "If-None-Match": etag})
	if w.Code != http.StatusNotModified {
		t.Errorf("status = %d, want 304", w.Code)
	}
	if w.Body.Len() != 0 {
		t.Error("304 has a body")
	}

	// The identity variant has a different validator, so the gzip ETag does
	// not match it.
	w = do(t, c, p, css, "GET", map[string]string{"If-None-Match": etag})
	if w.Code != 200 {
		t.Errorf("identity request with the gzip ETag: status = %d, want 200", w.Code)
	}
}

func TestCacheReusedAndChangedFilesRecompressed(t *testing.T) {
	gz := map[string]string{"Accept-Encoding": "gzip"}
	c := NewCache(1 << 20)
	data := textData(5000)
	p := writeFile(t, "r.css", data)

	do(t, c, p, css, "GET", gz)
	do(t, c, p, css, "GET", gz)
	if len(c.m) != 1 {
		t.Fatalf("cache has %d entries after two requests for one file, want 1", len(c.m))
	}

	// A different length (hence a different key) must not be answered from the
	// old entry.
	changed := append(textData(6000), []byte("/* changed */")...)
	if err := os.WriteFile(p, changed, 0o644); err != nil {
		t.Fatal(err)
	}
	w := do(t, c, p, css, "GET", gz)
	if got := gunzip(t, w.Body.Bytes()); !bytes.Equal(got, changed) {
		t.Errorf("served %d bytes of old or wrong content, want the %d changed bytes", len(got), len(changed))
	}
	if len(c.m) != 2 {
		t.Errorf("cache has %d entries, want 2 (old and new version)", len(c.m))
	}
}

func TestCacheStaysWithinLimit(t *testing.T) {
	gz := map[string]string{"Accept-Encoding": "gzip"}
	const limit = 3000
	c := NewCache(limit)
	dir := t.TempDir()
	for i := 0; i < 40; i++ {
		p := filepath.Join(dir, fmt.Sprintf("f%d.css", i))
		if err := os.WriteFile(p, bytes.Repeat([]byte(fmt.Sprintf("a%d ", i)), 2000), 0o644); err != nil {
			t.Fatal(err)
		}
		w := do(t, c, p, css, "GET", gz)
		if w.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("file %d not compressed", i)
		}
		if c.used > limit {
			t.Fatalf("cache uses %d bytes, limit is %d", c.used, limit)
		}
	}
	if len(c.m) == 0 || len(c.m) >= 40 {
		t.Errorf("cache has %d entries; expected some, but not all, to be evicted", len(c.m))
	}
	if int64(c.lru.Len()) != int64(len(c.m)) {
		t.Errorf("lru has %d elements, map has %d", c.lru.Len(), len(c.m))
	}
}

func TestEntryLargerThanCacheIsServedButNotKept(t *testing.T) {
	c := NewCache(entryOverhead + 10) // room for almost nothing
	p := writeFile(t, "big.css", textData(20000))
	w := do(t, c, p, css, "GET", map[string]string{"Accept-Encoding": "gzip"})
	if w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("not compressed")
	}
	if len(c.m) != 0 || c.used != 0 {
		t.Errorf("cache kept an entry that does not fit: %d entries, %d bytes", len(c.m), c.used)
	}
}

func TestBusyCompressorFallsBackToIdentity(t *testing.T) {
	c := NewCache(1 << 20)
	for i := 0; i < cap(c.sem); i++ {
		c.sem <- struct{}{} // every compression slot is taken
	}
	data := textData(5000)
	p := writeFile(t, "b.css", data)
	w := do(t, c, p, css, "GET", map[string]string{"Accept-Encoding": "gzip"})
	if w.Header().Get("Content-Encoding") != "" {
		t.Error("compressed although no slot was free")
	}
	if !bytes.Equal(w.Body.Bytes(), data) || w.Code != 200 {
		t.Errorf("fallback response wrong: status %d, %d bytes", w.Code, w.Body.Len())
	}
	if len(c.m) != 0 {
		t.Error("a response that was not compressed was remembered")
	}
}

func TestConcurrentRequests(t *testing.T) {
	data := textData(50000)
	p := writeFile(t, "con.css", data)
	c := NewCache(1 << 20)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			hdr := map[string]string{}
			if i%2 == 0 {
				hdr["Accept-Encoding"] = "gzip"
			}
			w := do(t, c, p, css, "GET", hdr)
			body := w.Body.Bytes()
			if w.Header().Get("Content-Encoding") == "gzip" {
				zr, err := gzip.NewReader(bytes.NewReader(body))
				if err != nil {
					t.Errorf("request %d: %v", i, err)
					return
				}
				body, err = io.ReadAll(zr)
				if err != nil {
					t.Errorf("request %d: %v", i, err)
					return
				}
			}
			if !bytes.Equal(body, data) {
				t.Errorf("request %d: wrong body (%d bytes)", i, len(body))
			}
		}(i)
	}
	wg.Wait()
}

func TestCompressible(t *testing.T) {
	yes := []string{
		"text/html; charset=utf-8", "text/css; charset=utf-8", "text/javascript; charset=utf-8",
		"text/plain", "application/json", "application/javascript", "application/xml",
		"image/svg+xml", "image/x-icon", "font/ttf", "font/otf", "application/atom+xml",
	}
	no := []string{
		"image/png", "image/jpeg", "image/gif", "image/webp", "font/woff", "font/woff2",
		"application/octet-stream", "", "not a type;;",
	}
	for _, ct := range yes {
		if !compressible(ct) {
			t.Errorf("compressible(%q) = false", ct)
		}
	}
	for _, ct := range no {
		if compressible(ct) {
			t.Errorf("compressible(%q) = true", ct)
		}
	}
}
