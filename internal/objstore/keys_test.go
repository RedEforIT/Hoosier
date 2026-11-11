package objstore

import (
	"strings"
	"testing"
)

func TestValidKey(t *testing.T) {
	good := []string{
		"a", "a.b", "avatars/abc_DEF-123.png", "a/b/c", strings.Repeat("a", MaxKeyBytes),
		"..a", "a..b", ".hidden",
	}
	for _, k := range good {
		if err := ValidKey(k); err != nil {
			t.Errorf("ValidKey(%.40q) = %v, want ok", k, err)
		}
	}
	bad := []string{
		"", "/a", "a/", "a//b", ".", "..", "a/../b", "a/./b", "a b", `a\b`, "é",
		"a\x00b", "a?b", "a%2e", "a\nb", "a:b", strings.Repeat("a", MaxKeyBytes+1),
	}
	for _, k := range bad {
		err := ValidKey(k)
		if err == nil {
			t.Errorf("ValidKey(%.40q) = nil, want error", k)
			continue
		}
		if KindOf(err) != KindInvalid {
			t.Errorf("ValidKey(%.40q) kind = %q, want invalid", k, KindOf(err))
		}
	}
}

func TestValidPrefix(t *testing.T) {
	for _, p := range []string{"", "a", "a/", "a/b", "a/b/", "avatars/ab"} {
		if err := ValidPrefix(p); err != nil {
			t.Errorf("ValidPrefix(%q) = %v, want ok", p, err)
		}
	}
	for _, p := range []string{"/", "/a", "a//", "a//b", "..", "a/../", "a b", strings.Repeat("a", MaxKeyBytes+1)} {
		if err := ValidPrefix(p); err == nil {
			t.Errorf("ValidPrefix(%.40q) = nil, want error", p)
		}
	}
}

func TestNormalizeContentType(t *testing.T) {
	if ct, err := normalizeContentType(""); err != nil || ct != DefaultContentType {
		t.Errorf("empty = %q, %v; want default", ct, err)
	}
	for _, ct := range []string{"text/plain", "image/png", "text/html; charset=utf-8", "application/vnd.api+json"} {
		if got, err := normalizeContentType(ct); err != nil || got != ct {
			t.Errorf("%q = %q, %v; want unchanged", ct, got, err)
		}
	}
	for _, ct := range []string{
		"text", "text/", "/plain", "text/plain; ", "text/pl ain",
		"text/plain\r\nX-Evil: 1", "text/plain\n", strings.Repeat("a", MaxContentTypeBytes) + "/b",
	} {
		if _, err := normalizeContentType(ct); err == nil {
			t.Errorf("%.40q accepted, want error", ct)
		}
	}
}
