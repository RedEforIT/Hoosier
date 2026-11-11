package appmgr

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func fetchGzip(a *App, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	return rec
}

func TestDocrootGzip(t *testing.T) {
	css := strings.Repeat("body { margin: 0 }\n", 200) // 3600 bytes, compresses well
	a, _ := docApp(t, map[string]string{
		"public/big.css":   css,
		"public/small.css": "body{}",
		"public/pic.png":   css, // wrong content on purpose: the type decides, not the bytes
		"public/page.lua":  `return "dynamic " .. string.rep("x", 3000)`,
	}, nil)

	rec := fetchGzip(a, "/big.css")
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", rec.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != css {
		t.Error("decompressed body differs from the file")
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") {
		t.Errorf("Content-Type = %q", rec.Header().Get("Content-Type"))
	}

	// Without Accept-Encoding the same file is sent as it is.
	plain := fetch(a, "/big.css")
	if plain.Header().Get("Content-Encoding") != "" || plain.Body.String() != css {
		t.Errorf("plain request: encoding %q, %d bytes", plain.Header().Get("Content-Encoding"), plain.Body.Len())
	}
	if plain.Header().Get("Vary") != "Accept-Encoding" {
		t.Errorf("Vary = %q", plain.Header().Get("Vary"))
	}

	if s := fetchGzip(a, "/small.css"); s.Header().Get("Content-Encoding") != "" {
		t.Error("a file under 1 KiB was compressed")
	}
	if p := fetchGzip(a, "/pic.png"); p.Header().Get("Content-Encoding") != "" {
		t.Error("a .png was compressed")
	}

	// Responses produced by Lua are not compressed by Hoosier.
	dyn := fetchGzip(a, "/page.lua")
	if dyn.Code != 200 || dyn.Header().Get("Content-Encoding") != "" {
		t.Errorf("Lua page: status %d, Content-Encoding %q", dyn.Code, dyn.Header().Get("Content-Encoding"))
	}
}
