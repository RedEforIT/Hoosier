package appmgr

import "strings"

// etagMatches reports whether an If-None-Match header value matches etag. It
// uses the weak comparison RFC 9110 prescribes for If-None-Match: "W/" prefixes
// are ignored. "*" matches any current representation. An empty etag never
// matches.
func etagMatches(ifNoneMatch, etag string) bool {
	if etag == "" || strings.TrimSpace(ifNoneMatch) == "" {
		return false
	}
	if strings.TrimSpace(ifNoneMatch) == "*" {
		return true
	}
	want := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	for _, part := range strings.Split(ifNoneMatch, ",") {
		if strings.TrimPrefix(strings.TrimSpace(part), "W/") == want {
			return true
		}
	}
	return false
}
