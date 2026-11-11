package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/appmgr"
)

func TestStaticDirGzip(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	js := strings.Repeat("function f() { return 1 }\n", 100) // 2600 bytes
	for rel, content := range map[string]string{
		"app.lua":        "",
		"static/app.js":  js,
		"static/tiny.js": "x=1",
	} {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	a, err := appmgr.New(appmgr.Config{Name: "gz", Dir: dir, Logger: logger})
	if err != nil {
		t.Fatalf("appmgr.New: %v", err)
	}
	defer a.Close()
	srv, err := New(Config{App: a, Logger: logger})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	h := srv.Handler()

	get := func(path, acceptEncoding string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if acceptEncoding != "" {
			req.Header.Set("Accept-Encoding", acceptEncoding)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := get("/static/app.js", "gzip")
	if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("status %d, Content-Encoding %q", rec.Code, rec.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != js {
		t.Error("decompressed body differs from the file")
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("default security headers are missing on a compressed response")
	}

	plain := get("/static/app.js", "")
	if plain.Header().Get("Content-Encoding") != "" || plain.Body.String() != js {
		t.Errorf("plain request: encoding %q, %d bytes", plain.Header().Get("Content-Encoding"), plain.Body.Len())
	}
	if get("/static/tiny.js", "gzip").Header().Get("Content-Encoding") != "" {
		t.Error("a tiny file was compressed")
	}
	if get("/static/app.js", "gzip;q=0").Header().Get("Content-Encoding") != "" {
		t.Error("gzip;q=0 was ignored")
	}
}
