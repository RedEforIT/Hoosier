package objstore

import (
	"regexp"
	"strings"
)

const (
	// MaxKeyBytes is the longest key (or prefix) accepted.
	MaxKeyBytes = 512
	// MaxContentTypeBytes is the longest content type accepted.
	MaxContentTypeBytes = 255
	// DefaultContentType is stored when the caller gives none.
	DefaultContentType = "application/octet-stream"
)

// segmentOK reports whether s is one path segment of a key: A-Za-z0-9._-,
// not empty, not "." and not "..".
func segmentOK(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// ValidKey checks an object key: 1 to 512 bytes, segments made of
// A-Za-z0-9._- separated by "/", no empty segment, no "." or "..", no leading
// or trailing "/".
func ValidKey(key string) error {
	if key == "" || len(key) > MaxKeyBytes {
		return invalidf("key must be 1 to %d bytes", MaxKeyBytes)
	}
	for _, seg := range strings.Split(key, "/") {
		if !segmentOK(seg) {
			return invalidf("key has an invalid segment")
		}
	}
	return nil
}

// ValidPrefix checks a listing prefix. It follows the key rules, except that
// it may be empty, may end in "/", and its last segment may be partial.
func ValidPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	if len(prefix) > MaxKeyBytes {
		return invalidf("prefix must be at most %d bytes", MaxKeyBytes)
	}
	segs := strings.Split(prefix, "/")
	for i, seg := range segs {
		if i == len(segs)-1 && seg == "" {
			continue // trailing slash
		}
		if !segmentOK(seg) {
			return invalidf("prefix has an invalid segment")
		}
	}
	return nil
}

var contentTypeRE = regexp.MustCompile(
	`^[A-Za-z0-9!#$&^_.+-]+/[A-Za-z0-9!#$&^_.+-]+` +
		`(; ?[A-Za-z0-9_-]+=("[^"\x00-\x1f\x7f]*"|[A-Za-z0-9!#$&^_.+-]+))*$`)

// normalizeContentType returns ct, or the default when it is empty, or an
// invalid error. The check also keeps control characters (header injection)
// out of anything that is later sent as a Content-Type.
func normalizeContentType(ct string) (string, error) {
	if ct == "" {
		return DefaultContentType, nil
	}
	if len(ct) > MaxContentTypeBytes || !contentTypeRE.MatchString(ct) {
		return "", invalidf("content type is not valid")
	}
	return ct, nil
}
