package appmgr

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var errClosed = errors.New("application is closed")

// current returns the generation new requests start on.
func (a *App) current() *generation {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cur
}

// enter pins the current generation for the duration of one request.
func (a *App) enter() *generation {
	a.mu.Lock()
	defer a.mu.Unlock()
	g := a.cur
	g.refs++
	return g
}

// leave unpins g. The last request to leave a retired generation closes it.
func (a *App) leave(g *generation) {
	a.mu.Lock()
	g.refs--
	drained := g.retired.Load() && g.refs == 0
	a.mu.Unlock()
	if drained {
		g.close()
	}
}

// Reload loads the application again from disk and, if that succeeds, makes
// it the generation that serves new requests. Requests already running keep
// the generation they started on; its states are closed after the last one
// finishes.
//
// If the new version does not load (syntax error, error at load time, bad
// route pattern, timeout), nothing changes: the previous generation keeps
// serving and the error is returned and logged. Only the Lua code and the
// document root are reloaded; hoosier.toml is read at startup only.
func (a *App) Reload() error {
	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()

	a.mu.Lock()
	closed := a.closed
	oldID := a.cur.id
	a.mu.Unlock()
	if closed {
		return errClosed
	}

	g, err := a.newGeneration(a.nextID)
	if err != nil {
		a.log.Error("reload failed; still serving the previous version",
			"generation", oldID, "error", err.Error())
		return err
	}
	a.nextID++

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		g.close()
		return errClosed
	}
	old := a.cur
	a.cur = g
	old.retired.Store(true)
	drained := old.refs == 0
	a.mu.Unlock()
	if drained {
		old.close()
	}
	a.log.Info("application reloaded", "generation", g.id,
		"routes", g.routes, "middleware", g.middleware)
	return nil
}

// Watch polls the application's Lua files and calls Reload after they change.
// It returns when ctx is done. A change must be seen unchanged on two polls in
// a row before it triggers a reload, so an editor that writes a file in
// several steps does not cause a reload of half a file. A reload that fails is
// not retried until the files change again.
//
// Only .lua files are watched. Files in the document root are not: they are
// read on every request already. Hidden directories are skipped.
func (a *App) Watch(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Second
	}
	last := a.sourceSignature()
	pending := ""
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		sig := a.sourceSignature()
		if sig == last {
			pending = ""
			continue
		}
		if sig != pending {
			pending = sig // changed; wait for the next poll to see if it settles
			continue
		}
		pending = ""
		last = sig
		a.log.Info("source changed, reloading")
		_ = a.Reload() // logged by Reload
	}
}

// sourceSignature summarizes the name, size and modification time of every
// .lua file of the application outside the document root.
func (a *App) sourceSignature() string {
	skip := a.current().doc.root
	h := fnv.New64a()
	_ = filepath.WalkDir(a.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if path != a.root && (strings.HasPrefix(d.Name(), ".") || (skip != "" && path == skip)) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".lua") {
			return nil
		}
		info, err := os.Stat(path) // follows a symlinked file
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(a.root, path)
		fmt.Fprintf(h, "%s|%d|%d\n", rel, info.Size(), info.ModTime().UnixNano())
		return nil
	})
	return fmt.Sprintf("%x", h.Sum64())
}
