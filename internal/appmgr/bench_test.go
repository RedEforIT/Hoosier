package appmgr

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// Baseline benchmarks for the current VM (gopher-lua), measured through the
// real request pipeline: routing, a pooled sandboxed state, the handler, and
// response writing. They are the reference for the gopher-lua vs golua spike.
//
//	go test -run '^$' -bench . -benchmem ./internal/appmgr/
//	go test -run '^$' -bench . -benchmem -cpu 1,4,8 ./internal/appmgr/
//
// The pool size follows GOMAXPROCS, so -cpu changes both the parallelism and
// the number of Lua states.

const benchAppLua = `
app.get("/hello", function(req) return "hello" end)

-- html builder: 100 list items, classes and escaping
app.get("/page", function(req)
    local rows = {}
    for i = 1, 100 do rows[i] = i end
    return html.page {
        title = "Bench",
        html.ul(html.each(rows, function(i)
            return html.li { class = html.classes("row", { odd = i % 2 == 1 }), "item ", i }
        end)),
    }
end)

-- table building plus JSON encoding: 100 small objects
app.get("/json", function(req)
    local items = {}
    for i = 1, 100 do items[i] = { id = i, name = "item " .. i, tags = { "a", "b" } } end
    return json({ items = items })
end)

-- pure VM speed: recursive calls and arithmetic, no Go calls
app.get("/cpu", function(req)
    local function fib(n) if n < 2 then return n end return fib(n - 1) + fib(n - 2) end
    return tostring(fib(22))
end)

-- string library: formatting and joining
app.get("/strings", function(req)
    local parts = {}
    for i = 1, 500 do parts[#parts + 1] = string.format("%05d:%s", i, string.rep("x", 10)) end
    return table.concat(parts, ",")
end)
`

func benchApp(b *testing.B) *App {
	b.Helper()
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.lua"), []byte(benchAppLua), 0o644); err != nil {
		b.Fatal(err)
	}
	a, err := New(Config{Name: "bench", Dir: dir, Logger: discard})
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	b.Cleanup(a.Close)
	return a
}

func benchGET(b *testing.B, path string) {
	a := benchApp(b)
	// One request first, so a failing handler is reported once and clearly
	// instead of as a meaningless timing.
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		b.Fatalf("GET %s: status %d, body %q", path, rec.Code, rec.Body.String())
	}
	b.SetBytes(int64(rec.Body.Len()))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			rec := httptest.NewRecorder()
			a.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				b.Errorf("GET %s: status %d", path, rec.Code)
				return
			}
		}
	})
}

func BenchmarkHello(b *testing.B)    { benchGET(b, "/hello") }
func BenchmarkHTMLPage(b *testing.B) { benchGET(b, "/page") }
func BenchmarkJSON(b *testing.B)     { benchGET(b, "/json") }
func BenchmarkCPU(b *testing.B)      { benchGET(b, "/cpu") }
func BenchmarkStrings(b *testing.B)  { benchGET(b, "/strings") }
