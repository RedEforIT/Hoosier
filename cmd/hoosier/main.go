// Command hoosier is a web server and application runtime: Go provides the
// engine, Lua provides the application.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"git.initstack.org/initstack/Hoosier/internal/appmgr"
	"git.initstack.org/initstack/Hoosier/internal/config"
	idb "git.initstack.org/initstack/Hoosier/internal/db"
	"git.initstack.org/initstack/Hoosier/internal/hub"
	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/server"
)

const version = "0.2.0-m2"

const usage = `Hoosier ` + version + `

Usage:
  hoosier serve -app DIR [-app DIR ...] [flags]
  hoosier version

Run "hoosier serve -h" for flags.
`

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "serve":
		return serve(args[1:])
	case "version", "-v", "--version":
		fmt.Println("hoosier", version)
		return 0
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// stringList is a flag that may be given more than once.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

func serve(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	var appDirs stringList
	fs.Var(&appDirs, "app", "application directory (required; repeat for several applications, each mounted as set in its hoosier.toml)")
	addr := fs.String("addr", "127.0.0.1:8080", "listen address (loopback by default)")
	workers := fs.Int("workers", runtime.GOMAXPROCS(0), "max concurrent Lua states per application")
	timeout := fs.Duration("request-timeout", 10*time.Second, "per-request time limit")
	maxBody := fs.Int64("max-body", 1<<20, "maximum request body in bytes")
	certFile := fs.String("tls-cert", "", "TLS certificate file (enables HTTPS with -tls-key)")
	keyFile := fs.String("tls-key", "", "TLS private key file")
	levelFlag := fs.String("log-level", "info", "debug, info, warn or error")
	watch := fs.Bool("watch", false, "reload an application when its .lua files change (polls once a second); SIGHUP reloads all applications with or without this flag")
	permFile := fs.String("permissions", "", "global permissions file (TOML) that lets applications call each other with apps.call; without it no application can reach another")
	dbFile := fs.String("databases", "", "global databases file (TOML) that grants applications a MariaDB/MySQL database through the db module; connection strings come from the environment variables it names; without it no application has a db module")
	storageFile := fs.String("storage", "", "global storage file (TOML) that grants applications S3 object storage through the storage module; credentials come from the environment variables it names; without it (and without -storage-memory) no application has a storage module")
	storageMemory := fs.Bool("storage-memory", false, "DEVELOPMENT ONLY: give every application a RAM-only storage module (not durable; objects are lost when the process stops)")
	storageCacheMiB := fs.Int64("storage-cache-mib", defaultStorageCacheMiB, "RAM for the storage read cache, in MiB, shared by all applications (0 turns it off); overrides cache_size in the storage file")
	gcPercent := fs.Int("gc-percent", 0, "garbage collector target (GOGC): 0 picks a default that grows with the core count (200 per core, up to 1600), unless the GOGC environment variable is set; higher uses more memory and less CPU")
	memLimit := fs.Int64("memory-limit-mib", 0, "soft memory limit in MiB for the whole process (0: none, or the GOMEMLIMIT environment variable)")
	pwMemory := fs.Int("password-memory-mib", defaultPasswordMemoryMiB, "memory per argon2id password hash, in MiB (19 to 256); existing hashes made with other costs still verify and are reported stale")
	pwTime := fs.Int("password-time", defaultPasswordTime, "argon2id passes per password hash (1 to 10)")
	cpuBudget := fs.Int("cpu-memory-budget-mib", defaultCPUBudgetMiB, "memory the whole process may spend on password hashes at once, in MiB; hashes running at once = min(cores, budget / -password-memory-mib), at least 1")
	sessionMem := fs.Int("session-memory-mib", defaultSessionMemoryMiB, "memory for server-side sessions, in MiB (1 to 4096), shared by all applications; the least recently used sessions are dropped first, and all sessions are lost when the process restarts")
	uploadMem := fs.Int64("upload-memory-mib", defaultUploadMemoryMiB, "memory request bodies may hold at once, in MiB (1 to 65536), shared by all applications; bodies are buffered in memory, so a request that does not fit right now gets 503 and one that can never fit gets 413. A route can raise its own body limit with the max_body option")
	insecureCookies := fs.Bool("insecure-cookies", false, "DEVELOPMENT ONLY: send cookies without the Secure attribute (and refuse __Host-/__Secure- names), so they work over plain HTTP in browsers that do not treat localhost as secure")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	storageOpts := storageOptions{File: *storageFile, Memory: *storageMemory, CacheMiB: *storageCacheMiB,
		MemoryLimitMiB: *memLimit, EnvMemoryLimit: envMemoryLimit()}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "storage-cache-mib" {
			storageOpts.CacheGiven = true
		}
	})
	if err := checkStorageFlags(storageOpts); err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 2
	}
	if *gcPercent < 0 || *memLimit < 0 {
		fmt.Fprintln(os.Stderr, "serve: -gc-percent and -memory-limit-mib must not be negative")
		return 2
	}
	pwParams, cpuPool, err := passwordSetup(*pwMemory, *pwTime, *cpuBudget)
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 2
	}
	if len(appDirs) == 0 {
		fmt.Fprintln(os.Stderr, "serve: -app is required")
		return 2
	}
	sessions, err := sessionSetup(*sessionMem)
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 2
	}
	defer sessions.Close()
	uploads, err := uploadSetup(*uploadMem)
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 2
	}
	if (*certFile == "") != (*keyFile == "") {
		fmt.Fprintln(os.Stderr, "serve: -tls-cert and -tls-key must be given together")
		return 2
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(*levelFlag)); err != nil {
		fmt.Fprintf(os.Stderr, "serve: bad -log-level %q\n", *levelFlag)
		return 2
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	applyGC(logger, *gcPercent, *memLimit)
	logger.Info("password hashing configured",
		"memory_mib", pwParams.MemoryKiB/1024, "passes", pwParams.Time, "parallel_hashes", cpuPool.Slots())
	if *insecureCookies {
		logger.Warn("insecure cookies enabled: cookies are sent without the Secure attribute; use this for local development only")
	}

	// Default-deny: without a permissions file (nil) no application can call another.
	var perms *config.Permissions
	if *permFile != "" {
		p, err := config.LoadPermissions(*permFile)
		if err != nil {
			logger.Error("cannot read permissions file", "file", *permFile, "error", err)
			return 1
		}
		perms = p
	}
	apphub := hub.New(perms, logger)

	// Default-deny as well: without a databases file no application gets a db
	// module. The file is checked against the applications' names before any
	// connection is made, and connection strings never appear in it.
	var dbs *config.Databases
	var pools map[string]*idb.DB
	if *dbFile != "" {
		names, err := loadAppNames(appDirs)
		if err != nil {
			logger.Error("cannot read application configuration", "error", err)
			return 1
		}
		d, p, closeDBs, err := openDatabases(logger, *dbFile, names)
		if err != nil {
			logger.Error("cannot set up databases", "file", *dbFile, "error", err)
			return 1
		}
		defer closeDBs() // registered before the applications' Close, so it runs after them
		dbs, pools = d, p
	}

	// Precedence for limits: a flag given on the command line, then the
	// application's hoosier.toml, then the built-in default (zero values are
	// filled in by appmgr). Flags apply to every application.
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })

	// Default-deny again: without -storage or -storage-memory no application
	// gets a storage module or res.file.
	var storageFor storageGrants
	if *storageFile != "" || *storageMemory {
		names, err := loadAppNames(appDirs)
		if err != nil {
			logger.Error("cannot read application configuration", "error", err)
			return 1
		}
		storageOpts.AppNames = names
		storageFor, err = storageSetup(logger, storageOpts)
		if err != nil {
			logger.Error("cannot set up storage", "error", err)
			return 1
		}
	}

	var sites []server.Site
	var apps []*appmgr.App
	var names []string
	for _, dir := range appDirs {
		abs, err := filepath.Abs(dir)
		if err != nil {
			logger.Error("bad application path", "dir", dir, "error", err)
			return 1
		}
		appCfg, err := config.LoadApp(abs)
		if err != nil {
			logger.Error("cannot read application configuration", "dir", abs, "error", err)
			return 1
		}
		poolSize := appCfg.Limits.PoolSize
		if given["workers"] {
			poolSize = *workers
		}
		requestTimeout := appCfg.Limits.RequestTimeout
		if given["request-timeout"] {
			requestTimeout = *timeout
		}
		maxBodyBytes := appCfg.Limits.MaxBodyBytes
		if given["max-body"] {
			maxBodyBytes = *maxBody
		}

		// The apps module exists only in applications that hold a grant.
		var caller luaapi.AppCaller
		if len(perms.Targets(appCfg.Name)) > 0 {
			caller = apphub.CallerFor(appCfg.Name)
		}

		// The db module exists only in applications that hold a database grant.
		var database idb.Database
		if grant := dbs.For(appCfg.Name); grant != nil {
			if pool := pools[grant.Name]; pool != nil {
				database = pool
			}
		}

		// The storage module and res.file exist only in applications that hold a
		// storage grant.
		var storage *luaapi.StorageGrant
		if storageFor != nil {
			storage = storageFor(appCfg.Name)
		}

		a, err := appmgr.New(appmgr.Config{
			Apps:            caller,
			DB:              database,
			Storage:         storage,
			CPU:             cpuPool,
			Password:        pwParams,
			MountPrefix:     appCfg.Mount.Prefix,
			InsecureCookies: *insecureCookies,
			Sessions:        sessions,
			UploadBudget:    uploads,
			Name:            appCfg.Name,
			Dir:             abs,
			Entry:           appCfg.Entry,
			DocRoot:         appCfg.DocRoot,
			Index:           appCfg.Index,
			PoolSize:        poolSize,
			RequestTimeout:  requestTimeout,
			LoadTimeout:     appCfg.Limits.LoadTimeout,
			MaxBodyBytes:    maxBodyBytes,
			MaxUsesPerState: appCfg.Limits.MaxUsesPerState,
			Logger:          logger,
		})
		if err != nil {
			logger.Error("cannot load application", "dir", abs, "error", err)
			return 1
		}
		defer a.Close()
		if err := apphub.Register(a); err != nil {
			logger.Error("cannot register application", "dir", abs, "error", err)
			return 1
		}
		apps = append(apps, a)
		names = append(names, appCfg.Name)
		sites = append(sites, server.Site{App: a, Mount: appCfg.Mount})
		logger.Info("mounted", "app", appCfg.Name, "host", appCfg.Mount.Host, "prefix", appCfg.Mount.Prefix, "database", database != nil, "storage", storage != nil)
	}

	if err := perms.Validate(names); err != nil {
		logger.Error("invalid permissions file", "error", err)
		return 1
	}
	if perms != nil {
		logger.Info("permissions loaded", "rules", len(perms.Rules()))
	}

	srv, err := server.New(server.Config{
		Addr:        *addr,
		Sites:       sites,
		Logger:      logger,
		TLSCertFile: *certFile,
		TLSKeyFile:  *keyFile,
	})
	if err != nil {
		logger.Error("cannot create server", "error", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *watch {
		for _, a := range apps {
			go a.Watch(ctx, time.Second)
		}
		logger.Info("watching for changes", "apps", len(apps))
	}
	if len(reloadSignals) > 0 {
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, reloadSignals...)
		defer signal.Stop(hup)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-hup:
					logger.Info("reload requested")
					for _, a := range apps {
						_ = a.Reload() // failures are logged by Reload; the old version keeps serving
					}
				}
			}
		}()
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server failed", "error", err)
			return 1
		}
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("shutdown incomplete", "error", err)
			return 1
		}
	}
	return 0
}
