package appmgr

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCustomEntryFile(t *testing.T) {
	dir := t.TempDir()
	// app.lua must NOT be used when another entry point is configured.
	if err := os.WriteFile(filepath.Join(dir, "app.lua"), []byte(`error("wrong entry file")`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.lua"), []byte(`
app.get("/ping", function(req)
    return json({ pong = true })
end)
`), 0o600); err != nil {
		t.Fatal(err)
	}

	a, err := New(Config{Name: "t", Dir: dir, Entry: "main.lua"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer a.Close()

	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ping", nil))
	res := rec.Result()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), "pong") {
		t.Fatalf("got %d %q, want 200 with pong", res.StatusCode, body)
	}
}

func TestMissingCustomEntryFileNamesIt(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.lua"), []byte(``), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := New(Config{Name: "t", Dir: dir, Entry: "missing.lua"})
	if err == nil {
		t.Fatal("expected an error for a missing entry file")
	}
	if !strings.Contains(err.Error(), "missing.lua") {
		t.Fatalf("error %q should name missing.lua", err)
	}
}
