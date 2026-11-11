// Package hub routes cross-application calls (apps.call). It owns the one
// policy decision: a call is made only if the global permissions file grants
// it. Everything else is default-deny.
package hub

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"git.initstack.org/initstack/Hoosier/internal/appmgr"
	"git.initstack.org/initstack/Hoosier/internal/config"
	"git.initstack.org/initstack/Hoosier/internal/luaapi"
)

// Hub knows every loaded application and the permissions between them.
type Hub struct {
	perms *config.Permissions // nil grants nothing
	log   *slog.Logger

	mu   sync.RWMutex
	apps map[string]*appmgr.App
}

// New creates a hub. A nil perms grants nothing.
func New(perms *config.Permissions, log *slog.Logger) *Hub {
	if log == nil {
		log = slog.Default()
	}
	return &Hub{perms: perms, log: log, apps: map[string]*appmgr.App{}}
}

// Register makes an application callable (subject to permissions).
func (h *Hub) Register(a *appmgr.App) error {
	name := a.Name()
	if name == "" {
		return errors.New("hub: application has no name")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, dup := h.apps[name]; dup {
		return fmt.Errorf("hub: application %q registered twice", name)
	}
	h.apps[name] = a
	return nil
}

type boundCaller struct {
	h    *Hub
	from string
}

func (c boundCaller) CallApp(ctx context.Context, to string, req luaapi.CallRequest) (*luaapi.Response, error) {
	return c.h.Call(ctx, c.from, to, req)
}

// CallerFor returns the caller to give application from. The application can
// only ever call as itself.
func (h *Hub) CallerFor(from string) luaapi.AppCaller {
	return boundCaller{h: h, from: from}
}

// Call makes one call from application from to application to. Refusals
// return luaapi.ErrNotPermitted without saying whether the target exists.
func (h *Hub) Call(ctx context.Context, from, to string, req luaapi.CallRequest) (*luaapi.Response, error) {
	depth := luaapi.CallDepth(ctx)
	if depth >= luaapi.MaxCallDepth {
		h.log.Warn("cross-application call refused: too deep", "from", from, "to", to, "depth", depth)
		return nil, luaapi.ErrCallDepth
	}
	if err := luaapi.ValidateCallPath(req.Path); err != nil {
		return nil, fmt.Errorf("invalid call: %w", err)
	}
	if !h.perms.Allowed(from, to, req.Method, req.Path) {
		h.log.Warn("cross-application call denied", "from", from, "to", to, "method", req.Method, "path", req.Path)
		return nil, luaapi.ErrNotPermitted
	}
	h.mu.RLock()
	target := h.apps[to]
	h.mu.RUnlock()
	if target == nil {
		h.log.Error("cross-application call: permitted target is not loaded", "from", from, "to", to)
		return nil, luaapi.ErrNotPermitted
	}
	ctx = luaapi.WithCall(ctx, from, depth+1)
	h.log.Debug("cross-application call", "from", from, "to", to, "method", req.Method, "path", req.Path, "depth", depth+1)
	resp, err := target.Call(ctx, req)
	if err != nil {
		h.log.Error("cross-application call failed", "from", from, "to", to, "method", req.Method, "path", req.Path, "error", err.Error())
		return nil, err
	}
	return resp, nil
}
