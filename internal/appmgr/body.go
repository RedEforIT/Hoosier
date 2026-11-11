package appmgr

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"sync"

	"git.initstack.org/initstack/Hoosier/internal/luaapi"
)

// DefaultUploadBudgetBytes is the memory request bodies may hold at once when
// Config.UploadBudget is nil (64 MiB).
const DefaultUploadBudgetBytes = 64 << 20

// Budget bounds the memory that request bodies hold at the same time, across
// every application that shares it.
//
// Hoosier buffers a whole request body in memory before any Lua state runs
// (it never spools to disk), so without a budget a handful of large uploads
// could use all the memory the process has. A request reserves its share before
// it reads; when the budget is spent the request is answered 503 at once, and a
// request that could never fit is answered 413.
//
// A Budget is safe for concurrent use.
type Budget struct {
	mu    sync.Mutex
	limit int64
	used  int64
}

// NewBudget returns a budget of limit bytes. A limit below 1 is raised to 1.
func NewBudget(limit int64) *Budget {
	if limit < 1 {
		limit = 1
	}
	return &Budget{limit: limit}
}

// Limit is the size of the budget in bytes.
func (b *Budget) Limit() int64 { return b.limit }

// Used is how many bytes are reserved right now.
func (b *Budget) Used() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// TryReserve reserves n bytes and reports whether it could. It never waits.
func (b *Budget) TryReserve(n int64) bool {
	if n < 0 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.limit-b.used {
		return false
	}
	b.used += n
	return true
}

// Release gives n reserved bytes back. Releasing more than is reserved is a
// bug in the caller; the count is clamped at zero so it cannot go negative.
func (b *Budget) Release(n int64) {
	if n <= 0 {
		return
	}
	b.mu.Lock()
	b.used -= n
	if b.used < 0 {
		b.used = 0
	}
	b.mu.Unlock()
}

var defaultBudget = NewBudget(DefaultUploadBudgetBytes)

// reservation is one request's share of a Budget.
type reservation struct {
	b    *Budget
	held int64
}

// grow raises the reservation to at least to bytes.
func (r *reservation) grow(to int64) bool {
	if to <= r.held {
		return true
	}
	if !r.b.TryReserve(to - r.held) {
		return false
	}
	r.held = to
	return true
}

// shrink lowers the reservation to keep bytes.
func (r *reservation) shrink(keep int64) {
	if keep < 0 {
		keep = 0
	}
	if keep >= r.held {
		return
	}
	r.b.Release(r.held - keep)
	r.held = keep
}

func (r *reservation) release() {
	r.b.Release(r.held)
	r.held = 0
}

const (
	// A body is held in Go as bytes and, for most requests, again as the Lua
	// string req.body, so the budget counts it twice.
	bodyCopies = 2
	readChunk  = 32 << 10
	// While the length is not known up front the reservation grows in steps.
	reserveStep = 256 << 10
)

// readBody reads the request body into memory under limit and the shared
// budget. On failure it has already written the response and returns ok =
// false; the caller must still release the reservation. On success the caller
// owns the reservation and releases it when the request is done.
//
//	413  the declared length is over limit, the body turned out longer, or it
//	     could never fit the budget
//	503  the budget is spent right now (Retry-After: 1)
//	400  the body could not be read
func (a *App) readBody(w http.ResponseWriter, r *http.Request, limit int64) (body []byte, res *reservation, ok bool) {
	res = &reservation{b: a.budget}
	if r.ContentLength > limit {
		plain(w, http.StatusRequestEntityTooLarge, "Payload Too Large")
		return nil, res, false
	}
	var buf []byte
	if r.ContentLength > 0 {
		need := r.ContentLength * bodyCopies
		if need > a.budget.Limit() {
			plain(w, http.StatusRequestEntityTooLarge, "Payload Too Large")
			return nil, res, false
		}
		if !res.grow(need) {
			busy(w)
			return nil, res, false
		}
		buf = make([]byte, 0, r.ContentLength)
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	chunk := make([]byte, readChunk)
	for {
		n, err := r.Body.Read(chunk)
		if n > 0 {
			if need := (int64(len(buf)) + int64(n)) * bodyCopies; need > res.held {
				if need > a.budget.Limit() {
					plain(w, http.StatusRequestEntityTooLarge, "Payload Too Large")
					return nil, res, false
				}
				if !res.grow(min(need+reserveStep, a.budget.Limit())) && !res.grow(need) {
					busy(w)
					return nil, res, false
				}
			}
			buf = append(buf, chunk[:n]...)
		}
		if err == io.EOF {
			return buf, res, true
		}
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				plain(w, http.StatusRequestEntityTooLarge, "Payload Too Large")
			} else {
				plain(w, http.StatusBadRequest, "Bad Request")
			}
			return nil, res, false
		}
	}
}

func busy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	plain(w, http.StatusServiceUnavailable, "Service Unavailable")
}

// multipartBoundary returns the boundary when the request is a
// multipart/form-data body.
func multipartBoundary(r *http.Request) (string, bool) {
	ct, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || ct != "multipart/form-data" {
		return "", false
	}
	return params["boundary"], true
}

// multipartBytes is the memory the parsed parts keep: files once, text fields
// twice (the Go string and the Lua string made from it).
func multipartBytes(m *luaapi.Multipart) int64 {
	var n int64
	for k, v := range m.Fields {
		n += int64(len(k)+len(v)) * bodyCopies
	}
	for k, f := range m.Files {
		n += int64(len(k) + len(f.Data) + len(f.Filename) + len(f.ContentType))
	}
	return n
}
