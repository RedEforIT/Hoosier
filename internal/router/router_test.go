package router

import (
	"reflect"
	"testing"
)

func build(t *testing.T) *Router {
	t.Helper()
	r := New()
	routes := []struct {
		method, pattern string
		idx             int
	}{
		{"GET", "/", 0},
		{"GET", "/users/:id", 1},
		{"POST", "/users/:id", 2},
		{"GET", "/files/*path", 3},
		{"GET", "/about", 4},
	}
	for _, rt := range routes {
		if err := r.Add(rt.method, rt.pattern, rt.idx); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestMatch(t *testing.T) {
	r := build(t)
	tests := []struct {
		method, path string
		found        bool
		idx          int
		params       map[string]string
	}{
		{"GET", "/", true, 0, map[string]string{}},
		{"GET", "/about", true, 4, map[string]string{}},
		{"GET", "/about/", true, 4, map[string]string{}},
		{"GET", "/users/42", true, 1, map[string]string{"id": "42"}},
		{"POST", "/users/42", true, 2, map[string]string{"id": "42"}},
		{"HEAD", "/users/42", true, 1, map[string]string{"id": "42"}},
		{"GET", "/files/a/b/c.txt", true, 3, map[string]string{"path": "a/b/c.txt"}},
		{"GET", "/files", true, 3, map[string]string{"path": ""}},
		{"GET", "/nope", false, 0, nil},
		{"GET", "/users", false, 0, nil},
		{"GET", "/users/1/extra", false, 0, nil},
		{"GET", "//about", false, 0, nil},
		{"GET", "about", false, 0, nil},
	}
	for _, tc := range tests {
		got := r.Match(tc.method, tc.path)
		if got.Found != tc.found {
			t.Errorf("%s %s: found = %v, want %v", tc.method, tc.path, got.Found, tc.found)
			continue
		}
		if !tc.found {
			continue
		}
		if got.Index != tc.idx {
			t.Errorf("%s %s: index = %d, want %d", tc.method, tc.path, got.Index, tc.idx)
		}
		if !reflect.DeepEqual(got.Params, tc.params) {
			t.Errorf("%s %s: params = %v, want %v", tc.method, tc.path, got.Params, tc.params)
		}
	}
}

func TestMethodNotAllowed(t *testing.T) {
	r := build(t)
	got := r.Match("DELETE", "/users/1")
	if got.Found || !got.MethodNotAllowed {
		t.Fatalf("want 405, got %+v", got)
	}
	want := []string{"GET", "HEAD", "POST"}
	if !reflect.DeepEqual(got.Allow, want) {
		t.Errorf("Allow = %v, want %v", got.Allow, want)
	}
	if got := r.Match("DELETE", "/nowhere"); got.MethodNotAllowed || got.Found {
		t.Errorf("unknown path should be a plain 404, got %+v", got)
	}
}

func TestInvalidPatterns(t *testing.T) {
	bad := []string{"", "users", "/users/", "/a//b", "/a/:", "/a/:1x", "/a/*rest/more", "/a/:x/:x", "/a/b:c", "/a/*"}
	for _, p := range bad {
		if err := ValidatePattern(p); err == nil {
			t.Errorf("ValidatePattern(%q) = nil, want error", p)
		}
	}
	good := []string{"/", "/a", "/a/:id", "/a/:id/b", "/files/*path"}
	for _, p := range good {
		if err := ValidatePattern(p); err != nil {
			t.Errorf("ValidatePattern(%q) = %v", p, err)
		}
	}
}

func TestDuplicateRoute(t *testing.T) {
	r := New()
	if err := r.Add("GET", "/x", 0); err != nil {
		t.Fatal(err)
	}
	if err := r.Add("GET", "/x", 1); err == nil {
		t.Error("expected duplicate error")
	}
	if err := r.Add("POST", "/x", 2); err != nil {
		t.Errorf("same path, different method should be fine: %v", err)
	}
}
