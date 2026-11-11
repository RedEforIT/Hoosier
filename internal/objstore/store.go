// Package objstore is Hoosier's object storage layer: the Store interface
// that applications' files go through, key and prefix rules, per-application
// confinement, and a RAM-only implementation for tests and development.
//
// Nothing here writes to local disk. Objects live in the backing store (S3 in
// production) or, for Memory, in process memory.
package objstore

import (
	"context"
	"time"
)

const (
	// DefaultListLimit is used when ListOptions.Limit is zero or negative.
	DefaultListLimit = 100
	// MaxListLimit is the most keys one List call returns.
	MaxListLimit = 1000
)

// Info describes a stored object.
type Info struct {
	Size        int64
	ContentType string
	ETag        string // opaque; compare for equality only
	Modified    time.Time
}

// Object is Info plus the bytes. Data is shared and must be treated as
// read-only: stores and caches hand the same slice to every reader so a file
// can be served without copying it.
type Object struct {
	Info
	Data []byte
}

// PutOptions are the optional parts of a Put.
type PutOptions struct {
	ContentType string // empty means DefaultContentType
}

// ListOptions bound a listing.
type ListOptions struct {
	Limit int    // 0 or less means DefaultListLimit; capped at MaxListLimit
	After string // return only keys greater than this one
}

// ListResult is one page of keys in ascending order. Next is the last key of
// the page when more keys follow, else "".
type ListResult struct {
	Keys []string
	Next string
}

// Store is an object store. Every method takes the caller's context and stops
// when it ends. Errors are *Error values (see KindOf).
//
// Presigned URLs are not part of this interface yet; the S3 backend adds them
// as a separate optional interface (build step 5 in docs/STORAGE_DESIGN.md).
type Store interface {
	// Put stores data under key and returns only after the store has it.
	Put(ctx context.Context, key string, data []byte, opts PutOptions) (Info, error)
	// Get returns the object, or an error matching ErrNotFound.
	Get(ctx context.Context, key string) (*Object, error)
	// GetIfChanged is Get with a validator: when etag still matches, it returns
	// (nil, true, nil) without the bytes.
	GetIfChanged(ctx context.Context, key, etag string) (obj *Object, notModified bool, err error)
	// Head returns the metadata, or an error matching ErrNotFound.
	Head(ctx context.Context, key string) (Info, error)
	// Delete removes the object. Deleting a missing key is not an error.
	Delete(ctx context.Context, key string) error
	// Copy duplicates an object inside the store and returns the new Info.
	Copy(ctx context.Context, from, to string) (Info, error)
	// List returns keys that start with prefix.
	List(ctx context.Context, prefix string, opts ListOptions) (ListResult, error)
}

func listLimit(n int) int {
	switch {
	case n <= 0:
		return DefaultListLimit
	case n > MaxListLimit:
		return MaxListLimit
	}
	return n
}
