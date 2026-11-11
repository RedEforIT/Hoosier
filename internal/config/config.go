// Package config reads Hoosier's TOML files.
//
// There are two kinds:
//
//   - a per-application file, <app dir>/hoosier.toml (optional; every
//     setting has a default), and
//   - one global permissions file that lists which application may call which
//     other application. Without a grant an application cannot reach any
//     other application; the default is deny.
//
// Both parsers reject unknown keys so that a typo is an error, not a silently
// ignored (and therefore wrong) setting.
package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// AppFileName is the per-application configuration file.
const AppFileName = "hoosier.toml"

const (
	maxFileBytes   = 64 << 10
	maxDuration    = 10 * time.Minute
	maxPoolSize    = 1024
	maxBodyCeiling = 1 << 30
)

var (
	nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	hostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	segRE  = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)
)

// Mount says where an application is reachable. Both parts are optional;
// empty means "any host" and "the root".
type Mount struct {
	Host   string // lower-case host name without port, or ""
	Prefix string // "" or a path like "/blog" (no trailing slash)
}

// Limits are per-application resource limits. Zero means "use the default".
type Limits struct {
	PoolSize        int
	RequestTimeout  time.Duration
	LoadTimeout     time.Duration
	MaxBodyBytes    int64
	MaxUsesPerState int
}

// App is a validated per-application configuration.
type App struct {
	Name    string   // [a-z0-9_-], used in logs and in the permissions file
	Entry   string   // Lua entry point, relative to the app directory
	DocRoot string   // document root, relative to the app directory
	Index   []string // index files tried for a directory, in order (nginx "index")
	Mount   Mount
	Limits  Limits
}

type rawApp struct {
	Name    string   `toml:"name"`
	Entry   string   `toml:"entry"`
	DocRoot string   `toml:"docroot"`
	Index   []string `toml:"index"`
	Mount   struct {
		Host   string `toml:"host"`
		Prefix string `toml:"prefix"`
	} `toml:"mount"`
	Limits struct {
		PoolSize        int    `toml:"pool_size"`
		RequestTimeout  string `toml:"request_timeout"`
		LoadTimeout     string `toml:"load_timeout"`
		MaxBodyBytes    int64  `toml:"max_body_bytes"`
		MaxUsesPerState int    `toml:"max_uses_per_state"`
	} `toml:"limits"`
}

// LoadApp reads <dir>/hoosier.toml. A missing file is fine and yields the
// defaults; a missing directory is an error.
func LoadApp(dir string) (*App, error) {
	fi, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("application directory: %w", err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("application directory: %s is not a directory", dir)
	}
	data, err := readLimited(filepath.Join(dir, AppFileName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return ParseApp(data, dir)
}

// ParseApp validates TOML data for the application in dir (dir is only used to
// derive the default name). data may be empty.
func ParseApp(data []byte, dir string) (*App, error) {
	var raw rawApp
	if err := decodeStrict(data, &raw); err != nil {
		return nil, fmt.Errorf("%s: %w", AppFileName, err)
	}
	a, err := raw.validate(dir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", AppFileName, err)
	}
	return a, nil
}

func (r *rawApp) validate(dir string) (*App, error) {
	a := &App{}

	a.Name = r.Name
	if a.Name == "" {
		a.Name = strings.ToLower(filepath.Base(filepath.Clean(dir)))
	}
	if !nameRE.MatchString(a.Name) {
		return nil, fmt.Errorf("name %q is invalid: use 1-63 characters from a-z, 0-9, '_' and '-', starting with a letter or digit (set name = \"...\" explicitly)", a.Name)
	}

	entry := r.Entry
	if entry == "" {
		entry = "app.lua"
	}
	var err error
	if a.Entry, err = cleanRel("entry", entry); err != nil {
		return nil, err
	}
	if !strings.HasSuffix(a.Entry, ".lua") {
		return nil, fmt.Errorf("entry %q must be a .lua file", a.Entry)
	}

	docroot := r.DocRoot
	if docroot == "" {
		docroot = "public"
	}
	if a.DocRoot, err = cleanRel("docroot", docroot); err != nil {
		return nil, err
	}

	a.Index = r.Index
	if len(a.Index) == 0 {
		a.Index = []string{"index.lua", "index.html"}
	}
	if len(a.Index) > 8 {
		return nil, errors.New("index may list at most 8 files")
	}
	for _, f := range a.Index {
		if f == "" || strings.ContainsAny(f, "/\\\x00") || strings.HasPrefix(f, ".") {
			return nil, fmt.Errorf("index entry %q must be a plain file name", f)
		}
		if !strings.HasSuffix(f, ".lua") && !strings.HasSuffix(f, ".html") && !strings.HasSuffix(f, ".htm") {
			return nil, fmt.Errorf("index entry %q must end in .lua, .html or .htm", f)
		}
	}

	if h := strings.ToLower(r.Mount.Host); h != "" {
		if !hostRE.MatchString(h) || strings.Contains(h, "..") {
			return nil, fmt.Errorf("mount.host %q is not a valid host name (no port, no wildcards)", r.Mount.Host)
		}
		a.Mount.Host = h
	}
	if a.Mount.Prefix, err = cleanPrefix("mount.prefix", r.Mount.Prefix); err != nil {
		return nil, err
	}

	l := &a.Limits
	if r.Limits.PoolSize < 0 || r.Limits.PoolSize > maxPoolSize {
		return nil, fmt.Errorf("limits.pool_size must be between 0 and %d", maxPoolSize)
	}
	l.PoolSize = r.Limits.PoolSize
	if l.RequestTimeout, err = parseDuration("limits.request_timeout", r.Limits.RequestTimeout); err != nil {
		return nil, err
	}
	if l.LoadTimeout, err = parseDuration("limits.load_timeout", r.Limits.LoadTimeout); err != nil {
		return nil, err
	}
	if r.Limits.MaxBodyBytes < 0 || r.Limits.MaxBodyBytes > maxBodyCeiling {
		return nil, fmt.Errorf("limits.max_body_bytes must be between 0 and %d", int64(maxBodyCeiling))
	}
	l.MaxBodyBytes = r.Limits.MaxBodyBytes
	if r.Limits.MaxUsesPerState < 0 {
		return nil, errors.New("limits.max_uses_per_state must not be negative")
	}
	l.MaxUsesPerState = r.Limits.MaxUsesPerState
	return a, nil
}

// decodeStrict decodes TOML and rejects keys that do not belong to v.
func decodeStrict(data []byte, v any) error {
	md, err := toml.Decode(string(data), v)
	if err != nil {
		return err
	}
	if un := md.Undecoded(); len(un) > 0 {
		keys := make([]string, len(un))
		for i, k := range un {
			keys[i] = k.String()
		}
		return fmt.Errorf("unknown setting(s): %s", strings.Join(keys, ", "))
	}
	return nil
}

func readLimited(file string) ([]byte, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", file, maxFileBytes)
	}
	return data, nil
}

// cleanRel validates a slash-separated path relative to the app directory.
func cleanRel(field, s string) (string, error) {
	if strings.ContainsAny(s, "\\\x00") {
		return "", fmt.Errorf("%s %q contains an invalid character", field, s)
	}
	if strings.HasPrefix(s, "/") {
		return "", fmt.Errorf("%s %q must be relative to the application directory", field, s)
	}
	c := path.Clean(s)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("%s %q must stay inside the application directory", field, s)
	}
	for _, seg := range strings.Split(c, "/") {
		if strings.HasPrefix(seg, ".") {
			return "", fmt.Errorf("%s %q must not contain hidden (dot) names", field, s)
		}
	}
	return c, nil
}

// cleanPrefix validates a URL path prefix such as "/blog". "" and "/" mean the root.
func cleanPrefix(field, s string) (string, error) {
	if s == "" || s == "/" {
		return "", nil
	}
	if !strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") {
		return "", fmt.Errorf("%s %q must start with '/' and must not end with '/'", field, s)
	}
	for _, seg := range strings.Split(s[1:], "/") {
		if seg == "." || seg == ".." || !segRE.MatchString(seg) {
			return "", fmt.Errorf("%s %q has an invalid path segment %q", field, s, seg)
		}
	}
	return s, nil
}

func parseDuration(field, s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%s %q is not a duration (examples: \"500ms\", \"10s\", \"2m\")", field, s)
	}
	if d <= 0 || d > maxDuration {
		return 0, fmt.Errorf("%s %q must be greater than 0 and at most %s", field, s, maxDuration)
	}
	return d, nil
}
