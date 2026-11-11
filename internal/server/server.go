// Package server is Hoosier's HTTP(S) front end: it assigns request IDs,
// serves static assets, hands everything else to the Lua application, and
// applies conservative timeouts and default security headers.
package server

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"git.initstack.org/initstack/Hoosier/internal/appmgr"
)

const staticPrefix = "/static/"

// Config configures a Server. Give either App (one application at the root)
// or Sites (one or more applications with mounts), not both.
type Config struct {
	Addr        string // default 127.0.0.1:8080 (loopback unless you opt in)
	App         *appmgr.App
	Sites       []Site
	Logger      *slog.Logger
	TLSCertFile string
	TLSKeyFile  string
}

// Server wraps http.Server.
type Server struct {
	http  *http.Server
	cop   *http.CrossOriginProtection
	sites []*site
	log   *slog.Logger
	tls   bool
	cert  string
	key   string
}

// New builds a Server. It does not start listening.
func New(cfg Config) (*Server, error) {
	if cfg.App != nil && len(cfg.Sites) > 0 {
		return nil, errors.New("server: give App or Sites, not both")
	}
	in := cfg.Sites
	if cfg.App != nil {
		in = []Site{{App: cfg.App}}
	}
	sites, err := buildSites(in)
	if err != nil {
		return nil, err
	}
	if (cfg.TLSCertFile == "") != (cfg.TLSKeyFile == "") {
		return nil, errors.New("server: TLS needs both a certificate and a key")
	}
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:8080"
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	s := &Server{
		cop:   http.NewCrossOriginProtection(),
		sites: sites,
		log:   cfg.Logger,
		tls:   cfg.TLSCertFile != "",
		cert:  cfg.TLSCertFile,
		key:   cfg.TLSKeyFile,
	}
	s.http = &http.Server{
		Addr:              cfg.Addr,
		Handler:           http.HandlerFunc(s.handle),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	return s, nil
}

// Handler returns the request handler (useful for tests).
func (s *Server) Handler() http.Handler { return s.http.Handler }

// ListenAndServe blocks until the server stops.
func (s *Server) ListenAndServe() error {
	s.log.Info("listening", "addr", s.http.Addr, "tls", s.tls)
	if s.tls {
		return s.http.ListenAndServeTLS(s.cert, s.key)
	}
	return s.http.ListenAndServe()
}

// Shutdown stops accepting connections and waits for in-flight requests.
func (s *Server) Shutdown(ctx context.Context) error { return s.http.Shutdown(ctx) }

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status, w.wrote = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.status, w.wrote = http.StatusOK, true
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach Flusher/Hijacker (WebSockets later).
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "unknown"
	}
	return hex.EncodeToString(b[:])
}

func (s *Server) handle(rw http.ResponseWriter, r *http.Request) {
	id := newRequestID()
	h := rw.Header()
	h.Set("X-Request-Id", id)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")

	w := &statusWriter{ResponseWriter: rw, status: http.StatusOK}
	start := time.Now()
	appName := ""
	origPath := r.URL.Path
	defer func() {
		if rec := recover(); rec != nil {
			if rec == http.ErrAbortHandler {
				panic(rec)
			}
			s.log.Error("panic serving request", "request_id", id, "panic", rec)
			if !w.wrote {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("Internal Server Error\nRequest ID: " + id + "\n"))
			}
		}
		s.log.Info("request",
			"request_id", id, "app", appName, "method", r.Method, "path", origPath,
			"status", w.status, "duration", time.Since(start).String())
	}()

	st, path, ok := s.find(r)
	if !ok {
		// No host or prefix matches. Say nothing about which hosts exist.
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}
	appName = st.name

	// Browser-driven cross-origin writes are refused before any application
	// code runs: unsafe methods whose Sec-Fetch-Site says cross-site or same-site,
	// or, without that header, whose Origin does not match the Host. Requests
	// with neither header (curl, servers) pass, as they are not driven by a
	// browser. Calls between applications (apps.call) do not come through here.
	if err := s.cop.Check(r); err != nil {
		s.log.Warn("cross-origin request refused", "request_id", id, "app", appName,
			"method", r.Method, "path", origPath, "reason", err.Error())
		http.Error(w, "Forbidden: cross-origin request", http.StatusForbidden)
		return
	}

	if path != r.URL.Path {
		// The application sees its own paths, without the mount prefix.
		r = r.Clone(r.Context())
		r.URL.Path = path
		r.URL.RawPath = ""
	}

	if strings.HasPrefix(r.URL.Path, staticPrefix) {
		st.static.ServeHTTP(w, r)
		return
	}
	st.app.ServeHTTP(w, r)
}
