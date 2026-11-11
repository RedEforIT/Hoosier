package objstore

import (
	"context"
	"errors"
	"fmt"
)

// Kind classifies a storage failure. The kinds are the only thing a Lua
// application ever sees of an error: the underlying text (which can name the
// endpoint, the bucket or a key) goes to the log and nowhere else.
type Kind string

const (
	KindNotFound    Kind = "not_found"
	KindTooLarge    Kind = "too_large"
	KindTimeout     Kind = "timeout"
	KindCanceled    Kind = "canceled"
	KindDenied      Kind = "denied"
	KindUnavailable Kind = "unavailable"
	KindInvalid     Kind = "invalid" // a bad key, prefix or content type: a bug in the caller
	KindError       Kind = "error"
)

// Error is the error type every Store method returns. Error() is generic on
// purpose; the cause is available through Unwrap for logging.
type Error struct {
	Kind Kind
	Err  error
}

func (e *Error) Error() string { return "objstore: " + string(e.Kind) }

func (e *Error) Unwrap() error { return e.Err }

// Is makes errors.Is(err, ErrNotFound) true for any not_found error, whatever
// its cause.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Err == nil && t.Kind == e.Kind
}

// Sentinels for errors.Is.
var (
	ErrNotFound = &Error{Kind: KindNotFound}
	ErrTooLarge = &Error{Kind: KindTooLarge}
	ErrInvalid  = &Error{Kind: KindInvalid}
)

func newError(kind Kind, err error) *Error { return &Error{Kind: kind, Err: err} }

func invalidf(format string, args ...any) *Error {
	return newError(KindInvalid, fmt.Errorf(format, args...))
}

// KindOf returns the kind of err: "" for nil, the Error's own kind, timeout or
// canceled for context errors, and KindError for anything else.
func KindOf(err error) Kind {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return KindTimeout
	}
	if errors.Is(err, context.Canceled) {
		return KindCanceled
	}
	return KindError
}

// FromContext converts a context error into an Error of kind timeout or
// canceled.
func FromContext(err error) *Error {
	if errors.Is(err, context.DeadlineExceeded) {
		return newError(KindTimeout, err)
	}
	return newError(KindCanceled, err)
}

// ctxError returns a non-nil error when ctx has already ended.
func ctxError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return FromContext(err)
	}
	return nil
}
