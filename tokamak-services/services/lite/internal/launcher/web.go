package launcher

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Site is one public origin: the customer app or the platform console.
// Each serves its own static build and forwards the API to the gateway, so
// both apps are same-origin with the API and need no CORS.
type Site struct {
	Root     string   // static build directory
	DocsRoot string   // static docs export, served under /docs (customer app only)
	SPAAuth  []string // /auth/* paths that are app routes, not API calls
	Headers  map[string]string
}

// apiPrefixes reach the gateway. Everything else is the app.
var apiPrefixes = []string{"/v1/", "/auth/", "/api/", "/.well-known/", "/swagger/"}

var hashedAsset = regexp.MustCompile(`^/assets/.*-[A-Za-z0-9_-]{8,}\.(js|css|png|jpg|jpeg|gif|ico|svg|woff|woff2|ttf|eot)$`)

// WebSite is the customer app: the same routes the web image's nginx serves.
func WebSite(root, docs string) Site {
	return Site{
		Root: root, DocsRoot: docs,
		SPAAuth: []string{"/auth/callback", "/auth/cli-callback", "/auth/verify-email", "/auth/reset-password", "/auth/email-login"},
		Headers: map[string]string{
			"X-Content-Type-Options":  "nosniff",
			"Referrer-Policy":         "no-referrer",
			"X-Frame-Options":         "SAMEORIGIN",
			"Content-Security-Policy": "object-src 'none'; base-uri 'self'",
		},
	}
}

// AdminSite is the platform console, with the console image's stricter policy.
func AdminSite(root string) Site {
	return Site{
		Root:    root,
		SPAAuth: []string{"/auth/callback"},
		Headers: map[string]string{
			"Content-Security-Policy":      "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; img-src 'self' data: blob:; font-src 'self' data: https://fonts.gstatic.com; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'; object-src 'none'",
			"X-Frame-Options":              "DENY",
			"X-Content-Type-Options":       "nosniff",
			"Referrer-Policy":              "no-referrer",
			"Cross-Origin-Opener-Policy":   "same-origin",
			"Cross-Origin-Resource-Policy": "same-origin",
			"Permissions-Policy":           "camera=(), microphone=(), geolocation=(), payment=(), usb=()",
			"X-Robots-Tag":                 "noindex, nofollow",
		},
	}
}

// NewGatewayProxy forwards to the gateway, streaming responses as they
// arrive (server-sent events must not be buffered).
//
// The gateway trusts forwarding headers from loopback, which is this proxy,
// so this proxy decides what they say. Every client-supplied X-Forwarded-*,
// Forwarded and X-Real-IP header is dropped, and X-Forwarded-For, -Host and
// -Proto are rebuilt from the connection itself, unless the direct peer is
// one of trusted (a TLS terminator the operator named in
// TOKAMAK_LITE_TRUSTED_PROXIES): then those three are kept from its request
// and the peer is appended to the -For chain.
func NewGatewayProxy(target string, trusted []netip.Prefix) http.Handler {
	u, err := url.Parse(target)
	if err != nil {
		panic(err)
	}
	return &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			// ReverseProxy removes only Forwarded and X-Forwarded-For,
			// -Host and -Proto; drop every other forwarding header a
			// client could have sent (X-Forwarded-Port, -Prefix, ...).
			for k := range pr.Out.Header {
				if strings.HasPrefix(k, "X-Forwarded-") || k == "Forwarded" || k == "X-Real-Ip" {
					delete(pr.Out.Header, k)
				}
			}
			pr.SetURL(u)
			// Keep the public Host so generated links name the public origin.
			pr.Out.Host = pr.In.Host
			if !peerTrusted(pr.In.RemoteAddr, trusted) {
				pr.SetXForwarded()
				return
			}
			in := pr.In.Header
			proto := in.Get("X-Forwarded-Proto")
			if proto == "" {
				proto = "http"
				if pr.In.TLS != nil {
					proto = "https"
				}
			}
			host := in.Get("X-Forwarded-Host")
			if host == "" {
				host = pr.In.Host
			}
			pr.Out.Header.Set("X-Forwarded-Proto", proto)
			pr.Out.Header.Set("X-Forwarded-Host", host)
			chain := strings.Join(in.Values("X-Forwarded-For"), ", ")
			if peer, _, err := net.SplitHostPort(pr.In.RemoteAddr); err == nil {
				if chain != "" {
					chain += ", "
				}
				chain += peer
			}
			if chain != "" {
				pr.Out.Header.Set("X-Forwarded-For", chain)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"Tokamak is starting or unavailable. Try again shortly."}`))
		},
	}
}

// peerTrusted reports whether the direct peer address is in trusted.
func peerTrusted(remoteAddr string, trusted []netip.Prefix) bool {
	if len(trusted) == 0 {
		return false
	}
	ap, err := netip.ParseAddrPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := ap.Addr().Unmap()
	for _, p := range trusted {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// Handler serves the site. api is the gateway proxy. The static and docs
// directories are opened once as os.Root, so every file is opened through a
// root that refuses paths, ".." and symlinks leading outside it, and the
// opened file itself is what gets served: nothing is checked by name and
// then reopened.
//
// The roots stay open for the process lifetime; the returned handler is
// also an io.Closer that releases them. A directory that cannot be opened
// is an error naming it, so startup fails rather than serving 404s.
func (s Site) Handler(api http.Handler) (http.Handler, error) {
	app, err := os.OpenRoot(s.Root)
	if err != nil {
		return nil, fmt.Errorf("open the app directory %s: %w", s.Root, err)
	}
	// The app's entry point must be there: without it every route would be
	// a 404 behind a healthy-looking listener.
	if f, _, ok := openFile(app, "/index.html"); ok {
		_ = f.Close()
	} else {
		_ = app.Close()
		return nil, fmt.Errorf("the app directory %s has no index.html", s.Root)
	}
	h := &siteHandler{Site: s, api: api, app: app}
	if s.DocsRoot != "" {
		if h.docs, err = os.OpenRoot(s.DocsRoot); err != nil {
			_ = app.Close()
			return nil, fmt.Errorf("open the docs directory %s: %w", s.DocsRoot, err)
		}
	}
	return h, nil
}

// Close releases the opened directories.
func (h *siteHandler) Close() error {
	for _, r := range []*os.Root{h.app, h.docs} {
		if r != nil {
			_ = r.Close()
		}
	}
	return nil
}

func (h *siteHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s, api := h.Site, h.api
	p := r.URL.Path
	switch {
	case p == "/health":
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("healthy\n"))
		return
	case p == "/healthz" || p == "/readyz":
		api.ServeHTTP(w, r)
		return
	case isAPI(p) && !s.isSPAAuth(p):
		api.ServeHTTP(w, r)
		return
	}
	// Everything below is static content (SPA auth routes, docs, assets
	// and the app index): reads only. http.ServeContent itself would
	// answer any method.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch {
	case s.isSPAAuth(p):
		h.serveIndex(w, r)
	case s.DocsRoot != "" && (p == "/docs" || strings.HasPrefix(p, "/docs/")):
		h.serveDocs(w, r)
	default:
		h.serveStatic(w, r)
	}
}

// siteHandler is a Site with its directories opened.
type siteHandler struct {
	Site
	api       http.Handler
	app, docs *os.Root // docs is nil for a site without docs
}

func isAPI(p string) bool {
	for _, prefix := range apiPrefixes {
		if strings.HasPrefix(p, prefix) || p+"/" == prefix {
			return true
		}
	}
	return false
}

func (s Site) isSPAAuth(p string) bool {
	trimmed := strings.TrimSuffix(p, "/")
	for _, route := range s.SPAAuth {
		if trimmed == route {
			return true
		}
	}
	return false
}

func (s Site) setHeaders(w http.ResponseWriter) {
	for k, v := range s.Headers {
		w.Header().Set(k, v)
	}
}

// openFile opens a URL path inside root. Anything that escapes the root
// (lexically or through a symlink) or is not a regular file is refused. The
// caller closes the file.
func openFile(root *os.Root, urlPath string) (*os.File, os.FileInfo, bool) {
	if root == nil {
		return nil, nil, false
	}
	name := strings.TrimPrefix(path.Clean("/"+urlPath), "/")
	if name == "" {
		return nil, nil, false
	}
	// openFlags includes O_NONBLOCK on Unix, so opening a FIFO or device
	// cannot block before the regular-file check below rejects it.
	f, err := root.OpenFile(filepath.FromSlash(name), openFlags, 0)
	if err != nil {
		return nil, nil, false
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, false
	}
	return f, info, true
}

// serveOpened serves an already opened file. http.ServeContent, unlike
// http.ServeFile, neither reopens by name nor redirects index.html.
func serveOpened(w http.ResponseWriter, r *http.Request, f *os.File, info os.FileInfo) {
	defer f.Close()
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

func (h *siteHandler) serveStatic(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p == "/index.html" {
		h.serveIndex(w, r)
		return
	}
	f, info, ok := openFile(h.app, p)
	if !ok {
		// Directories and unknown paths are app routes: no `$uri/` step, so
		// a directory never shadows the route of the same name.
		h.serveIndex(w, r)
		return
	}
	h.setHeaders(w)
	switch {
	case hashedAsset.MatchString(p):
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	default:
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	}
	serveOpened(w, r, f, info)
}

func (h *siteHandler) serveIndex(w http.ResponseWriter, r *http.Request) {
	f, info, ok := openFile(h.app, "/index.html")
	if !ok {
		http.Error(w, "app not built into this image", http.StatusNotFound)
		return
	}
	h.setHeaders(w)
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	serveOpened(w, r, f, info)
}

// serveDocs mirrors the docs static export rules: extensionless pages are
// .html files, and a missing page is a 404, never the app.
func (h *siteHandler) serveDocs(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch p {
	case "/docs":
		http.Redirect(w, r, "/docs/", http.StatusMovedPermanently)
		return
	case "/docs/":
		http.Redirect(w, r, "/docs/getting-started/introduction", http.StatusTemporaryRedirect)
		return
	}
	rel := strings.TrimPrefix(p, "/docs")
	for _, candidate := range []string{rel, rel + ".html", strings.TrimSuffix(rel, "/") + "/index.html"} {
		if f, info, ok := openFile(h.docs, candidate); ok {
			h.setHeaders(w)
			if strings.HasPrefix(p, "/docs/_next/static/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			serveOpened(w, r, f, info)
			return
		}
	}
	http.NotFound(w, r)
}

// privateStorageKeys are core's storage settings. The operator may point
// them anywhere (they are not launcher-owned), so the effective values are
// what CheckStaticRoots compares, not Lite's defaults.
var privateStorageKeys = []string{
	"TOKAMAK_CORE_CAPTURE_LOCAL_STORAGE_PATH",
	"TOKAMAK_CORE_MEDIA_LOCAL_STORAGE_PATH",
	"TOKAMAK_CORE_USAGE_JOURNAL_DIR",
}

// CheckStaticRoots refuses a served directory that is, contains or lies
// inside private storage: the data directory (secrets) and core's
// effective capture, media and usage-journal paths, after operator
// overrides in parent (the process environment). Paths are compared with
// symlinks resolved (for a path that does not exist yet, its nearest
// existing ancestor), and a relative core path is taken relative to core's
// working directory, BinDir. os.Root confines requests to a root; this keeps
// private data out of every root.
func CheckStaticRoots(cfg Config, parent []string) error {
	type place struct{ name, path string }
	private := []place{
		{"TOKAMAK_LITE_DATA_DIR", cfg.DataDir},
		{"the secrets directory", filepath.Dir(cfg.SecretsPath())},
	}
	coreEnv, _ := Environ(Core, cfg, Secrets{}, parent)
	for _, kv := range coreEnv {
		k, v, _ := strings.Cut(kv, "=")
		for _, key := range privateStorageKeys {
			if k == key && v != "" {
				if !filepath.IsAbs(v) {
					v = filepath.Join(cfg.BinDir, v)
				}
				private = append(private, place{key, v})
			}
		}
	}
	for i, p := range private {
		resolved, err := resolveExisting(p.path)
		if err != nil {
			return fmt.Errorf("%s: resolve %s: %w", p.name, p.path, err)
		}
		private[i].path = resolved
	}
	for _, r := range []place{
		{"TOKAMAK_LITE_WEB_ROOT", cfg.WebRoot},
		{"TOKAMAK_LITE_ADMIN_ROOT", cfg.AdminRoot},
		{"TOKAMAK_LITE_DOCS_ROOT", cfg.DocsRoot},
	} {
		resolved, err := filepath.EvalSymlinks(r.path)
		if err != nil {
			return fmt.Errorf("%s: resolve %s: %w", r.name, r.path, err)
		}
		for _, p := range private {
			if within(resolved, p.path) || within(p.path, resolved) {
				return fmt.Errorf("%s (%s) overlaps %s (%s): a served directory must not contain or sit inside Lite's private data", r.name, r.path, p.name, p.path)
			}
		}
	}
	return nil
}

// resolveExisting resolves symlinks in path; for a path that does not exist
// yet, it resolves the nearest existing ancestor and appends the rest.
func resolveExisting(path string) (string, error) {
	path = filepath.Clean(path)
	var rest []string
	for p := path; ; {
		resolved, err := filepath.EvalSymlinks(p)
		if err == nil {
			for i := len(rest) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, rest[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return path, nil
		}
		rest = append(rest, filepath.Base(p))
		p = parent
	}
}

// within reports whether path is dir or lies below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// ShutdownServers drains every server at once under ctx and returns when all
// have finished (or ctx expired). Concurrent, so one listener's long drain
// (an inference stream) never leaves another accepting new connections.
func ShutdownServers(ctx context.Context, servers []*http.Server) {
	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Add(1)
		go func(srv *http.Server) {
			defer wg.Done()
			_ = srv.Shutdown(ctx)
		}(srv)
	}
	wg.Wait()
}

// NewServer wraps a handler with the timeouts a public listener needs.
// There is no write timeout: inference streams for minutes.
func NewServer(port int, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              net.JoinHostPort("", strconv.Itoa(port)),
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}
