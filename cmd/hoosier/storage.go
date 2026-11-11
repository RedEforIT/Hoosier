package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"git.initstack.org/initstack/Hoosier/internal/config"
	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/objcache"
	"git.initstack.org/initstack/Hoosier/internal/objstore"
)

const (
	defaultStorageCacheMiB = 64
	maxStorageCacheMiB     = 256 * 1024 // 256 GiB, the same ceiling as cache_size

	// A cache this big or bigger, with no memory limit, gets a start-up warning:
	// the cache is live heap, and the GC target multiplies it.
	bigCacheWarnBytes = 1 << 30
)

// openS3 builds the S3 backend for one [[storage]] entry. It is a variable so
// tests can supply a fake. The credentials are read from the environment
// variables the entry names; neither the names' values nor the endpoint are
// ever logged. A storage file that cannot reach its bucket fails start-up: it
// never falls back to RAM.
var openS3 = func(e config.StorageEntry) (objstore.Store, error) {
	access, secret := os.Getenv(e.AccessKeyEnv), os.Getenv(e.SecretKeyEnv)
	if access == "" {
		return nil, fmt.Errorf("environment variable %s is not set or empty", e.AccessKeyEnv)
	}
	if secret == "" {
		return nil, fmt.Errorf("environment variable %s is not set or empty", e.SecretKeyEnv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	s, err := objstore.NewS3(ctx, objstore.S3Config{
		Endpoint:       e.Endpoint,
		Region:         e.Region,
		Bucket:         e.Bucket,
		PathStyle:      e.PathStyle,
		AccessKey:      access,
		SecretKey:      secret,
		MaxObjectBytes: int64(e.MaxObjectMiB) << 20,
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// storageOptions are the command-line inputs of storageSetup.
type storageOptions struct {
	File           string // -storage
	Memory         bool   // -storage-memory
	CacheMiB       int64  // -storage-cache-mib
	CacheGiven     bool   // the flag was given (it then overrides the file)
	MemoryLimitMiB int64  // -memory-limit-mib, 0 when not given
	EnvMemoryLimit string // the GOMEMLIMIT environment variable
	AppNames       []string
}

// storageGrants returns the storage grant of an application, or nil when it has
// none (it then has no storage module at all).
type storageGrants func(app string) *luaapi.StorageGrant

// checkStorageFlags validates the flag combination. It is also used before the
// logger exists, so usage mistakes can exit with status 2.
func checkStorageFlags(o storageOptions) error {
	if o.File != "" && o.Memory {
		return errors.New("-storage and -storage-memory cannot be used together")
	}
	if o.CacheGiven && (o.CacheMiB < 0 || o.CacheMiB > maxStorageCacheMiB) {
		return fmt.Errorf("-storage-cache-mib must be between 0 (no cache) and %d", maxStorageCacheMiB)
	}
	if o.CacheGiven && o.File == "" {
		return errors.New("-storage-cache-mib needs -storage (the RAM-only -storage-memory backend has no cache)")
	}
	return nil
}

// warnBigCache logs a warning when the cache is large and nothing bounds the
// process's memory. It reports whether it warned.
func warnBigCache(logger *slog.Logger, cacheBytes, memLimitMiB int64, envLimit string) bool {
	if cacheBytes < bigCacheWarnBytes || memLimitMiB > 0 || envLimit != "" {
		return false
	}
	logger.Warn("large storage cache and no memory limit: the cache is live heap, and the garbage collector lets the heap grow to several times its live size; set -memory-limit-mib (or GOMEMLIMIT) or lower -gc-percent",
		"cache_mib", cacheBytes>>20)
	return true
}

// storageSetup builds every application's storage grant.
//
// With -storage-memory every loaded application gets a RAM-only store of its
// own prefix (not durable, development only, no cache: caching a RAM store
// would only hold the bytes twice). With -storage FILE the file is checked
// against the loaded applications' names, the cache is sized (flag, then file,
// then 64 MiB), one backend is opened per entry, and each application is
// confined to its own prefix inside it. With neither, nobody gets storage.
func storageSetup(logger *slog.Logger, o storageOptions) (storageGrants, error) {
	none := func(string) *luaapi.StorageGrant { return nil }
	if o.File == "" && !o.Memory {
		return none, nil
	}
	if err := checkStorageFlags(o); err != nil {
		return nil, err
	}

	grants := map[string]*luaapi.StorageGrant{}
	if o.Memory {
		mem := objstore.NewMemory(0)
		for _, name := range o.AppNames {
			confined, err := objstore.Confined(mem, name+"/")
			if err != nil {
				return nil, fmt.Errorf("application %q: %w", name, err)
			}
			grants[name] = &luaapi.StorageGrant{Store: confined, MaxObjectBytes: luaapi.DefaultMaxObjectBytes}
		}
		logger.Warn("storage: RAM-only development backend; objects are lost when the process stops", "apps", len(grants))
		return func(app string) *luaapi.StorageGrant { return grants[app] }, nil
	}

	st, err := config.LoadStorage(o.File)
	if err != nil {
		return nil, err
	}
	if err := st.Validate(o.AppNames); err != nil {
		return nil, err
	}
	cacheBytes := int64(defaultStorageCacheMiB) << 20
	if n, set := st.CacheBytes(); set {
		cacheBytes = n
	}
	if o.CacheGiven {
		cacheBytes = o.CacheMiB << 20
	}
	cache := objcache.New(cacheBytes)
	warnBigCache(logger, cacheBytes, o.MemoryLimitMiB, o.EnvMemoryLimit)

	backends := map[string]objstore.Store{}
	for _, e := range st.Entries() {
		backend, err := openS3(e)
		if err != nil {
			return nil, fmt.Errorf("storage %q: %w", e.Name, err)
		}
		backends[e.Name] = cache.Wrap(backend, e.CacheTTL)
		logger.Info("storage backend ready", "storage", e.Name, "bucket", e.Bucket, "apps", e.Apps, "all_apps", e.Wildcard)
	}
	for _, name := range o.AppNames {
		e := st.For(name)
		if e == nil {
			continue
		}
		confined, err := objstore.Confined(backends[e.Name], e.AppPrefix(name))
		if err != nil {
			return nil, fmt.Errorf("storage %q, application %q: %w", e.Name, name, err)
		}
		grants[name] = &luaapi.StorageGrant{Store: confined, MaxObjectBytes: int64(e.MaxObjectMiB) << 20}
	}
	logger.Info("storage configured", "cache_mib", cacheBytes>>20, "apps", len(grants))
	return func(app string) *luaapi.StorageGrant { return grants[app] }, nil
}

// envMemoryLimit reads GOMEMLIMIT (a separate function so tests need not set
// the environment).
func envMemoryLimit() string { return os.Getenv("GOMEMLIMIT") }
