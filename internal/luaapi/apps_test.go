package luaapi

import (
	"context"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"
)

func appsOpts(t *testing.T, src string) *lua.LTable {
	t.Helper()
	L := lua.NewState()
	t.Cleanup(L.Close)
	if err := L.DoString("return " + src); err != nil {
		t.Fatalf("bad test table %s: %v", src, err)
	}
	tbl, ok := L.Get(-1).(*lua.LTable)
	if !ok {
		t.Fatalf("%s is not a table", src)
	}
	return tbl
}

func TestValidateCallPath(t *testing.T) {
	good := []string{"/", "/a", "/a/b/c", "/api/items/42", "/with space", "/100%"}
	for _, p := range good {
		if err := ValidateCallPath(p); err != nil {
			t.Errorf("ValidateCallPath(%q) = %v, want nil", p, err)
		}
	}
	bad := []string{"", "a", "relative/path", "/a?x=1", "/a#frag", "/a/../b", "/a/./b", "/..", "/a\x00b", "/a\nb", "/a\x7fb", "/" + strings.Repeat("x", 3000)}
	for _, p := range bad {
		if err := ValidateCallPath(p); err == nil {
			t.Errorf("ValidateCallPath(%q) = nil, want an error", p)
		}
	}
}

func TestBuildCallRequestValid(t *testing.T) {
	req, err := buildCallRequest("GET", "/items", nil)
	if err != nil {
		t.Fatal(err)
	}
	if req.Method != "GET" || req.Path != "/items" || req.Body != nil {
		t.Errorf("unexpected request %+v", req)
	}

	opts := appsOpts(t, `{ query = { q = "x y", n = 3, flag = true }, headers = { ["X-Thing"] = "1" } }`)
	req, err = buildCallRequest("GET", "/search", opts)
	if err != nil {
		t.Fatal(err)
	}
	if req.Query.Get("q") != "x y" || req.Query.Get("n") != "3" || req.Query.Get("flag") != "true" {
		t.Errorf("query = %v", req.Query)
	}
	if req.Header.Get("X-Thing") != "1" {
		t.Errorf("headers = %v", req.Header)
	}

	req, err = buildCallRequest("POST", "/items", appsOpts(t, `{ json = { name = "a" } }`))
	if err != nil {
		t.Fatal(err)
	}
	if string(req.Body) != `{"name":"a"}` {
		t.Errorf("json body = %q", req.Body)
	}
	if !strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") {
		t.Errorf("content type = %q", req.Header.Get("Content-Type"))
	}

	req, err = buildCallRequest("POST", "/raw", appsOpts(t, `{ body = "a=1", headers = { ["Content-Type"] = "application/x-www-form-urlencoded" } }`))
	if err != nil {
		t.Fatal(err)
	}
	if string(req.Body) != "a=1" || req.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		t.Errorf("raw body request = %+v", req)
	}
}

func TestBuildCallRequestRejects(t *testing.T) {
	tests := []struct {
		name, method, path, opts string
	}{
		{"unknown method", "TRACE", "/a", ""},
		{"bad path", "GET", "/a?b=1", ""},
		{"unknown option", "GET", "/a", `{ nope = 1 }`},
		{"non-string option key", "GET", "/a", `{ 1 }`},
		{"body and json", "POST", "/a", `{ body = "x", json = { a = 1 } }`},
		{"body on GET", "GET", "/a", `{ body = "x" }`},
		{"json on HEAD", "HEAD", "/a", `{ json = { a = 1 } }`},
		{"body not a string", "POST", "/a", `{ body = 5 }`},
		{"query not a table", "GET", "/a", `{ query = "x" }`},
		{"query value a table", "GET", "/a", `{ query = { a = {} } }`},
		{"headers not a table", "GET", "/a", `{ headers = "x" }`},
		{"forbidden header", "GET", "/a", `{ headers = { Host = "evil" } }`},
		{"forbidden header, other case", "GET", "/a", `{ headers = { ["content-length"] = "5" } }`},
		{"bad header name", "GET", "/a", `{ headers = { ["Bad Name"] = "x" } }`},
		{"header value with newline", "GET", "/a", "{ headers = { X = \"a\\nb\" } }"},
		{"json not encodable", "POST", "/a", `{ json = { f = print } }`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts *lua.LTable
			if tt.opts != "" {
				opts = appsOpts(t, tt.opts)
			}
			if _, err := buildCallRequest(tt.method, tt.path, opts); err == nil {
				t.Errorf("buildCallRequest(%s %s %s) = nil error, want an error", tt.method, tt.path, tt.opts)
			}
		})
	}
}

func TestCallContextHelpers(t *testing.T) {
	ctx := context.Background()
	if CallDepth(ctx) != 0 || CallerName(ctx) != "" {
		t.Fatal("a plain context must look like an external request")
	}
	ctx = WithCall(ctx, "shop", 2)
	if CallDepth(ctx) != 2 || CallerName(ctx) != "shop" {
		t.Errorf("depth=%d caller=%q", CallDepth(ctx), CallerName(ctx))
	}
}
