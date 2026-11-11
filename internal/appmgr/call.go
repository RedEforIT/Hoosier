package appmgr

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"

	"git.initstack.org/initstack/Hoosier/internal/luaapi"
)

// maxCallResponse caps what one cross-application call may return.
const maxCallResponse = 8 << 20

var errCallResponseTooLarge = errors.New("response too large")

// memWriter is an http.ResponseWriter that keeps the response in memory.
type memWriter struct {
	h      http.Header
	status int
	buf    bytes.Buffer
	over   bool
}

func (m *memWriter) Header() http.Header { return m.h }

func (m *memWriter) WriteHeader(code int) {
	if m.status == 0 {
		m.status = code
	}
}

func (m *memWriter) Write(p []byte) (int, error) {
	m.WriteHeader(http.StatusOK)
	if m.buf.Len()+len(p) > maxCallResponse {
		m.over = true
		return 0, errCallResponseTooLarge
	}
	return m.buf.Write(p)
}

// Call serves a request made by another application in this process and
// returns the response. It goes through ServeHTTP, so routes, the document
// root, middleware, error pages, the body limit and the request timeout all
// apply. ctx carries the caller's deadline and its cross-application
// metadata (see luaapi.WithCall); the request timeout can only shorten it.
// Permission checks are the caller's job (see package hub).
func (a *App) Call(ctx context.Context, cr luaapi.CallRequest) (*luaapi.Response, error) {
	hdr := cr.Header.Clone()
	if hdr == nil {
		hdr = http.Header{}
	}
	r := &http.Request{
		Method:        cr.Method,
		URL:           &url.URL{Path: cr.Path, RawQuery: cr.Query.Encode()},
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        hdr,
		Body:          io.NopCloser(bytes.NewReader(cr.Body)),
		ContentLength: int64(len(cr.Body)),
		Host:          a.cfg.Name + ".internal",
		RemoteAddr:    "internal",
	}
	r = r.WithContext(ctx)
	w := &memWriter{h: http.Header{}}
	a.ServeHTTP(w, r)
	if w.over {
		return nil, errCallResponseTooLarge
	}
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	return &luaapi.Response{Status: status, Header: w.h, Body: w.buf.Bytes()}, nil
}
