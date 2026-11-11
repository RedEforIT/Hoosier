package objstore

import (
	"strings"
	"testing"
)

// Whatever the bytes are, a key that ValidKey accepts must satisfy the rules
// that confinement relies on: no traversal, no empty segments, a safe alphabet.
// `go test` runs the seeds; `go test -fuzz FuzzObjstoreKeyRules ./internal/objstore/` explores.
func FuzzObjstoreKeyRules(f *testing.F) {
	for _, s := range []string{
		"a", "a/b", "avatars/abc-123_x.png", "", "/", "a//b", "a/", "/a", ".", "..", "a/../b",
		"a/./b", "a b", "a\x00b", "é", "a\\b", "%2e%2e/x", strings.Repeat("a", 512), strings.Repeat("a", 513),
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if err := ValidKey(s); err == nil {
			if len(s) < 1 || len(s) > MaxKeyBytes {
				t.Fatalf("accepted key of %d bytes", len(s))
			}
			if strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") || strings.Contains(s, "//") {
				t.Fatalf("accepted key with a bad slash: %q", s)
			}
			for _, seg := range strings.Split(s, "/") {
				if seg == "" || seg == "." || seg == ".." {
					t.Fatalf("accepted key with segment %q: %q", seg, s)
				}
			}
			for i := 0; i < len(s); i++ {
				c := s[i]
				ok := c == '/' || c == '.' || c == '_' || c == '-' ||
					(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
				if !ok {
					t.Fatalf("accepted key with byte %#x: %q", c, s)
				}
			}
			// Every valid key is also a valid listing prefix.
			if err := ValidPrefix(s); err != nil {
				t.Fatalf("valid key %q rejected as a prefix: %v", s, err)
			}
		}
		if err := ValidPrefix(s); err == nil {
			if len(s) > MaxKeyBytes {
				t.Fatalf("accepted prefix of %d bytes", len(s))
			}
			for _, seg := range strings.Split(s, "/") {
				if seg == ".." || seg == "." {
					t.Fatalf("accepted prefix with segment %q: %q", seg, s)
				}
			}
			if strings.Contains(s, "//") || strings.HasPrefix(s, "/") {
				t.Fatalf("accepted prefix with a bad slash: %q", s)
			}
		}
	})
}
