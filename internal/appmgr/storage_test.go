package appmgr

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/objstore"
)

const storageTestAppLua = `
app.get("/f/:name", function(req)
	local o = storage.get("files/" .. req.params.name)
	if not o then return res.text("missing", 404) end
	return res.file(o, { filename = req.query.dl })
end)

app.post("/f/:name", function(req)
	local info = storage.put("files/" .. req.params.name, req.body, { content_type = req.query.type })
	return res.text(info.etag, 201)
end)
`

// newStorageTestApp loads an application whose handlers use storage and
// res.file. grant may be nil (an application without a storage grant).
func newStorageTestApp(t *testing.T, lua string, grant *luaapi.StorageGrant) *App {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.lua"), []byte(lua), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{
		Name:    "files",
		Dir:     dir,
		Storage: grant,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return a
}

func storageDo(a *App, method, target, body string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w
}

func TestResFileThroughServeHTTP(t *testing.T) {
	mem := objstore.NewMemory(0)
	a := newStorageTestApp(t, storageTestAppLua, &luaapi.StorageGrant{Store: mem})

	w := storageDo(a, "POST", "/f/a.png?type=image/png", "PNGDATA", nil)
	if w.Code != 201 {
		t.Fatalf("upload status = %d, body %q", w.Code, w.Body.String())
	}
	etag := w.Body.String()
	if etag == "" {
		t.Fatal("put returned no etag")
	}

	w = storageDo(a, "GET", "/f/a.png", "", nil)
	if w.Code != 200 || w.Body.String() != "PNGDATA" {
		t.Fatalf("GET = %d %q", w.Code, w.Body.String())
	}
	h := w.Result().Header
	for k, v := range map[string]string{
		"Content-Type":            "image/png",
		"Content-Disposition":     "inline",
		"Content-Security-Policy": "sandbox",
		"Cache-Control":           "private",
		"Etag":                    etag,
		"Content-Length":          "7",
	} {
		if got := h.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}

	// The object really lives in the store, under the key the app chose.
	if o, err := mem.Get(context.Background(), "files/a.png"); err != nil || string(o.Data) != "PNGDATA" {
		t.Errorf("store has %v, %v", o, err)
	}

	w = storageDo(a, "GET", "/f/a.png?dl=photo.png", "", nil)
	if got := w.Result().Header.Get("Content-Disposition"); !strings.HasPrefix(got, "inline") || !strings.Contains(got, "filename=photo.png") {
		t.Errorf("Content-Disposition = %q", got)
	}

	if w := storageDo(a, "GET", "/f/missing.png", "", nil); w.Code != 404 {
		t.Errorf("missing file = %d, want the app's own 404", w.Code)
	}
}

func TestResFileAnswersIfNoneMatchWith304(t *testing.T) {
	a := newStorageTestApp(t, storageTestAppLua, &luaapi.StorageGrant{Store: objstore.NewMemory(0)})
	etag := storageDo(a, "POST", "/f/a.png?type=image/png", "PNGDATA", nil).Body.String()

	for name, inm := range map[string]string{
		"exact":    etag,
		"weak":     "W/" + etag,
		"list":     `"nope", ` + etag,
		"wildcard": "*",
	} {
		w := storageDo(a, "GET", "/f/a.png", "", map[string]string{"If-None-Match": inm})
		if w.Code != http.StatusNotModified {
			t.Errorf("%s: status = %d, want 304", name, w.Code)
			continue
		}
		if w.Body.Len() != 0 {
			t.Errorf("%s: a 304 must have no body, got %q", name, w.Body.String())
		}
		h := w.Result().Header
		if h.Get("Etag") != etag || h.Get("Cache-Control") != "private" {
			t.Errorf("%s: a 304 must keep the validators and Cache-Control: %v", name, h)
		}
		if h.Get("Content-Type") != "" || h.Get("Content-Disposition") != "" {
			t.Errorf("%s: a 304 must not describe a body: %v", name, h)
		}
	}

	// A different tag, and a request that is not a read, get the full response.
	if w := storageDo(a, "GET", "/f/a.png", "", map[string]string{"If-None-Match": `"other"`}); w.Code != 200 {
		t.Errorf("different etag: status = %d, want 200", w.Code)
	}
	w := storageDo(a, "HEAD", "/f/a.png", "", map[string]string{"If-None-Match": etag})
	if w.Code != http.StatusNotModified {
		t.Errorf("HEAD with a matching tag = %d, want 304", w.Code)
	}
	// (A recorder keeps the body of a HEAD response; the real server drops it.)
	if w := storageDo(a, "HEAD", "/f/a.png", "", nil); w.Code != 200 {
		t.Errorf("HEAD = %d, want 200", w.Code)
	}
}

func TestRiskyUploadIsAnAttachmentThroughServeHTTP(t *testing.T) {
	a := newStorageTestApp(t, storageTestAppLua, &luaapi.StorageGrant{Store: objstore.NewMemory(0)})
	storageDo(a, "POST", "/f/page.html?type=text/html", "<script>alert(1)</script>", nil)
	w := storageDo(a, "GET", "/f/page.html", "", nil)
	h := w.Result().Header
	if !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") {
		t.Errorf("Content-Disposition = %q, want attachment", h.Get("Content-Disposition"))
	}
	if h.Get("Content-Security-Policy") != "sandbox" {
		t.Errorf("Content-Security-Policy = %q", h.Get("Content-Security-Policy"))
	}
}

func TestApplicationWithoutAGrantHasNoStorage(t *testing.T) {
	a := newStorageTestApp(t, `
		app.get("/", function(req)
			return res.text(tostring(storage == nil) .. " " .. tostring(res.file == nil))
		end)
	`, nil)
	w := storageDo(a, "GET", "/", "", nil)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != "true true" {
		t.Errorf("GET / = %d %q, want 200 \"true true\"", w.Code, w.Body.String())
	}
}

func TestEtagMatches(t *testing.T) {
	cases := []struct {
		inm, etag string
		want      bool
	}{
		{`"a"`, `"a"`, true},
		{`W/"a"`, `"a"`, true},
		{`"a"`, `W/"a"`, true},
		{` "b" , "a" `, `"a"`, true},
		{`*`, `"a"`, true},
		{`"b"`, `"a"`, false},
		{``, `"a"`, false},
		{`"a"`, ``, false},
		{`*`, ``, false},
		{`"a`, `"a"`, false},
	}
	for _, c := range cases {
		if got := etagMatches(c.inm, c.etag); got != c.want {
			t.Errorf("etagMatches(%q, %q) = %v, want %v", c.inm, c.etag, got, c.want)
		}
	}
}
