package appmgr

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/objstore"
)

const uploadTestLua = `
app.post("/up", function(req)
	local f = req.files.file
	if not f then return res.text("no file", 400) end
	local info = storage.put("up/" .. req.form.name, f, { content_type = "text/plain" })
	return res.text(table.concat({ f.filename, f.size, f.content_type, info.size, req.form.title, #req.body }, "|"), 201)
end)

app.post("/echo", function(req) return res.text(#req.body .. ":" .. req.body) end)
app.post("/big",  function(req) return res.text(tostring(#req.body)) end, { max_body = 4000000 })
app.post("/tiny", function(req) return res.text("ok") end, { max_body = 10 })
app.post("/form", function(req) return res.text(req.form.a .. "/" .. req.form.b) end)
`

func newUploadTestApp(t *testing.T, lua string, grant *luaapi.StorageGrant, mut func(*Config)) (*App, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.lua"), []byte(lua), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Name:    "up",
		Dir:     dir,
		Storage: grant,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if mut != nil {
		mut(&cfg)
	}
	a, err := New(cfg)
	if err == nil {
		t.Cleanup(a.Close)
	}
	return a, err
}

func mustUploadApp(t *testing.T, grant *luaapi.StorageGrant, mut func(*Config)) *App {
	t.Helper()
	a, err := newUploadTestApp(t, uploadTestLua, grant, mut)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// multipartReq builds a browser-style form upload.
func multipartReq(t *testing.T, target, filename, fileType string, data []byte, fields map[string]string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="file"; filename="`+filename+`"`)
	if fileType != "" {
		h.Set("Content-Type", fileType)
	}
	pw, err := w.CreatePart(h)
	if err != nil {
		t.Fatal(err)
	}
	pw.Write(data)
	w.Close()
	r := httptest.NewRequest("POST", target, &buf)
	r.Header.Set("Content-Type", w.FormDataContentType())
	return r
}

func serveUpload(a *App, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w
}

func plainReq(target string, body io.Reader, length int64) *http.Request {
	r := httptest.NewRequest("POST", target, body)
	r.ContentLength = length
	return r
}

func TestMultipartUploadGoesToStorage(t *testing.T) {
	mem := objstore.NewMemory(0)
	a := mustUploadApp(t, &luaapi.StorageGrant{Store: mem}, nil)

	data := []byte("line one\nline two\n")
	r := multipartReq(t, "/up", "../../etc/passwd", "text/html", data, map[string]string{"name": "doc", "title": "My title"})
	w := serveUpload(a, r)
	if w.Code != 201 {
		t.Fatalf("status = %d, body %q", w.Code, w.Body.String())
	}
	// filename cleaned, the client's content type is only reported, size is real,
	// the form field arrived, and req.body is empty for a multipart body.
	want := "passwd|18|text/html|18|My title|0"
	if got := w.Body.String(); got != want {
		t.Errorf("response = %q, want %q", got, want)
	}
	o, err := mem.Get(r.Context(), "up/doc")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(o.Data, data) {
		t.Errorf("stored %q, want %q", o.Data, data)
	}
	if o.ContentType != "text/plain" {
		t.Errorf("stored content type = %q: the app chose text/plain, the client's text/html must not be used", o.ContentType)
	}
}

func TestMultipartFilesBeyondTheTextFieldLimit(t *testing.T) {
	mem := objstore.NewMemory(0)
	a := mustUploadApp(t, &luaapi.StorageGrant{Store: mem}, func(c *Config) { c.MaxBodyBytes = 8 << 20 })
	// Needs a route that takes this much; /big has its own max_body, but /up uses
	// the application default, which this test raised to 8 MiB.
	data := bytes.Repeat([]byte("x"), 3<<20)
	w := serveUpload(a, multipartReq(t, "/up", "big.bin", "", data, map[string]string{"name": "big", "title": "t"}))
	if w.Code != 201 {
		t.Fatalf("status = %d, body %q", w.Code, w.Body.String())
	}
	o, err := mem.Get(t.Context(), "up/big")
	if err != nil || len(o.Data) != len(data) {
		t.Errorf("stored %v, %v", o, err)
	}
}

func TestMultipartUploadOverTheStorageLimitIsRefusedByTheApp(t *testing.T) {
	mem := objstore.NewMemory(0)
	a := mustUploadApp(t, &luaapi.StorageGrant{Store: mem, MaxObjectBytes: 1000}, nil)
	w := serveUpload(a, multipartReq(t, "/up", "a.txt", "", make([]byte, 5000), map[string]string{"name": "x", "title": "t"}))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500: storage.put raises too_large and the handler does not catch it", w.Code)
	}
	if _, err := mem.Get(t.Context(), "up/x"); !errors.Is(err, objstore.ErrNotFound) {
		t.Errorf("an object over the limit was stored: %v", err)
	}
}

func TestMalformedMultipartIs400(t *testing.T) {
	a := mustUploadApp(t, &luaapi.StorageGrant{Store: objstore.NewMemory(0)}, nil)
	bad := func(path, ct, body string) int {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Content-Type", ct)
		return serveUpload(a, r).Code
	}
	if c := bad("/up", "multipart/form-data; boundary=B", "--B\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nunterminated"); c != 400 {
		t.Errorf("unterminated part: status %d, want 400", c)
	}
	if c := bad("/up", "multipart/form-data", "--B\r\n\r\n"); c != 400 {
		t.Errorf("no boundary parameter: status %d, want 400", c)
	}
	// The same bytes under another content type are just a body.
	if c := bad("/echo", "text/plain", "--B\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nunterminated"); c != 200 {
		t.Errorf("not multipart: status %d", c)
	}
}

func TestPerRouteMaxBody(t *testing.T) {
	a := mustUploadApp(t, nil, nil) // default limit 1 MiB

	if w := serveUpload(a, plainReq("/tiny", strings.NewReader("0123456789"), 10)); w.Code != 200 {
		t.Errorf("10 bytes on a max_body = 10 route: %d", w.Code)
	}
	if w := serveUpload(a, plainReq("/tiny", strings.NewReader("0123456789A"), 11)); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("11 bytes on a max_body = 10 route: %d, want 413", w.Code)
	}
	// Unknown length (chunked): the limit is found while reading.
	if w := serveUpload(a, plainReq("/tiny", strings.NewReader("0123456789A"), -1)); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("11 chunked bytes on a max_body = 10 route: %d, want 413", w.Code)
	}

	two := strings.Repeat("a", 2<<20)
	if w := serveUpload(a, plainReq("/echo", strings.NewReader(two), int64(len(two)))); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("2 MiB on a default route: %d, want 413", w.Code)
	}
	w := serveUpload(a, plainReq("/big", strings.NewReader(two), int64(len(two))))
	if w.Code != 200 || w.Body.String() != "2097152" {
		t.Errorf("2 MiB on a max_body = 4000000 route: %d %q", w.Code, w.Body.String())
	}
}

func TestInvalidMaxBodyFailsToLoad(t *testing.T) {
	for _, opt := range []string{"0", "-5", "1.5", "300000000", `"big"`} {
		lua := `app.post("/x", function(req) return res.text("ok") end, { max_body = ` + opt + ` })`
		if _, err := newUploadTestApp(t, lua, nil, nil); err == nil {
			t.Errorf("max_body = %s was accepted", opt)
		}
	}
	lua := `app.post("/x", function(req) return res.text("ok") end, { max_bdoy = 100 })`
	if _, err := newUploadTestApp(t, lua, nil, nil); err == nil {
		t.Error("a misspelled option name was accepted")
	}
}

type failReader struct{ t *testing.T }

func (f failReader) Read([]byte) (int, error) {
	f.t.Error("the body was read although its declared length is over the limit")
	return 0, io.EOF
}

func TestDeclaredLengthOverTheLimitIsRefusedWithoutReading(t *testing.T) {
	a := mustUploadApp(t, nil, nil)
	r := httptest.NewRequest("POST", "/echo", failReader{t})
	r.ContentLength = 5 << 20
	if w := serveUpload(a, r); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", w.Code)
	}
}

func TestBudgetReleasedAfterEveryRequest(t *testing.T) {
	bud := NewBudget(8 << 20)
	mem := objstore.NewMemory(0)
	a := mustUploadApp(t, &luaapi.StorageGrant{Store: mem}, func(c *Config) { c.UploadBudget = bud })

	serveUpload(a, plainReq("/echo", strings.NewReader("hello"), 5))
	serveUpload(a, plainReq("/echo", strings.NewReader("hello"), -1)) // chunked
	serveUpload(a, plainReq("/tiny", strings.NewReader("0123456789A"), 11))
	serveUpload(a, plainReq("/tiny", strings.NewReader("0123456789A"), -1))
	serveUpload(a, multipartReq(t, "/up", "a.txt", "", []byte("data"), map[string]string{"name": "n", "title": "t"}))
	r := httptest.NewRequest("POST", "/up", strings.NewReader("--B\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nx"))
	r.Header.Set("Content-Type", "multipart/form-data; boundary=B")
	serveUpload(a, r)
	if u := bud.Used(); u != 0 {
		t.Errorf("budget holds %d bytes after all requests finished", u)
	}
}

func TestBudgetBusyIs503AndNeverCharged(t *testing.T) {
	bud := NewBudget(1 << 20)
	a := mustUploadApp(t, nil, func(c *Config) { c.UploadBudget = bud })

	// Someone else holds almost everything.
	if !bud.TryReserve(bud.Limit() - 100) {
		t.Fatal("setup")
	}
	before := bud.Used()

	// 1 KiB needs 2 KiB (two copies); only 100 bytes are free.
	w := serveUpload(a, plainReq("/echo", strings.NewReader(strings.Repeat("a", 1024)), 1024))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "1" {
		t.Errorf("known length: status %d, Retry-After %q; want 503 and 1", w.Code, w.Header().Get("Retry-After"))
	}
	// Unknown length: runs out while reading.
	w = serveUpload(a, plainReq("/echo", strings.NewReader(strings.Repeat("a", 1024)), -1))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("chunked: status %d, want 503", w.Code)
	}
	if bud.Used() != before {
		t.Errorf("a refused request changed the budget: %d -> %d", before, bud.Used())
	}

	// When the other holder lets go, the same request works.
	bud.Release(bud.Limit() - 100)
	w = serveUpload(a, plainReq("/echo", strings.NewReader("abc"), 3))
	if w.Code != 200 || w.Body.String() != "3:abc" {
		t.Errorf("after release: %d %q", w.Code, w.Body.String())
	}
	if bud.Used() != 100-100+0 && bud.Used() != 0 {
		t.Errorf("budget = %d at the end", bud.Used())
	}
}

func TestBodyThatCanNeverFitTheBudgetIs413(t *testing.T) {
	bud := NewBudget(1 << 20) // 1 MiB: bodies up to 512 KiB fit (two copies)
	a := mustUploadApp(t, nil, func(c *Config) { c.UploadBudget = bud; c.MaxBodyBytes = 4 << 20 })

	big := strings.Repeat("a", 600<<10)
	if w := serveUpload(a, plainReq("/echo", strings.NewReader(big), int64(len(big)))); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("declared 600 KiB: status %d, want 413 (no waiting would ever help)", w.Code)
	}
	if w := serveUpload(a, plainReq("/echo", strings.NewReader(big), -1)); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("chunked 600 KiB: status %d, want 413", w.Code)
	}
	ok := strings.Repeat("a", 400<<10)
	if w := serveUpload(a, plainReq("/echo", strings.NewReader(ok), int64(len(ok)))); w.Code != 200 {
		t.Errorf("400 KiB: status %d, want 200", w.Code)
	}
	if bud.Used() != 0 {
		t.Errorf("budget = %d at the end", bud.Used())
	}
}

func TestUrlencodedFormsAreUnchanged(t *testing.T) {
	a := mustUploadApp(t, nil, nil)
	r := httptest.NewRequest("POST", "/form", strings.NewReader("a=1&b=two"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := serveUpload(a, r)
	if w.Code != 200 || w.Body.String() != "1/two" {
		t.Errorf("urlencoded form: %d %q", w.Code, w.Body.String())
	}
	// Multipart text fields land in req.form the same way.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("a", "x")
	mw.WriteField("b", "y")
	mw.Close()
	r = httptest.NewRequest("POST", "/form", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w = serveUpload(a, r)
	if w.Code != 200 || w.Body.String() != "x/y" {
		t.Errorf("multipart text fields: %d %q", w.Code, w.Body.String())
	}
}

func TestUploadsDoNotTouchTheDisk(t *testing.T) {
	// net/http's form parser spills large parts to os.TempDir(); ours must not.
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	a := mustUploadApp(t, &luaapi.StorageGrant{Store: objstore.NewMemory(0)}, func(c *Config) { c.MaxBodyBytes = 64 << 20; c.UploadBudget = NewBudget(256 << 20) })
	data := bytes.Repeat([]byte("y"), 40<<20) // far over net/http's 32 MiB in-memory threshold
	w := serveUpload(a, multipartReq(t, "/up", "huge.bin", "", data, map[string]string{"name": "h", "title": "t"}))
	if w.Code != http.StatusInternalServerError && w.Code != 201 {
		t.Fatalf("status = %d", w.Code)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("the upload left %d entries in the temporary directory", len(entries))
	}
}
