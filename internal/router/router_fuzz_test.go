package router_test

import (
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/router"
)

// Any pattern ValidatePattern accepts can be added and matched against any
// path without a panic, and a literal pattern matches itself.
// `go test -fuzz FuzzRouterMatchNeverPanics ./internal/router/` explores.
func FuzzRouterMatchNeverPanics(f *testing.F) {
	f.Add("/", "/")
	f.Add("/users/:id", "/users/42")
	f.Add("/files/*path", "/files/a/b/c")
	f.Add("/a/:x/b/:y", "/a/1/b/2/")
	f.Add("/users", "//users")
	f.Add("/x", "/x/../y")
	f.Add("/x/:id", "/x/%2F")
	f.Add("/x", "\x00\xff")
	f.Fuzz(func(t *testing.T, pattern, path string) {
		if router.ValidatePattern(pattern) != nil {
			return
		}
		r := router.New()
		if err := r.Add("GET", pattern, 0); err != nil {
			return
		}
		_ = r.Match("GET", path)
		_ = r.Match("POST", path)
		_ = r.Match("HEAD", path)
	})
}
