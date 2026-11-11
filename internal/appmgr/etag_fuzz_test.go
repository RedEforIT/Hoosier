package appmgr

import "testing"

// etagMatches reads a header an attacker controls. It must never panic, never
// match an empty etag, and always match "*" against a real one.
// `go test -fuzz FuzzEtagMatchesNeverPanics ./internal/appmgr/` explores.
func FuzzEtagMatchesNeverPanics(f *testing.F) {
	f.Add(`"abc"`, `"abc"`)
	f.Add(`W/"abc", "def"`, `"def"`)
	f.Add(`*`, `"x"`)
	f.Add(``, `"x"`)
	f.Add(`"a",,, "b"`, ``)
	f.Add("\x00\xff,W/,W/W/", `W/"q"`)
	f.Fuzz(func(t *testing.T, header, etag string) {
		got := etagMatches(header, etag)
		if etag == "" && got {
			t.Fatalf("an empty etag matched %q", header)
		}
		if header == "*" && etag != "" && !got {
			t.Fatalf("* did not match %q", etag)
		}
	})
}
