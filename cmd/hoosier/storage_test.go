package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.initstack.org/initstack/Hoosier/internal/config"
	"git.initstack.org/initstack/Hoosier/internal/objstore"
)

func storageTestLogger() (*slog.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	return slog.New(slog.NewTextHandler(buf, nil)), buf
}

func writeStorageFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "storage.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const storageTestTOML = `
cache_size = "2GiB"

[[storage]]
name = "files"
endpoint = "https://s3.example.com"
region = "eu-central-1"
bucket = "hoosier-test"
prefix = "apps/"
access_key_env = "HOOSIER_S3_ACCESS_KEY"
secret_key_env = "HOOSIER_S3_SECRET_KEY"
apps = ["forum"]
`

// useFakeS3 replaces openS3 for one test and returns the store it hands out.
func useFakeS3(t *testing.T) *objstore.Memory {
	t.Helper()
	mem := objstore.NewMemory(0)
	old := openS3
	openS3 = func(config.StorageEntry) (objstore.Store, error) { return mem, nil }
	t.Cleanup(func() { openS3 = old })
	return mem
}

func TestCheckStorageFlags(t *testing.T) {
	cases := []struct {
		name string
		o    storageOptions
		ok   bool
	}{
		{"nothing", storageOptions{CacheMiB: 64}, true},
		{"file", storageOptions{File: "s.toml", CacheMiB: 64}, true},
		{"memory", storageOptions{Memory: true, CacheMiB: 64}, true},
		{"both", storageOptions{File: "s.toml", Memory: true, CacheMiB: 64}, false},
		{"cache with file", storageOptions{File: "s.toml", CacheMiB: 512, CacheGiven: true}, true},
		{"cache off", storageOptions{File: "s.toml", CacheMiB: 0, CacheGiven: true}, true},
		{"negative cache", storageOptions{File: "s.toml", CacheMiB: -1, CacheGiven: true}, false},
		{"huge cache", storageOptions{File: "s.toml", CacheMiB: maxStorageCacheMiB + 1, CacheGiven: true}, false},
		{"cache flag with no storage file", storageOptions{CacheMiB: 512, CacheGiven: true}, false},
		{"cache flag with memory backend", storageOptions{Memory: true, CacheMiB: 512, CacheGiven: true}, false},
	}
	for _, c := range cases {
		err := checkStorageFlags(c.o)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok = %v", c.name, err, c.ok)
		}
	}
}

func TestServeRejectsBadStorageFlags(t *testing.T) {
	for _, args := range [][]string{
		{"serve", "-app", "x", "-storage", "s.toml", "-storage-memory"},
		{"serve", "-app", "x", "-storage-cache-mib", "128"},
		{"serve", "-app", "x", "-storage", "s.toml", "-storage-cache-mib", "-5"},
	} {
		if code := run(args); code != 2 {
			t.Errorf("run(%v) = %d, want 2", args, code)
		}
	}
}

func TestWarnBigCache(t *testing.T) {
	cases := []struct {
		name       string
		bytes      int64
		limitMiB   int64
		env        string
		wantWarned bool
	}{
		{"small cache", 512 << 20, 0, "", false},
		{"big cache, no limit", 2 << 30, 0, "", true},
		{"exactly 1 GiB, no limit", 1 << 30, 0, "", true},
		{"big cache with a flag limit", 2 << 30, 4096, "", false},
		{"big cache with GOMEMLIMIT", 2 << 30, 0, "3GiB", false},
		{"no cache", 0, 0, "", false},
	}
	for _, c := range cases {
		logger, logs := storageTestLogger()
		if got := warnBigCache(logger, c.bytes, c.limitMiB, c.env); got != c.wantWarned {
			t.Errorf("%s: warned = %v, want %v", c.name, got, c.wantWarned)
		}
		if c.wantWarned && !strings.Contains(logs.String(), "memory limit") {
			t.Errorf("%s: warning text missing: %s", c.name, logs.String())
		}
	}
}

func TestStorageSetupWithoutAnyFlagGrantsNothing(t *testing.T) {
	logger, _ := storageTestLogger()
	grants, err := storageSetup(logger, storageOptions{AppNames: []string{"forum"}})
	if err != nil {
		t.Fatal(err)
	}
	if g := grants("forum"); g != nil {
		t.Errorf("grant = %v, want nil: no flag means no storage", g)
	}
}

func TestStorageSetupMemoryBackend(t *testing.T) {
	logger, logs := storageTestLogger()
	grants, err := storageSetup(logger, storageOptions{Memory: true, CacheMiB: 64, AppNames: []string{"forum", "blog"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "RAM-only") {
		t.Errorf("the start-up log must say the backend is RAM-only: %s", logs.String())
	}
	if grants("other") != nil {
		t.Error("an application that is not loaded must get nothing")
	}
	forum, blog := grants("forum"), grants("blog")
	if forum == nil || blog == nil {
		t.Fatal("every loaded application should get a grant")
	}
	if forum.MaxObjectBytes != 8<<20 {
		t.Errorf("MaxObjectBytes = %d, want 8 MiB", forum.MaxObjectBytes)
	}
	ctx := context.Background()
	if _, err := forum.Store.Put(ctx, "secret", []byte("forum data"), objstore.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := blog.Store.Get(ctx, "secret"); !errors.Is(err, objstore.ErrNotFound) {
		t.Errorf("blog read forum's object: err = %v, want not found", err)
	}
}

func TestStorageSetupFileBackend(t *testing.T) {
	mem := useFakeS3(t)
	logger, logs := storageTestLogger()
	file := writeStorageFile(t, storageTestTOML)

	grants, err := storageSetup(logger, storageOptions{File: file, CacheMiB: 64, AppNames: []string{"forum", "blog"}})
	if err != nil {
		t.Fatal(err)
	}
	if grants("blog") != nil {
		t.Error("blog is not named in the file and must get no storage")
	}
	forum := grants("forum")
	if forum == nil {
		t.Fatal("forum must get a grant")
	}
	if forum.MaxObjectBytes != 8<<20 {
		t.Errorf("MaxObjectBytes = %d, want the 8 MiB default", forum.MaxObjectBytes)
	}

	// Confined to <prefix><application>/ inside the bucket; written through.
	ctx := context.Background()
	if _, err := forum.Store.Put(ctx, "hello.txt", []byte("hi"), objstore.PutOptions{ContentType: "text/plain"}); err != nil {
		t.Fatal(err)
	}
	o, err := mem.Get(ctx, "apps/forum/hello.txt")
	if err != nil || string(o.Data) != "hi" {
		t.Errorf("backend has %v, %v at apps/forum/hello.txt", o, err)
	}

	// The file says 2GiB and no memory limit was set: the operator is warned.
	if !strings.Contains(logs.String(), "cache_mib=2048") {
		t.Errorf("cache_size from the file was not applied; log:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "no memory limit") {
		t.Errorf("a 2 GiB cache with no memory limit must warn; log:\n%s", logs.String())
	}
}

func TestStorageSetupFlagOverridesFileCacheSize(t *testing.T) {
	useFakeS3(t)
	logger, logs := storageTestLogger()
	file := writeStorageFile(t, storageTestTOML)
	_, err := storageSetup(logger, storageOptions{File: file, CacheMiB: 10, CacheGiven: true, AppNames: []string{"forum"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "cache_mib=10") {
		t.Errorf("the flag must override cache_size; log:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "no memory limit") {
		t.Errorf("a 10 MiB cache must not warn; log:\n%s", logs.String())
	}
}

func TestStorageSetupCacheCanBeSwitchedOff(t *testing.T) {
	mem := useFakeS3(t)
	logger, _ := storageTestLogger()
	file := writeStorageFile(t, storageTestTOML)
	grants, err := storageSetup(logger, storageOptions{File: file, CacheMiB: 0, CacheGiven: true, AppNames: []string{"forum"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := grants("forum").Store.Put(ctx, "k", []byte("v1"), objstore.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	// With no cache every read goes to the backend, so a change made behind our
	// back is seen at once.
	if _, err := mem.Put(ctx, "apps/forum/k", []byte("v2"), objstore.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	o, err := grants("forum").Store.Get(ctx, "k")
	if err != nil || string(o.Data) != "v2" {
		t.Errorf("Get = %v, %v; want v2 straight from the backend", o, err)
	}
}

func TestStorageSetupWildcardGrantsEveryApplication(t *testing.T) {
	useFakeS3(t)
	logger, _ := storageTestLogger()
	file := writeStorageFile(t, strings.Replace(storageTestTOML, `apps = ["forum"]`, `apps = ["*"]`, 1))
	grants, err := storageSetup(logger, storageOptions{File: file, CacheMiB: 64, AppNames: []string{"forum", "blog"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	f, b := grants("forum"), grants("blog")
	if f == nil || b == nil {
		t.Fatal("apps = [\"*\"] must grant every loaded application")
	}
	if _, err := f.Store.Put(ctx, "k", []byte("forum"), objstore.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Store.Get(ctx, "k"); !errors.Is(err, objstore.ErrNotFound) {
		t.Errorf("blog read forum's object through the wildcard grant: %v", err)
	}
}

func TestStorageSetupRefusesUnknownApplicationAndBadFile(t *testing.T) {
	useFakeS3(t)
	logger, _ := storageTestLogger()
	file := writeStorageFile(t, storageTestTOML)
	if _, err := storageSetup(logger, storageOptions{File: file, CacheMiB: 64, AppNames: []string{"blog"}}); err == nil {
		t.Error("a file naming an application that is not loaded must be refused")
	}
	if _, err := storageSetup(logger, storageOptions{File: filepath.Join(t.TempDir(), "missing.toml"), CacheMiB: 64}); err == nil {
		t.Error("a missing storage file must be an error")
	}
	bad := writeStorageFile(t, "cache_size = \"2GB\"\n")
	if _, err := storageSetup(logger, storageOptions{File: bad, CacheMiB: 64}); err == nil {
		t.Error("an invalid storage file must be an error")
	}
}

// A storage file must fail loudly when its bucket cannot be used. Silently
// using RAM for data the operator thinks is in S3 would lose it at the next
// restart.
func TestStorageFileWithoutCredentialsFailsAtStartup(t *testing.T) {
	t.Setenv("HOOSIER_S3_ACCESS_KEY", "")
	t.Setenv("HOOSIER_S3_SECRET_KEY", "")
	logger, _ := storageTestLogger()
	file := writeStorageFile(t, storageTestTOML)
	_, err := storageSetup(logger, storageOptions{File: file, CacheMiB: 64, AppNames: []string{"forum"}})
	if err == nil {
		t.Fatal("expected an error: no credentials in the environment")
	}
	if !strings.Contains(err.Error(), "files") || !strings.Contains(err.Error(), "HOOSIER_S3_ACCESS_KEY") {
		t.Errorf("error should name the entry and the missing variable: %v", err)
	}
}

func TestOpenS3ChecksTheSecretKeyToo(t *testing.T) {
	t.Setenv("HOOSIER_S3_ACCESS_KEY", "some-access-key")
	t.Setenv("HOOSIER_S3_SECRET_KEY", "")
	cfg, err := config.ParseStorage([]byte(storageTestTOML))
	if err != nil {
		t.Fatal(err)
	}
	_, err = openS3(cfg.Entries()[0])
	if err == nil || !strings.Contains(err.Error(), "HOOSIER_S3_SECRET_KEY") {
		t.Errorf("err = %v, want one naming HOOSIER_S3_SECRET_KEY", err)
	}
	if err != nil && strings.Contains(err.Error(), "some-access-key") {
		t.Errorf("error repeats a credential: %v", err)
	}
}
