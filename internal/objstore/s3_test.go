package objstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func TestCleanETag(t *testing.T) {
	for in, want := range map[string]string{`"abc"`: "abc", "abc": "abc", `""`: "", "": ""} {
		if got := cleanETag(in); got != want {
			t.Errorf("cleanETag(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidateS3Config(t *testing.T) {
	good := S3Config{
		Endpoint: "https://s3.example.com", Region: "eu-central-1", Bucket: "b",
		AccessKey: "a", SecretKey: "s", MaxObjectBytes: 1 << 20,
	}
	if host, secure, err := validateS3Config(good); err != nil || host != "s3.example.com" || !secure {
		t.Fatalf("good config: %q %v %v", host, secure, err)
	}
	local := good
	local.Endpoint = "http://127.0.0.1:9000"
	if host, secure, err := validateS3Config(local); err != nil || host != "127.0.0.1:9000" || secure {
		t.Fatalf("local config: %q %v %v", host, secure, err)
	}
	for name, mut := range map[string]func(*S3Config){
		"no endpoint":     func(c *S3Config) { c.Endpoint = "" },
		"bare host":       func(c *S3Config) { c.Endpoint = "s3.example.com" },
		"ftp":             func(c *S3Config) { c.Endpoint = "ftp://s3.example.com" },
		"path":            func(c *S3Config) { c.Endpoint = "https://s3.example.com/bucket" },
		"no bucket":       func(c *S3Config) { c.Bucket = "" },
		"no region":       func(c *S3Config) { c.Region = "" },
		"no access key":   func(c *S3Config) { c.AccessKey = "" },
		"no secret key":   func(c *S3Config) { c.SecretKey = "" },
		"zero max object": func(c *S3Config) { c.MaxObjectBytes = 0 },
	} {
		c := good
		mut(&c)
		if _, _, err := validateS3Config(c); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestNewS3RejectsBadConfigBeforeAnyNetworkCall(t *testing.T) {
	_, err := NewS3(context.Background(), S3Config{Endpoint: "nope"})
	if err == nil {
		t.Fatal("want an error")
	}
}

type fakeNetErr struct{ timeout bool }

func (e fakeNetErr) Error() string   { return "net failure" }
func (e fakeNetErr) Timeout() bool   { return e.timeout }
func (e fakeNetErr) Temporary() bool { return false }

var _ net.Error = fakeNetErr{}

func TestS3ErrMapping(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		err  error
		want Kind
	}{
		{"nil", nil, ""},
		{"no such key", minio.ErrorResponse{Code: "NoSuchKey", StatusCode: 404}, KindNotFound},
		{"head 404 without code", minio.ErrorResponse{StatusCode: 404}, KindNotFound},
		{"access denied", minio.ErrorResponse{Code: "AccessDenied", StatusCode: 403}, KindDenied},
		{"bad key id", minio.ErrorResponse{Code: "InvalidAccessKeyId", StatusCode: 403}, KindDenied},
		{"bad signature", minio.ErrorResponse{Code: "SignatureDoesNotMatch", StatusCode: 403}, KindDenied},
		{"403 no code", minio.ErrorResponse{StatusCode: 403}, KindDenied},
		{"too large", minio.ErrorResponse{Code: "EntityTooLarge", StatusCode: 400}, KindTooLarge},
		{"slow down", minio.ErrorResponse{Code: "SlowDown", StatusCode: 503}, KindUnavailable},
		{"500", minio.ErrorResponse{StatusCode: 500}, KindUnavailable},
		{"429", minio.ErrorResponse{StatusCode: 429}, KindUnavailable},
		{"no such bucket", minio.ErrorResponse{Code: "NoSuchBucket", StatusCode: 404}, KindUnavailable},
		{"network down", fakeNetErr{}, KindUnavailable},
		{"network timeout", fakeNetErr{timeout: true}, KindTimeout},
		{"deadline", context.DeadlineExceeded, KindTimeout},
		{"canceled", context.Canceled, KindCanceled},
		{"other", errors.New("boom"), KindError},
		{"wrapped", fmt.Errorf("wrap: %w", minio.ErrorResponse{Code: "NoSuchKey", StatusCode: 404}), KindNotFound},
	}
	for _, c := range cases {
		got := KindOf(s3Err(ctx, c.err))
		if got != c.want {
			t.Errorf("%s: kind = %q, want %q", c.name, got, c.want)
		}
	}

	// An ended context wins over whatever the client reported.
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if got := KindOf(s3Err(ended, errors.New("connection reset"))); got != KindCanceled {
		t.Errorf("ended context: kind = %q, want canceled", got)
	}

	// The text an application could see never carries the client's message.
	e := s3Err(ctx, minio.ErrorResponse{Code: "AccessDenied", Message: "secret-bucket-name", StatusCode: 403})
	if strings.Contains(e.Error(), "secret-bucket-name") {
		t.Errorf("error text leaks the client message: %v", e)
	}
	if !errors.Is(s3Err(ctx, minio.ErrorResponse{Code: "NoSuchKey"}), ErrNotFound) {
		t.Error("not_found must match ErrNotFound")
	}
}

// ---- live tests ----
//
// These talk to a real S3-compatible bucket and are skipped unless it is
// configured. A local MinIO is enough:
//
//	docker run -p 9000:9000 -e MINIO_ROOT_USER=test -e MINIO_ROOT_PASSWORD=testtest123 \
//	  quay.io/minio/minio server /data     (then create the bucket)
//	HOOSIER_TEST_S3_ENDPOINT=http://127.0.0.1:9000 HOOSIER_TEST_S3_BUCKET=hoosier-test \
//	HOOSIER_TEST_S3_ACCESS_KEY=test HOOSIER_TEST_S3_SECRET_KEY=testtest123 \
//	go test -race -run Live ./internal/objstore/
//
// HOOSIER_TEST_S3_REGION (default us-east-1) and HOOSIER_TEST_S3_VIRTUAL_HOST=1
// (use host-style bucket addressing) are optional. Every test writes under its
// own random prefix and deletes what it made.

// ensureTestBucket creates the test bucket when HOOSIER_TEST_S3_CREATE_BUCKET=1,
// for a local server that starts empty. It does nothing if the bucket exists.
func ensureTestBucket(t *testing.T, endpoint, region string) {
	t.Helper()
	u, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	c, err := minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(os.Getenv("HOOSIER_TEST_S3_ACCESS_KEY"), os.Getenv("HOOSIER_TEST_S3_SECRET_KEY"), ""),
		Secure:       u.Scheme == "https",
		Region:       region,
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	bucket := os.Getenv("HOOSIER_TEST_S3_BUCKET")
	if ok, err := c.BucketExists(ctx, bucket); err == nil && ok {
		return
	}
	if err := c.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: region}); err != nil {
		t.Fatalf("creating test bucket: %v", err)
	}
}

func liveS3(t *testing.T) (*S3, string) {
	t.Helper()
	endpoint := os.Getenv("HOOSIER_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("HOOSIER_TEST_S3_ENDPOINT not set; skipping live S3 test")
	}
	region := os.Getenv("HOOSIER_TEST_S3_REGION")
	if region == "" {
		region = "us-east-1"
	}
	if os.Getenv("HOOSIER_TEST_S3_CREATE_BUCKET") == "1" {
		ensureTestBucket(t, endpoint, region)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	s, err := NewS3(ctx, S3Config{
		Endpoint:       endpoint,
		Region:         region,
		Bucket:         os.Getenv("HOOSIER_TEST_S3_BUCKET"),
		PathStyle:      os.Getenv("HOOSIER_TEST_S3_VIRTUAL_HOST") != "1",
		AccessKey:      os.Getenv("HOOSIER_TEST_S3_ACCESS_KEY"),
		SecretKey:      os.Getenv("HOOSIER_TEST_S3_SECRET_KEY"),
		MaxObjectBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	prefix := "test-" + hex.EncodeToString(b[:]) + "/"
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for {
			res, err := s.List(ctx, prefix, ListOptions{Limit: 1000})
			if err != nil || len(res.Keys) == 0 {
				return
			}
			for _, k := range res.Keys {
				_ = s.Delete(ctx, k)
			}
		}
	})
	return s, prefix
}

func TestLiveS3RoundTrip(t *testing.T) {
	s, p := liveS3(t)
	ctx := context.Background()

	info, err := s.Put(ctx, p+"a.txt", []byte("hello"), PutOptions{ContentType: "text/plain"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != 5 || info.ETag == "" || info.ContentType != "text/plain" {
		t.Errorf("Put info = %+v", info)
	}
	o, err := s.Get(ctx, p+"a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(o.Data) != "hello" || o.ContentType != "text/plain" || o.ETag != info.ETag || o.Size != 5 {
		t.Errorf("Get = %+v %q (Put etag %q)", o.Info, o.Data, info.ETag)
	}
	h, err := s.Head(ctx, p+"a.txt")
	if err != nil || h.ETag != info.ETag || h.Size != 5 {
		t.Errorf("Head = %+v, %v", h, err)
	}

	// An empty object is a real object.
	if _, err := s.Put(ctx, p+"empty", nil, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	e, err := s.Get(ctx, p+"empty")
	if err != nil || len(e.Data) != 0 || e.ContentType != DefaultContentType {
		t.Errorf("empty object: %+v, %v", e, err)
	}

	// Overwrite changes the ETag.
	info2, err := s.Put(ctx, p+"a.txt", []byte("hello again"), PutOptions{ContentType: "text/plain"})
	if err != nil {
		t.Fatal(err)
	}
	if info2.ETag == info.ETag {
		t.Error("ETag did not change on overwrite")
	}
}

func TestLiveS3Missing(t *testing.T) {
	s, p := liveS3(t)
	ctx := context.Background()
	if _, err := s.Get(ctx, p+"nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get missing: %v", err)
	}
	if _, err := s.Head(ctx, p+"nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Head missing: %v", err)
	}
	if err := s.Delete(ctx, p+"nope"); err != nil {
		t.Errorf("Delete missing must not be an error: %v", err)
	}
	if _, err := s.Copy(ctx, p+"nope", p+"dst"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Copy of a missing source: %v", err)
	}
}

func TestLiveS3GetIfChanged(t *testing.T) {
	s, p := liveS3(t)
	ctx := context.Background()
	info, err := s.Put(ctx, p+"k", []byte("v1"), PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	o, notMod, err := s.GetIfChanged(ctx, p+"k", info.ETag)
	if err != nil || !notMod || o != nil {
		t.Errorf("same etag: %v %v %v", o, notMod, err)
	}
	o, notMod, err = s.GetIfChanged(ctx, p+"k", `"stale"`)
	if err != nil || notMod || o == nil || string(o.Data) != "v1" {
		t.Errorf("stale etag: %v %v %v", o, notMod, err)
	}
	if _, _, err := s.GetIfChanged(ctx, p+"gone", "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
}

func TestLiveS3CopyAndDelete(t *testing.T) {
	s, p := liveS3(t)
	ctx := context.Background()
	if _, err := s.Put(ctx, p+"src", []byte("data"), PutOptions{ContentType: "image/png"}); err != nil {
		t.Fatal(err)
	}
	ci, err := s.Copy(ctx, p+"src", p+"dst")
	if err != nil {
		t.Fatal(err)
	}
	if ci.Size != 4 || ci.ContentType != "image/png" {
		t.Errorf("Copy info = %+v", ci)
	}
	d, err := s.Get(ctx, p+"dst")
	if err != nil || string(d.Data) != "data" {
		t.Errorf("copy: %v %v", d, err)
	}
	if err := s.Delete(ctx, p+"src"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, p+"src"); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted object still readable: %v", err)
	}
	if _, err := s.Get(ctx, p+"dst"); err != nil {
		t.Errorf("the copy must survive deleting the source: %v", err)
	}
}

func TestLiveS3Limits(t *testing.T) {
	s, p := liveS3(t)
	ctx := context.Background()
	if _, err := s.Put(ctx, p+"big", make([]byte, 1<<20+1), PutOptions{}); KindOf(err) != KindTooLarge {
		t.Errorf("Put over the limit: %v", err)
	}
	if _, err := s.Put(ctx, p+"fits", make([]byte, 1<<20), PutOptions{}); err != nil {
		t.Errorf("Put exactly at the limit: %v", err)
	}

	// An object written by someone else over the limit is refused by Get, not read.
	other := *s
	other.max = 1 << 30
	if _, err := other.Put(ctx, p+"huge", make([]byte, 2<<20), PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, p+"huge"); KindOf(err) != KindTooLarge {
		t.Errorf("Get over the limit: %v", err)
	}
	if _, err := s.Copy(ctx, p+"huge", p+"huge2"); KindOf(err) != KindTooLarge {
		t.Errorf("Copy over the limit: %v", err)
	}
}

func TestLiveS3List(t *testing.T) {
	s, p := liveS3(t)
	ctx := context.Background()
	keys := []string{"a", "b", "c/d", "c/e", "f"}
	for _, k := range keys {
		if _, err := s.Put(ctx, p+k, []byte(k), PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	after := ""
	pages := 0
	for {
		res, err := s.List(ctx, p, ListOptions{Limit: 2, After: after})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		got = append(got, res.Keys...)
		if res.Next == "" {
			break
		}
		after = res.Next
		if pages > 10 {
			t.Fatal("paging does not end")
		}
	}
	want := make([]string, len(keys))
	for i, k := range keys {
		want[i] = p + k
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("paged listing = %v, want %v", got, want)
	}
	if pages != 3 {
		t.Errorf("pages = %d, want 3 (2+2+1)", pages)
	}

	res, err := s.List(ctx, p+"c/", ListOptions{})
	if err != nil || len(res.Keys) != 2 || res.Next != "" {
		t.Errorf("prefix listing = %+v, %v", res, err)
	}
	res, err = s.List(ctx, p+"zzz", ListOptions{})
	if err != nil || len(res.Keys) != 0 || res.Next != "" {
		t.Errorf("empty listing = %+v, %v", res, err)
	}
}

func TestLiveS3ContextAndBadKeys(t *testing.T) {
	s, p := liveS3(t)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Get(ended, p+"x"); KindOf(err) != KindCanceled {
		t.Errorf("Get with an ended context: %v", err)
	}
	if _, err := s.Put(ended, p+"x", []byte("v"), PutOptions{}); KindOf(err) != KindCanceled {
		t.Errorf("Put with an ended context: %v", err)
	}
	for _, k := range []string{"", "../x", "a//b", "/a", "a b"} {
		if _, err := s.Get(context.Background(), k); KindOf(err) != KindInvalid {
			t.Errorf("Get(%q): %v, want invalid", k, err)
		}
	}
	if _, err := s.Put(context.Background(), p+"x", []byte("v"), PutOptions{ContentType: "bad\r\nheader: x"}); KindOf(err) != KindInvalid {
		t.Errorf("bad content type: %v", err)
	}
}
