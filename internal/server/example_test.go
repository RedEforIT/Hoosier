package server

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/appmgr"
)

func TestExampleApp(t *testing.T) {
	dir, err := filepath.Abs(filepath.Join("..", "..", "apps", "example"))
	if err != nil {
		t.Fatal(err)
	}
	a, err := appmgr.New(appmgr.Config{Name: "example", Dir: dir, Logger: discard})
	if err != nil {
		t.Fatalf("example app does not load: %v", err)
	}
	t.Cleanup(a.Close)
	s, err := New(Config{App: a, Logger: discard})
	if err != nil {
		t.Fatal(err)
	}

	if rec := get(s, "/"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Hello from Hoosier") {
		t.Errorf("/: status = %d, body = %q", rec.Code, rec.Body.String())
	}

	rec := get(s, "/hello/%3Cb%3Ebold%3C%3Eb%3E")
	if rec.Code != 200 {
		t.Fatalf("/hello: status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "<b>bold") {
		t.Errorf("param was not escaped: %q", rec.Body.String())
	}

	if rec := get(s, "/api/status"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"online"`) {
		t.Errorf("/api/status: status = %d, body = %q", rec.Code, rec.Body.String())
	}

	if rec := post(s, "/api/echo", "application/json", `{"x":1}`); rec.Code != 200 {
		t.Errorf("/api/echo: status = %d", rec.Code)
	}
	if rec := post(s, "/api/echo", "application/json", `nope`); rec.Code != http.StatusBadRequest {
		t.Errorf("/api/echo invalid JSON: status = %d, want 400", rec.Code)
	}
}
