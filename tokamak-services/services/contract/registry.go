package contract

import (
	"fmt"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

// Registrar is the only allowed entry point into gin's route registration
// surface (plan §7.4). Every production route registration must go through
// it so the manifest stays the single source of truth.
//
// Today Register is a thin wrapper around gin's Handle. Tomorrow, when the
// binary splits, the same call site continues to work — only the engine
// behind r.router changes. Authors do not need to know which side of the
// fence they're on; they only need to use the right Registrar (gateway or
// core) returned by their feature's wiring.
type Registrar struct {
	router  gin.IRoutes
	engine  *gin.Engine
	service Service

	// pathPrefix mirrors gin's internal BasePath so the manifest records
	// the full URL the gateway serves, even though Register receives a
	// path relative to the group.
	pathPrefix string

	mu  *sync.Mutex
	out *[]RoutePolicy
}

// basePath extracts the effective prefix from a gin.IRoutes value when
// possible (gin.Engine and *gin.RouterGroup both expose BasePath).
// Returns "" for unrecognized types.
func basePath(r gin.IRoutes) string {
	type basePather interface{ BasePath() string }
	if bp, ok := r.(basePather); ok {
		return bp.BasePath()
	}
	return ""
}

// NewRegistrar constructs a Registrar bound to a specific gin router and
// service ownership. The engine pointer is optional; pass it only on the
// root registrar where fallbacks/static helpers may legitimately be
// registered.
//
// Pass out=nil to write into the process-wide manifest collector
// (ProcessManifest). Pass an explicit slice when the caller (post-Phase 2
// dual-engine wiring, or a test) needs an isolated buffer.
func NewRegistrar(router gin.IRoutes, engine *gin.Engine, service Service, out *[]RoutePolicy) *Registrar {
	if router == nil {
		panic("contract.NewRegistrar: router is required")
	}
	return &Registrar{
		router:     router,
		engine:     engine,
		service:    service,
		pathPrefix: basePath(router),
		mu:         &sync.Mutex{},
		out:        out,
	}
}

// Group returns a child registrar bound to a sub-path group. The returned
// Registrar inherits the parent's policy collector so all entries land in
// one manifest.
func (r *Registrar) Group(relativePath string, mw ...gin.HandlerFunc) *Registrar {
	g, ok := r.router.(interface {
		Group(string, ...gin.HandlerFunc) *gin.RouterGroup
	})
	if !ok {
		panic("contract.Registrar.Group: underlying router does not support Group")
	}
	child := g.Group(relativePath, mw...)
	return &Registrar{
		router:     child,
		engine:     r.engine,
		service:    r.service,
		pathPrefix: child.BasePath(),
		mu:         r.mu,
		out:        r.out,
	}
}

// Use installs middleware on the underlying gin router. Provided so call
// sites do not have to reach for r.Underlying() for the common case.
func (r *Registrar) Use(mw ...gin.HandlerFunc) {
	r.router.Use(mw...)
}

// Underlying returns the wrapped gin.IRoutes. Use sparingly — every
// production-time route mount should go through Register.
func (r *Registrar) Underlying() gin.IRoutes { return r.router }

// Service returns the service ownership this registrar enforces.
func (r *Registrar) Service() Service { return r.service }

// Register registers a route through gin AND captures its policy in the
// manifest. The handler runs after the supplied middleware chain.
//
// Authors leave p.Method, p.Path, and p.Service zero in the literal; this
// method fills them in.
func (r *Registrar) Register(method, path string, p RoutePolicy, handler gin.HandlerFunc, mw ...gin.HandlerFunc) {
	if handler == nil {
		panic(fmt.Sprintf("contract.Registrar.Register: nil handler for %s %s", method, path))
	}
	if method = strings.ToUpper(strings.TrimSpace(method)); method == "" {
		panic("contract.Registrar.Register: method is required")
	}
	if path != "" && !strings.HasPrefix(path, "/") {
		panic(fmt.Sprintf("contract.Registrar.Register: path must start with '/', got %q", path))
	}

	p.Method = method
	p.Path = joinPath(r.pathPrefix, path)
	p.Service = r.service

	if r.out != nil {
		r.mu.Lock()
		*r.out = append(*r.out, p)
		r.mu.Unlock()
	} else {
		recordPolicy(p)
	}

	chain := append(append([]gin.HandlerFunc{}, mw...), handler)
	r.router.Handle(method, path, chain...)
}

// RegisterFallback installs a NoRoute handler on the root engine. Only
// callable on a registrar built with a non-nil engine.
func (r *Registrar) RegisterFallback(handler gin.HandlerFunc) {
	if r.engine == nil {
		panic("contract.Registrar.RegisterFallback: requires root engine registrar")
	}
	r.engine.NoRoute(handler)
}

// catchAllMethods are the HTTP methods registered by RegisterCatchAll.
// Matches gin.IRoutes.Any's coverage so a caller migrating from a raw
// gin Any() call keeps identical method semantics.
var catchAllMethods = []string{
	"GET", "POST", "PUT", "PATCH", "DELETE",
	"HEAD", "OPTIONS", "CONNECT", "TRACE",
}

// RegisterCatchAll mounts a single handler for every standard HTTP
// method on `path` (which typically ends in `/*proxy` or `/*any`) and
// records ONE manifest entry with Method="*". Used by gateway-side
// proxy mounts where the downstream service owns the actual route
// surface and we only need a single manifest row to mark the prefix
// as proxied.
func (r *Registrar) RegisterCatchAll(path string, p RoutePolicy, handler gin.HandlerFunc, mw ...gin.HandlerFunc) {
	if handler == nil {
		panic(fmt.Sprintf("contract.Registrar.RegisterCatchAll: nil handler for %s", path))
	}
	if path != "" && !strings.HasPrefix(path, "/") {
		panic(fmt.Sprintf("contract.Registrar.RegisterCatchAll: path must start with '/', got %q", path))
	}

	p.Method = "*"
	p.Path = joinPath(r.pathPrefix, path)
	p.Service = r.service

	if r.out != nil {
		r.mu.Lock()
		*r.out = append(*r.out, p)
		r.mu.Unlock()
	} else {
		recordPolicy(p)
	}

	chain := append(append([]gin.HandlerFunc{}, mw...), handler)
	for _, m := range catchAllMethods {
		r.router.Handle(m, path, chain...)
	}
}

// RegisterNoMethod installs a NoMethod handler on the root engine.
func (r *Registrar) RegisterNoMethod(handler gin.HandlerFunc) {
	if r.engine == nil {
		panic("contract.Registrar.RegisterNoMethod: requires root engine registrar")
	}
	r.engine.NoMethod(handler)
}

// Static-file mounts (gin.Static / StaticFile / StaticFS / StaticFileFS)
// are intentionally not exposed by Registrar. The cmd/routemanifest lint
// forbids them everywhere, which means a future contributor who needs a
// static asset is forced to reintroduce a wrapper here that records a
// RoutePolicy alongside the gin call. That keeps static mounts visible
// to the boot-time manifest invariant; an unannotated static helper
// would let a static path slip into a protected prefix unnoticed.

// joinPath combines a group prefix with a relative path, normalizing the
// boundary so the manifest matches what gin actually serves. Empty prefix
// returns the path unchanged. Empty rel resolves to the prefix (or "/" at
// the root) — gin's joinPaths behavior for the "register at group root"
// idiom.
func joinPath(prefix, rel string) string {
	if rel == "" {
		if prefix == "" {
			return "/"
		}
		return prefix
	}
	if prefix == "" || prefix == "/" {
		return rel
	}
	if strings.HasSuffix(prefix, "/") && strings.HasPrefix(rel, "/") {
		return prefix + rel[1:]
	}
	if !strings.HasSuffix(prefix, "/") && !strings.HasPrefix(rel, "/") {
		return prefix + "/" + rel
	}
	return prefix + rel
}
