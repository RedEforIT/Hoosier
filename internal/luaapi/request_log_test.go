package luaapi

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/luavm"
)

// reqTestState returns a sandboxed state with every module installed.
func reqTestState(t *testing.T, lg *slog.Logger) *lua.LState {
	t.Helper()
	L := luavm.New(t.TempDir())
	t.Cleanup(L.Close)
	Install(L, Deps{Logger: lg})
	return L
}

func evalString(t *testing.T, L *lua.LState, expr string) string {
	t.Helper()
	if err := L.DoString("result = " + expr); err != nil {
		t.Fatalf("lua error: %v", err)
	}
	return L.GetGlobal("result").String()
}

func TestBuildRequestFields(t *testing.T) {
	L := reqTestState(t, nil)
	body := "name=a&name=b"
	r := httptest.NewRequest("POST", "/a/b?x=1&x=2&y=%3Cz", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	r.Header.Add("X-Multi", "1")
	r.Header.Add("X-Multi", "2")
	r.Host = "example.test"
	r.RemoteAddr = "192.0.2.1:1234"

	L.SetGlobal("req", BuildRequest(L, r, map[string]string{"id": "7"}, []byte(body)))

	got := evalString(t, L, `table.concat({
		req.method, req.path, req.host, req.remote_addr,
		req.params.id, req.query.x, req.query.y,
		req.form.name, req.headers["x-multi"], req.body,
	}, "|")`)
	want := "POST|/a/b|example.test|192.0.2.1|7|1|<z|a|1, 2|name=a&name=b"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestBuildRequestHeadersAreLowerCase(t *testing.T) {
	L := reqTestState(t, nil)
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Custom-Thing", "v")
	L.SetGlobal("req", BuildRequest(L, r, nil, nil))
	if got := evalString(t, L, `req.headers["x-custom-thing"]`); got != "v" {
		t.Errorf("got %q", got)
	}
	if got := evalString(t, L, `tostring(req.headers["X-Custom-Thing"])`); got != "nil" {
		t.Errorf("mixed-case key should not exist, got %q", got)
	}
}

func TestBuildRequestFormOnlyForURLEncoded(t *testing.T) {
	L := reqTestState(t, nil)
	r := httptest.NewRequest("POST", "/", strings.NewReader("name=a"))
	r.Header.Set("Content-Type", "application/json")
	L.SetGlobal("req", BuildRequest(L, r, nil, []byte("name=a")))
	if got := evalString(t, L, `tostring(req.form.name)`); got != "nil" {
		t.Errorf("form parsed for non-form content type: %q", got)
	}
}

func TestBuildRequestEmptyTablesAreUsable(t *testing.T) {
	L := reqTestState(t, nil)
	r := httptest.NewRequest("GET", "/", nil)
	L.SetGlobal("req", BuildRequest(L, r, nil, nil))
	got := evalString(t, L, `type(req.params) .. type(req.query) .. type(req.form) .. type(req.headers)`)
	if got != "tabletabletabletable" {
		t.Errorf("got %q", got)
	}
}

func TestBuildRequestRemoteAddrWithoutPort(t *testing.T) {
	L := reqTestState(t, nil)
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "@"
	L.SetGlobal("req", BuildRequest(L, r, nil, nil))
	if got := evalString(t, L, `req.remote_addr`); got != "@" {
		t.Errorf("got %q", got)
	}
}

func TestLogModule(t *testing.T) {
	var buf bytes.Buffer
	lg := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	L := reqTestState(t, lg)

	if err := L.DoString(`
		log.debug("d-msg")
		log.info("hello", { user = "bob" })
		log.warn("w-msg", { n = 5 })
		log.error("e-msg")
		log.info("no-table", "ignored")
	`); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"d-msg", "hello", "user=bob", "level=WARN", "n=5", "level=ERROR", "no-table"} {
		if !strings.Contains(out, want) {
			t.Errorf("log output missing %q:\n%s", want, out)
		}
	}
}

func TestLogRequiresMessage(t *testing.T) {
	L := reqTestState(t, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	if err := L.DoString(`log.info()`); err == nil {
		t.Error("expected an error when no message is given")
	}
}

func TestLogFieldCap(t *testing.T) {
	var buf bytes.Buffer
	lg := slog.New(slog.NewTextHandler(&buf, nil))
	L := reqTestState(t, lg)
	if err := L.DoString(`
		local fields = {}
		for i = 1, 40 do fields["k" .. i] = i end
		log.info("many", fields)
	`); err != nil {
		t.Fatal(err)
	}
	n := len(regexp.MustCompile(`\bk\d+=`).FindAllString(buf.String(), -1))
	if n == 0 || n > maxLogFields {
		t.Errorf("logged %d fields, want 1..%d", n, maxLogFields)
	}
}
