package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"git.initstack.org/initstack/Hoosier/internal/objstore"
)

const (
	defaultMaxObjectMiB = 8
	maxObjectMiBCeiling = 64
	defaultMaxUploadMiB = 200
	maxUploadMiBCeiling = 5 * 1024 // S3 allows 5 GiB in one POST
	defaultCacheTTL     = 30 * time.Second
	maxCacheTTL         = time.Hour

	mib = int64(1) << 20
	gib = int64(1) << 30

	// MinCacheBytes and MaxCacheBytes bound the cache_size setting (0, meaning
	// "no cache", is also allowed).
	MinCacheBytes = mib
	MaxCacheBytes = 256 * gib
)

var (
	regionRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	bucketRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	sizeRE   = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?) ?(mib|gib)$`)
)

// StorageEntry is one [[storage]] block of the global storage file: an
// S3-compatible bucket, where its credentials come from, and the applications
// that may use it.
//
// The credentials are never in the file. AccessKeyEnv and SecretKeyEnv name
// environment variables.
type StorageEntry struct {
	Name         string
	Endpoint     string // scheme://host[:port], no path
	Region       string
	Bucket       string
	Prefix       string // "" or ends with "/"; the application name is appended
	PathStyle    bool
	AccessKeyEnv string
	SecretKeyEnv string
	Apps         []string      // sorted; empty when Wildcard
	Wildcard     bool          // apps = ["*"]: every loaded application
	MaxObjectMiB int           // largest object that goes through the server (default 8)
	MaxUploadMiB int           // ceiling for presigned upload sizes (default 200)
	CacheTTL     time.Duration // 0 = revalidate on every read (default 30s when unset)
}

// AppPrefix is the key prefix confining application app inside the bucket:
// the entry's prefix, then the application name and a slash.
func (e StorageEntry) AppPrefix(app string) string { return e.Prefix + app + "/" }

// Storage is the parsed global storage file. The zero value, and a nil
// *Storage, grant nothing.
type Storage struct {
	entries    []StorageEntry
	cacheBytes int64
	cacheSet   bool
}

type rawStorage struct {
	CacheSize string `toml:"cache_size"`
	Storage   []struct {
		Name         string   `toml:"name"`
		Endpoint     string   `toml:"endpoint"`
		Region       string   `toml:"region"`
		Bucket       string   `toml:"bucket"`
		Prefix       string   `toml:"prefix"`
		PathStyle    bool     `toml:"path_style"`
		AccessKeyEnv string   `toml:"access_key_env"`
		SecretKeyEnv string   `toml:"secret_key_env"`
		Apps         []string `toml:"apps"`
		MaxObjectMiB int      `toml:"max_object_mib"`
		MaxUploadMiB int      `toml:"max_upload_mib"`
		CacheTTL     string   `toml:"cache_ttl"`
	} `toml:"storage"`
}

// LoadStorage reads the global storage file at file. The file must exist: if
// you do not want any object storage, do not pass one.
func LoadStorage(file string) (*Storage, error) {
	data, err := readLimited(file)
	if err != nil {
		return nil, fmt.Errorf("storage file: %w", err)
	}
	return ParseStorage(data)
}

// ParseStorage validates storage TOML. Example:
//
//	cache_size = "2GiB"             # RAM for the read cache, whole process; "0" turns it off
//
//	[[storage]]
//	name = "files"
//	endpoint = "https://s3.eu-central-1.amazonaws.com"
//	region = "eu-central-1"
//	bucket = "hoosier-prod"
//	prefix = "apps/"
//	access_key_env = "HOOSIER_S3_ACCESS_KEY"
//	secret_key_env = "HOOSIER_S3_SECRET_KEY"
//	apps = ["forum"]                # or ["*"] for every application
//	cache_ttl = "30s"
//
// An application can be granted at most one bucket. An entry with apps = ["*"]
// must be the only entry.
func ParseStorage(data []byte) (*Storage, error) {
	var raw rawStorage
	if err := decodeStrict(data, &raw); err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	s := &Storage{}
	if raw.CacheSize != "" {
		n, err := ParseCacheSize(raw.CacheSize)
		if err != nil {
			return nil, fmt.Errorf("storage: cache_size: %w", err)
		}
		s.cacheBytes, s.cacheSet = n, true
	}

	names := map[string]bool{}
	granted := map[string]string{}
	for i, r := range raw.Storage {
		where := fmt.Sprintf("storage: entry #%d", i+1)
		if !nameRE.MatchString(r.Name) {
			return nil, fmt.Errorf("%s: name %q is not valid (use a-z, 0-9, '_' and '-')", where, r.Name)
		}
		where = fmt.Sprintf("storage: entry %q", r.Name)
		if names[r.Name] {
			return nil, fmt.Errorf("%s: name used twice", where)
		}
		names[r.Name] = true

		endpoint, err := validEndpoint(r.Endpoint)
		if err != nil {
			return nil, fmt.Errorf("%s: endpoint %w", where, err)
		}
		if !regionRE.MatchString(r.Region) {
			return nil, fmt.Errorf("%s: region %q is not valid (example: \"eu-central-1\")", where, r.Region)
		}
		if !bucketRE.MatchString(r.Bucket) || strings.Contains(r.Bucket, "..") {
			return nil, fmt.Errorf("%s: bucket %q is not a valid bucket name", where, r.Bucket)
		}
		prefix := r.Prefix
		if prefix != "" && !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		if prefix != "" {
			if err := objstore.ValidPrefix(prefix); err != nil {
				return nil, fmt.Errorf("%s: prefix %q is not valid (segments of a-z, A-Z, 0-9, '.', '_', '-' separated by '/')", where, r.Prefix)
			}
		}
		if !envNameRE.MatchString(r.AccessKeyEnv) {
			return nil, fmt.Errorf("%s: access_key_env must be the name of an environment variable such as HOOSIER_S3_ACCESS_KEY (the key itself does not go in this file)", where)
		}
		if !envNameRE.MatchString(r.SecretKeyEnv) {
			return nil, fmt.Errorf("%s: secret_key_env must be the name of an environment variable such as HOOSIER_S3_SECRET_KEY (the key itself does not go in this file)", where)
		}

		e := StorageEntry{
			Name: r.Name, Endpoint: endpoint, Region: r.Region, Bucket: r.Bucket,
			Prefix: prefix, PathStyle: r.PathStyle,
			AccessKeyEnv: r.AccessKeyEnv, SecretKeyEnv: r.SecretKeyEnv,
		}

		if len(r.Apps) == 0 {
			return nil, fmt.Errorf("%s: apps is empty; list the applications that may use it, or [\"*\"] for all", where)
		}
		if len(r.Apps) > maxGrantedApps {
			return nil, fmt.Errorf("%s: apps may list at most %d applications", where, maxGrantedApps)
		}
		inThis := map[string]bool{}
		for _, a := range r.Apps {
			if a == "*" {
				e.Wildcard = true
				continue
			}
			if !nameRE.MatchString(a) {
				return nil, fmt.Errorf("%s: %q is not a valid application name", where, a)
			}
			if inThis[a] {
				return nil, fmt.Errorf("%s: application %q is listed twice", where, a)
			}
			inThis[a] = true
			if other, ok := granted[a]; ok {
				return nil, fmt.Errorf("%s: application %q is already granted storage %q; an application gets one", where, a, other)
			}
			granted[a] = r.Name
			e.Apps = append(e.Apps, a)
		}
		if e.Wildcard && len(r.Apps) != 1 {
			return nil, fmt.Errorf("%s: \"*\" must be the only entry in apps", where)
		}
		sort.Strings(e.Apps)

		if r.MaxObjectMiB < 0 || r.MaxObjectMiB > maxObjectMiBCeiling {
			return nil, fmt.Errorf("%s: max_object_mib must be between 1 and %d (0 or unset means %d)", where, maxObjectMiBCeiling, defaultMaxObjectMiB)
		}
		e.MaxObjectMiB = r.MaxObjectMiB
		if e.MaxObjectMiB == 0 {
			e.MaxObjectMiB = defaultMaxObjectMiB
		}
		if r.MaxUploadMiB < 0 || r.MaxUploadMiB > maxUploadMiBCeiling {
			return nil, fmt.Errorf("%s: max_upload_mib must be between 1 and %d (0 or unset means %d)", where, maxUploadMiBCeiling, defaultMaxUploadMiB)
		}
		e.MaxUploadMiB = r.MaxUploadMiB
		if e.MaxUploadMiB == 0 {
			e.MaxUploadMiB = defaultMaxUploadMiB
		}
		if e.CacheTTL, err = parseCacheTTL(where+": cache_ttl", r.CacheTTL); err != nil {
			return nil, err
		}
		s.entries = append(s.entries, e)
	}
	for _, e := range s.entries {
		if e.Wildcard && len(s.entries) > 1 {
			return nil, fmt.Errorf("storage: entry %q has apps = [\"*\"], so it must be the only [[storage]] entry", e.Name)
		}
	}
	return s, nil
}

// ParseCacheSize reads a cache size such as "512MiB", "2GiB" or "1.5 GiB".
// Only binary units are accepted, so "GB" cannot be misread. "0" (or "0MiB")
// means no cache. Other sizes must be between 1 MiB and 256 GiB.
func ParseCacheSize(s string) (int64, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	if t == "0" {
		return 0, nil
	}
	m := sizeRE.FindStringSubmatch(t)
	if m == nil {
		return 0, fmt.Errorf("%q is not a size (examples: \"512MiB\", \"2GiB\", \"0\" for no cache)", s)
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%q is not a size", s)
	}
	unit := mib
	if m[2] == "gib" {
		unit = gib
	}
	bytes := f * float64(unit)
	if bytes == 0 {
		return 0, nil
	}
	if bytes < float64(MinCacheBytes) || bytes > float64(MaxCacheBytes) {
		return 0, fmt.Errorf("%q must be 0 or between 1MiB and 256GiB", s)
	}
	return int64(bytes), nil
}

func parseCacheTTL(field, s string) (time.Duration, error) {
	if s == "" {
		return defaultCacheTTL, nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%s %q is not a duration (examples: \"30s\", \"5m\", \"0s\" to revalidate every read)", field, s)
	}
	if v < 0 || v > maxCacheTTL {
		return 0, fmt.Errorf("%s %q must be between 0s and %s", field, s, maxCacheTTL)
	}
	return v, nil
}

// validEndpoint accepts https://host[:port], or http:// only for a loopback
// host (a local MinIO). It returns the endpoint as scheme://host. The error
// text continues the sentence "endpoint ..." and never repeats the value, which
// can contain a secret.
func validEndpoint(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "", errors.New("must be a URL such as https://s3.example.com")
	}
	if u.User != nil {
		// Do not echo the value: it may hold a real secret.
		return "", errors.New("must not contain a user name or password (credentials come from environment variables)")
	}
	if u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("must not have a path, query or fragment")
	}
	switch u.Scheme {
	case "https":
	case "http":
		host := u.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", errors.New("plain http is only allowed for a loopback host (use https)")
		}
	default:
		return "", errors.New("must start with https://")
	}
	return u.Scheme + "://" + u.Host, nil
}

// CacheBytes returns the cache_size set in the file and whether the file set
// one. The command-line flag, when given, overrides it.
func (s *Storage) CacheBytes() (n int64, set bool) {
	if s == nil {
		return 0, false
	}
	return s.cacheBytes, s.cacheSet
}

// Entries returns a copy of the entries in file order.
func (s *Storage) Entries() []StorageEntry {
	if s == nil {
		return nil
	}
	out := make([]StorageEntry, len(s.entries))
	for i, e := range s.entries {
		e.Apps = append([]string(nil), e.Apps...)
		out[i] = e
	}
	return out
}

// For returns the entry granted to application app, or nil when it has none.
// An application without a grant gets no storage module at all.
func (s *Storage) For(app string) *StorageEntry {
	if s == nil {
		return nil
	}
	for _, e := range s.entries {
		match := e.Wildcard
		for _, a := range e.Apps {
			if a == app {
				match = true
			}
		}
		if match {
			e.Apps = append([]string(nil), e.Apps...)
			return &e
		}
	}
	return nil
}

// Validate checks that every application named in the file exists.
func (s *Storage) Validate(apps []string) error {
	if s == nil {
		return nil
	}
	known := make(map[string]bool, len(apps))
	for _, a := range apps {
		known[a] = true
	}
	var unknown []string
	for _, e := range s.entries {
		for _, a := range e.Apps {
			if !known[a] {
				unknown = append(unknown, a)
			}
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("storage file mentions unknown application(s): %s", strings.Join(unknown, ", "))
	}
	return nil
}
