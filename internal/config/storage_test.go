package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const storageOK = `
[[storage]]
name = "files"
endpoint = "https://s3.eu-central-1.amazonaws.com"
region = "eu-central-1"
bucket = "hoosier-prod"
prefix = "apps/"
access_key_env = "HOOSIER_S3_ACCESS_KEY"
secret_key_env = "HOOSIER_S3_SECRET_KEY"
apps = ["forum", "admin"]
`

func mutateStorage(t *testing.T, old, new string) string {
	t.Helper()
	if !strings.Contains(storageOK, old) {
		t.Fatalf("bad test: %q is not in the base file", old)
	}
	return strings.Replace(storageOK, old, new, 1)
}

func TestParseStorageValid(t *testing.T) {
	s, err := ParseStorage([]byte(storageOK))
	if err != nil {
		t.Fatal(err)
	}
	es := s.Entries()
	if len(es) != 1 {
		t.Fatalf("entries = %d", len(es))
	}
	e := es[0]
	if e.Name != "files" || e.Endpoint != "https://s3.eu-central-1.amazonaws.com" ||
		e.Region != "eu-central-1" || e.Bucket != "hoosier-prod" || e.Prefix != "apps/" {
		t.Fatalf("entry = %+v", e)
	}
	if fmt.Sprint(e.Apps) != "[admin forum]" || e.Wildcard {
		t.Fatalf("apps = %v wildcard %v", e.Apps, e.Wildcard)
	}
	if e.MaxObjectMiB != 8 || e.MaxUploadMiB != 200 || e.CacheTTL != 30*time.Second || e.PathStyle {
		t.Fatalf("defaults = %+v", e)
	}
	if got := e.AppPrefix("forum"); got != "apps/forum/" {
		t.Fatalf("AppPrefix = %q", got)
	}
	if n, set := s.CacheBytes(); set || n != 0 {
		t.Fatalf("cache bytes = %d set %v, want unset", n, set)
	}
}

func TestParseStorageOptions(t *testing.T) {
	s, err := ParseStorage([]byte(storageOK + "path_style = true\nmax_object_mib = 16\nmax_upload_mib = 1000\ncache_ttl = \"0s\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	e := s.Entries()[0]
	if !e.PathStyle || e.MaxObjectMiB != 16 || e.MaxUploadMiB != 1000 || e.CacheTTL != 0 {
		t.Fatalf("entry = %+v", e)
	}
}

func TestParseStoragePrefixNormalized(t *testing.T) {
	s, err := ParseStorage([]byte(mutateStorage(t, `prefix = "apps/"`, `prefix = "apps"`)))
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Entries()[0].Prefix; got != "apps/" {
		t.Fatalf("prefix = %q", got)
	}
	s, err = ParseStorage([]byte(mutateStorage(t, `prefix = "apps/"`, `prefix = ""`)))
	if err != nil {
		t.Fatal(err)
	}
	if e := s.Entries()[0]; e.Prefix != "" || e.AppPrefix("forum") != "forum/" {
		t.Fatalf("empty prefix: %+v", e)
	}
}

func TestParseStorageLoopbackHTTP(t *testing.T) {
	for _, ep := range []string{"http://127.0.0.1:9000", "http://localhost:9000", "http://[::1]:9000"} {
		s, err := ParseStorage([]byte(mutateStorage(t,
			`endpoint = "https://s3.eu-central-1.amazonaws.com"`, fmt.Sprintf("endpoint = %q", ep))))
		if err != nil {
			t.Errorf("%s: %v", ep, err)
			continue
		}
		if got := s.Entries()[0].Endpoint; got != ep {
			t.Errorf("endpoint = %q, want %q", got, ep)
		}
	}
}

func TestParseStorageErrors(t *testing.T) {
	const ep = `endpoint = "https://s3.eu-central-1.amazonaws.com"`
	cases := []struct{ name, toml, want string }{
		{"bad name", mutateStorage(t, `name = "files"`, `name = "Bad Name"`), "name"},
		{"remote http", mutateStorage(t, ep, `endpoint = "http://s3.example.com"`), "loopback"},
		{"http lookalike", mutateStorage(t, ep, `endpoint = "http://localhost.evil.com"`), "loopback"},
		{"ftp", mutateStorage(t, ep, `endpoint = "ftp://s3.example.com"`), "https"},
		{"no scheme", mutateStorage(t, ep, `endpoint = "s3.example.com"`), "endpoint"},
		{"empty endpoint", mutateStorage(t, ep, `endpoint = ""`), "endpoint"},
		{"userinfo", mutateStorage(t, ep, `endpoint = "https://key:secret@s3.example.com"`), "user name or password"},
		{"path", mutateStorage(t, ep, `endpoint = "https://s3.example.com/bucket"`), "path"},
		{"query", mutateStorage(t, ep, `endpoint = "https://s3.example.com?x=1"`), "path, query"},
		{"bad region", mutateStorage(t, `region = "eu-central-1"`, `region = "EU Central"`), "region"},
		{"empty region", mutateStorage(t, `region = "eu-central-1"`, `region = ""`), "region"},
		{"upper bucket", mutateStorage(t, `bucket = "hoosier-prod"`, `bucket = "Hoosier"`), "bucket"},
		{"short bucket", mutateStorage(t, `bucket = "hoosier-prod"`, `bucket = "ab"`), "bucket"},
		{"dotdot bucket", mutateStorage(t, `bucket = "hoosier-prod"`, `bucket = "a..b"`), "bucket"},
		{"prefix escape", mutateStorage(t, `prefix = "apps/"`, `prefix = "../"`), "prefix"},
		{"prefix slash", mutateStorage(t, `prefix = "apps/"`, `prefix = "/apps/"`), "prefix"},
		{"prefix space", mutateStorage(t, `prefix = "apps/"`, `prefix = "my apps/"`), "prefix"},
		{"access env", mutateStorage(t, `access_key_env = "HOOSIER_S3_ACCESS_KEY"`, `access_key_env = "my key"`), "access_key_env"},
		{"secret env missing", mutateStorage(t, `secret_key_env = "HOOSIER_S3_SECRET_KEY"`, ``), "secret_key_env"},
		{"apps empty", mutateStorage(t, `apps = ["forum", "admin"]`, `apps = []`), "apps is empty"},
		{"app name", mutateStorage(t, `apps = ["forum", "admin"]`, `apps = ["Bad App"]`), "application name"},
		{"app twice", mutateStorage(t, `apps = ["forum", "admin"]`, `apps = ["forum", "forum"]`), "listed twice"},
		{"star mixed", mutateStorage(t, `apps = ["forum", "admin"]`, `apps = ["*", "forum"]`), "only entry"},
		{"object too big", storageOK + "max_object_mib = 65\n", "max_object_mib"},
		{"object negative", storageOK + "max_object_mib = -1\n", "max_object_mib"},
		{"upload too big", storageOK + "max_upload_mib = 5121\n", "max_upload_mib"},
		{"ttl junk", storageOK + "cache_ttl = \"soon\"\n", "cache_ttl"},
		{"ttl negative", storageOK + "cache_ttl = \"-1s\"\n", "cache_ttl"},
		{"ttl huge", storageOK + "cache_ttl = \"2h\"\n", "cache_ttl"},
		{"inline secret", storageOK + "secret_key = \"hunter2\"\n", "unknown"},
		{"inline access key", storageOK + "access_key = \"AKIA...\"\n", "unknown"},
		{"duplicate name", storageOK + strings.Replace(storageOK, `apps = ["forum", "admin"]`, `apps = ["other"]`, 1), "used twice"},
		{"app in two entries", storageOK + strings.Replace(strings.Replace(storageOK, `name = "files"`, `name = "more"`, 1),
			`apps = ["forum", "admin"]`, `apps = ["forum"]`, 1), "already granted"},
		{"star with a second entry", strings.Replace(storageOK, `apps = ["forum", "admin"]`, `apps = ["*"]`, 1) +
			strings.Replace(strings.Replace(storageOK, `name = "files"`, `name = "more"`, 1), `apps = ["forum", "admin"]`, `apps = ["other"]`, 1),
			"only [[storage]] entry"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseStorage([]byte(c.toml))
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q does not mention %q", err, c.want)
			}
		})
	}
}

func TestParseStorageWildcard(t *testing.T) {
	s, err := ParseStorage([]byte(mutateStorage(t, `apps = ["forum", "admin"]`, `apps = ["*"]`)))
	if err != nil {
		t.Fatal(err)
	}
	e := s.For("anything")
	if e == nil || !e.Wildcard || e.Name != "files" {
		t.Fatalf("For = %+v", e)
	}
	if got := e.AppPrefix("anything"); got != "apps/anything/" {
		t.Fatalf("AppPrefix = %q", got)
	}
	if err := s.Validate([]string{"x"}); err != nil {
		t.Fatalf("a wildcard names no application to validate: %v", err)
	}
}

func TestStorageFor(t *testing.T) {
	two := storageOK + strings.Replace(strings.Replace(storageOK, `name = "files"`, `name = "media"`, 1),
		`apps = ["forum", "admin"]`, `apps = ["shop"]`, 1)
	s, err := ParseStorage([]byte(two))
	if err != nil {
		t.Fatal(err)
	}
	if e := s.For("forum"); e == nil || e.Name != "files" {
		t.Fatalf("forum = %+v", e)
	}
	if e := s.For("shop"); e == nil || e.Name != "media" {
		t.Fatalf("shop = %+v", e)
	}
	if e := s.For("blog"); e != nil {
		t.Fatalf("blog got %+v; without a grant there must be none", e)
	}
	var nilStorage *Storage
	if nilStorage.For("forum") != nil || nilStorage.Entries() != nil || nilStorage.Validate([]string{"x"}) != nil {
		t.Fatal("nil Storage must grant nothing")
	}
	if n, set := nilStorage.CacheBytes(); n != 0 || set {
		t.Fatal("nil Storage has no cache size")
	}
}

func TestStorageEntriesAreCopies(t *testing.T) {
	s, _ := ParseStorage([]byte(storageOK))
	s.Entries()[0].Apps[0] = "hacked"
	if got := s.Entries()[0].Apps[0]; got != "admin" {
		t.Fatalf("Entries leaked internal state: %q", got)
	}
	e := s.For("forum")
	e.Apps[0] = "hacked"
	if got := s.For("forum").Apps[0]; got != "admin" {
		t.Fatalf("For leaked internal state: %q", got)
	}
}

func TestStorageValidate(t *testing.T) {
	s, _ := ParseStorage([]byte(storageOK))
	if err := s.Validate([]string{"forum", "admin", "other"}); err != nil {
		t.Fatal(err)
	}
	err := s.Validate([]string{"forum"})
	if err == nil || !strings.Contains(err.Error(), "admin") {
		t.Fatalf("err = %v, want it to name admin", err)
	}
}

func TestParseStorageCacheSize(t *testing.T) {
	for in, want := range map[string]int64{
		`"512MiB"`:  512 << 20,
		`"2GiB"`:    2 << 30,
		`"1.5GiB"`:  3 << 29,
		`"1.5 gib"`: 3 << 29,
		`"64mib"`:   64 << 20,
		`"1MiB"`:    1 << 20,
		`"0"`:       0,
		`"0MiB"`:    0,
		`"256GiB"`:  256 << 30,
	} {
		s, err := ParseStorage([]byte("cache_size = " + in + "\n" + storageOK))
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		n, set := s.CacheBytes()
		if !set || n != want {
			t.Errorf("%s: got %d set %v, want %d", in, n, set, want)
		}
	}
}

func TestParseCacheSizeErrors(t *testing.T) {
	for _, in := range []string{
		"", "1", "512", "2GB", "2G", "2 GB", "-1GiB", "1e3MiB", "0x10MiB", "NaNGiB", "infGiB",
		"1,5GiB", "GiB", "2 TiB", "0.5MiB", "257GiB", "100000GiB", "1.GiB", ".5GiB", "+1GiB",
	} {
		if n, err := ParseCacheSize(in); err == nil {
			t.Errorf("ParseCacheSize(%q) = %d, want an error", in, n)
		}
	}
	// The error from a whole file names the setting.
	_, err := ParseStorage([]byte("cache_size = \"2GB\"\n" + storageOK))
	if err == nil || !strings.Contains(err.Error(), "cache_size") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadStorageMissingFile(t *testing.T) {
	if _, err := LoadStorage(t.TempDir() + "/nope.toml"); err == nil || !strings.Contains(err.Error(), "storage file") {
		t.Fatalf("err = %v", err)
	}
}
