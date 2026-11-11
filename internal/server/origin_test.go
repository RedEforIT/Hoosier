package server_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/appmgr"
	"git.initstack.org/initstack/Hoosier/internal/server"
)

func originHandler(t *testing.T) http.Handler {
	t.Helper()
	dir := t.TempDir()
	lua := `
app.get("/x", function(req) return "get" end)
app.post("/x", function(req) return "post" end)
app.put("/x", function(req) return "put" end)
app.delete("/x", function(req) return "delete" end)
`
	if err := os.WriteFile(filepath.Join(dir, "app.lua"), []byte(lua), 0o600); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	a, err := appmgr.New(appmgr.Config{Name: "origin", Dir: dir, PoolSize: 2, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	s, err := server.New(server.Config{App: a, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	return s.Handler()
}

func TestCrossOriginProtection(t *testing.T) {
	h := originHandler(t)
	// httptest requests have Host "example.com".
	cases := []struct {
		name    string
		method  string
		headers map[string]string
		want    int
	}{
		{"post without browser headers (curl, server)", "POST", nil, 200},
		{"post same-origin", "POST", map[string]string{"Sec-Fetch-Site": "same-origin"}, 200},
		{"post typed into the address bar", "POST", map[string]string{"Sec-Fetch-Site": "none"}, 200},
		{"post cross-site", "POST", map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		{"post same-site (a sibling subdomain)", "POST", map[string]string{"Sec-Fetch-Site": "same-site"}, 403},
		{"post with a matching Origin", "POST", map[string]string{"Origin": "http://example.com"}, 200},
		{"post with a foreign Origin", "POST", map[string]string{"Origin": "http://evil.example"}, 403},
		{"post with Origin null", "POST", map[string]string{"Origin": "null"}, 403},
		{"put cross-site", "PUT", map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		{"delete cross-site", "DELETE", map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		{"get cross-site is a safe method", "GET", map[string]string{"Sec-Fetch-Site": "cross-site"}, 200},
		{"get with a foreign Origin", "GET", map[string]string{"Origin": "http://evil.example"}, 200},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, "/x", nil)
		for k, v := range c.headers {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != c.want {
			t.Errorf("%s: status %d, want %d (body %q)", c.name, rec.Code, c.want, rec.Body.String())
		}
		if c.want == 403 && rec.Body.String() == strings.ToLower(c.method) {
			t.Errorf("%s: the application ran", c.name)
		}
	}
}
