package objstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3Config configures the S3 backend. It carries real credentials, so it is
// built by the command line from environment variables and never logged.
type S3Config struct {
	Endpoint       string // scheme://host[:port], no path
	Region         string
	Bucket         string
	PathStyle      bool // bucket in the path (MinIO, most self-hosted stores) instead of the host name
	AccessKey      string
	SecretKey      string
	MaxObjectBytes int64 // largest object Put accepts and Get returns; must be positive
}

// S3 is a Store on an S3-compatible bucket. Keys are used exactly as given:
// confinement to an application's prefix is the job of Confined, which sits on
// top of this store.
//
// Nothing here touches local disk. Bodies are held in memory, which is why
// MaxObjectBytes exists: Get checks the size before it reads, and Put refuses
// before it sends.
type S3 struct {
	client *minio.Client
	bucket string
	max    int64
}

var _ Store = (*S3)(nil)

func validateS3Config(cfg S3Config) (host string, secure bool, err error) {
	u, perr := url.Parse(cfg.Endpoint)
	if perr != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", false, errors.New("s3: endpoint must be http(s)://host[:port]")
	}
	if u.Path != "" && u.Path != "/" {
		return "", false, errors.New("s3: endpoint must not have a path")
	}
	if cfg.Bucket == "" {
		return "", false, errors.New("s3: bucket is empty")
	}
	if cfg.Region == "" {
		return "", false, errors.New("s3: region is empty")
	}
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return "", false, errors.New("s3: access key or secret key is empty")
	}
	if cfg.MaxObjectBytes <= 0 {
		return "", false, errors.New("s3: MaxObjectBytes must be positive")
	}
	return u.Host, u.Scheme == "https", nil
}

// NewS3 connects to the bucket and checks that it exists and that the
// credentials can reach it, so a wrong endpoint, bucket or key fails at
// start-up and not on the first request. ctx bounds that check.
func NewS3(ctx context.Context, cfg S3Config) (*S3, error) {
	host, secure, err := validateS3Config(cfg)
	if err != nil {
		return nil, err
	}
	lookup := minio.BucketLookupDNS
	if cfg.PathStyle {
		lookup = minio.BucketLookupPath
	}
	client, err := minio.New(host, &minio.Options{
		Creds:        credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure:       secure,
		Region:       cfg.Region,
		BucketLookup: lookup,
	})
	if err != nil {
		return nil, fmt.Errorf("s3: cannot create client: %w", err)
	}
	ok, err := client.BucketExists(ctx, cfg.Bucket)
	if err != nil {
		return nil, fmt.Errorf("s3: cannot reach bucket %q: %w", cfg.Bucket, err)
	}
	if !ok {
		return nil, fmt.Errorf("s3: bucket %q does not exist", cfg.Bucket)
	}
	return &S3{client: client, bucket: cfg.Bucket, max: cfg.MaxObjectBytes}, nil
}

// cleanETag drops the quotes S3 puts around entity tags, so tags from
// different calls compare equal.
func cleanETag(s string) string { return strings.Trim(s, `"`) }

// s3Err converts an error from the client into an *Error. Whatever the client
// said (it can name the endpoint, bucket or key) stays in Err for the log.
func s3Err(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var own *Error
	if errors.As(err, &own) {
		return own
	}
	if cerr := ctx.Err(); cerr != nil {
		return FromContext(cerr)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return FromContext(err)
	}
	var resp minio.ErrorResponse
	if !errors.As(err, &resp) {
		resp = minio.ErrorResponse{}
	}
	switch resp.Code {
	case "NoSuchKey", "NotFound":
		return newError(KindNotFound, err)
	case "AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch", "AllAccessDisabled", "AccountProblem":
		return newError(KindDenied, err)
	case "EntityTooLarge":
		return newError(KindTooLarge, err)
	case "SlowDown", "ServiceUnavailable", "InternalError", "RequestTimeout", "NoSuchBucket":
		return newError(KindUnavailable, err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return newError(KindNotFound, err)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return newError(KindDenied, err)
	case resp.StatusCode == http.StatusRequestEntityTooLarge:
		return newError(KindTooLarge, err)
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return newError(KindUnavailable, err)
	}
	var ne net.Error
	if errors.As(err, &ne) {
		if ne.Timeout() {
			return newError(KindTimeout, err)
		}
		return newError(KindUnavailable, err)
	}
	return newError(KindError, err)
}

func infoFrom(oi minio.ObjectInfo) Info {
	ct := oi.ContentType
	if ct == "" {
		ct = DefaultContentType
	}
	return Info{Size: oi.Size, ContentType: ct, ETag: cleanETag(oi.ETag), Modified: oi.LastModified.UTC()}
}

func (s *S3) Put(ctx context.Context, key string, data []byte, opts PutOptions) (Info, error) {
	if err := ctxError(ctx); err != nil {
		return Info{}, err
	}
	if err := ValidKey(key); err != nil {
		return Info{}, err
	}
	ct, err := normalizeContentType(opts.ContentType)
	if err != nil {
		return Info{}, err
	}
	if int64(len(data)) > s.max {
		return Info{}, newError(KindTooLarge, errors.New("object is over the size limit"))
	}
	ui, err := s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: ct})
	if err != nil {
		return Info{}, s3Err(ctx, err)
	}
	mod := ui.LastModified
	if mod.IsZero() {
		mod = time.Now()
	}
	return Info{Size: int64(len(data)), ContentType: ct, ETag: cleanETag(ui.ETag), Modified: mod.UTC()}, nil
}

func (s *S3) Get(ctx context.Context, key string) (*Object, error) {
	if err := ctxError(ctx); err != nil {
		return nil, err
	}
	if err := ValidKey(key); err != nil {
		return nil, err
	}
	o, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, s3Err(ctx, err)
	}
	defer o.Close()
	st, err := o.Stat() // this is the request that can fail with "not found"
	if err != nil {
		return nil, s3Err(ctx, err)
	}
	if st.Size > s.max {
		return nil, newError(KindTooLarge, errors.New("stored object is over the size limit"))
	}
	buf := make([]byte, st.Size)
	if _, err := io.ReadFull(o, buf); err != nil {
		return nil, s3Err(ctx, err)
	}
	return &Object{Info: infoFrom(st), Data: buf}, nil
}

func (s *S3) GetIfChanged(ctx context.Context, key, etag string) (*Object, bool, error) {
	if err := ctxError(ctx); err != nil {
		return nil, false, err
	}
	if err := ValidKey(key); err != nil {
		return nil, false, err
	}
	if etag != "" {
		st, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
		if err != nil {
			return nil, false, s3Err(ctx, err)
		}
		if cleanETag(st.ETag) == cleanETag(etag) {
			return nil, true, nil
		}
	}
	// Changed (or no validator): read it. If it changes again in between, the
	// object returned carries the newer ETag, which is what a cache wants.
	obj, err := s.Get(ctx, key)
	if err != nil {
		return nil, false, err
	}
	return obj, false, nil
}

func (s *S3) Head(ctx context.Context, key string) (Info, error) {
	if err := ctxError(ctx); err != nil {
		return Info{}, err
	}
	if err := ValidKey(key); err != nil {
		return Info{}, err
	}
	st, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return Info{}, s3Err(ctx, err)
	}
	return infoFrom(st), nil
}

func (s *S3) Delete(ctx context.Context, key string) error {
	if err := ctxError(ctx); err != nil {
		return err
	}
	if err := ValidKey(key); err != nil {
		return err
	}
	err := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
	if err != nil {
		if e := s3Err(ctx, err); KindOf(e) != KindNotFound {
			return e
		}
	}
	return nil
}

func (s *S3) Copy(ctx context.Context, from, to string) (Info, error) {
	if err := ctxError(ctx); err != nil {
		return Info{}, err
	}
	if err := ValidKey(from); err != nil {
		return Info{}, err
	}
	if err := ValidKey(to); err != nil {
		return Info{}, err
	}
	// Look at the source first: a missing source is not_found, and an object
	// over the limit is not duplicated into one Get would refuse.
	src, err := s.Head(ctx, from)
	if err != nil {
		return Info{}, err
	}
	if src.Size > s.max {
		return Info{}, newError(KindTooLarge, errors.New("source object is over the size limit"))
	}
	_, err = s.client.CopyObject(ctx,
		minio.CopyDestOptions{Bucket: s.bucket, Object: to},
		minio.CopySrcOptions{Bucket: s.bucket, Object: from})
	if err != nil {
		return Info{}, s3Err(ctx, err)
	}
	return s.Head(ctx, to)
}

func (s *S3) List(ctx context.Context, prefix string, opts ListOptions) (ListResult, error) {
	if err := ctxError(ctx); err != nil {
		return ListResult{}, err
	}
	if err := ValidPrefix(prefix); err != nil {
		return ListResult{}, err
	}
	if opts.After != "" {
		if err := ValidPrefix(opts.After); err != nil {
			return ListResult{}, err
		}
	}
	limit := listLimit(opts.Limit)

	lctx, cancel := context.WithCancel(ctx)
	defer cancel() // ends the client's listing goroutine when we stop early

	var keys []string
	for oi := range s.client.ListObjects(lctx, s.bucket, minio.ListObjectsOptions{
		Prefix:     prefix,
		Recursive:  true,
		MaxKeys:    limit + 1,
		StartAfter: opts.After,
	}) {
		if oi.Err != nil {
			return ListResult{}, s3Err(ctx, oi.Err)
		}
		keys = append(keys, oi.Key)
		if len(keys) > limit {
			break
		}
	}
	res := ListResult{Keys: keys}
	if len(keys) > limit {
		res.Keys = keys[:limit]
		res.Next = res.Keys[limit-1]
	}
	return res, nil
}
