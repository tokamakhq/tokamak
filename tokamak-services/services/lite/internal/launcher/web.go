package launcher

import (
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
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
func NewGatewayProxy(target string) http.Handler {
	u, err := url.Parse(target)
	if err != nil {
		panic(err)
	}
	p := httputil.NewSingleHostReverseProxy(u)
	p.FlushInterval = -1
	base := p.Director
	p.Director = func(r *http.Request) {
		host := r.Host
		base(r)
		// Keep the public Host so generated links name the public origin.
		r.Host = host
		if r.Header.Get("X-Forwarded-Proto") == "" {
			proto := "http"
			if r.TLS != nil {
				proto = "https"
			}
			r.Header.Set("X-Forwarded-Proto", proto)
		}
		r.Header.Set("X-Forwarded-Host", host)
	}
	p.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":"Tokamak is starting or unavailable. Try again shortly."}`))
	}
	return p
}

// Handler serves the site. api is the gateway proxy.
func (s Site) Handler(api http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == "/health":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("healthy\n"))
			return
		case p == "/healthz" || p == "/readyz":
			api.ServeHTTP(w, r)
			return
		case s.isSPAAuth(p):
			s.serveIndex(w, r)
			return
		case isAPI(p):
			api.ServeHTTP(w, r)
			return
		case s.DocsRoot != "" && (p == "/docs" || strings.HasPrefix(p, "/docs/")):
			s.serveDocs(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.serveStatic(w, r)
	})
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

// file resolves a URL path inside root, refusing anything that escapes it.
func file(root, urlPath string) (string, bool) {
	clean := path.Clean("/" + urlPath)
	full := filepath.Join(root, filepath.FromSlash(clean))
	rel, err := filepath.Rel(root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		return "", false
	}
	return full, true
}

func (s Site) serveStatic(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	full, ok := file(s.Root, p)
	if !ok || p == "/index.html" {
		// Directories and unknown paths are app routes: no `$uri/` step, so
		// a directory never shadows the route of the same name.
		s.serveIndex(w, r)
		return
	}
	s.setHeaders(w)
	switch {
	case hashedAsset.MatchString(p):
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	default:
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	}
	http.ServeFile(w, r, full)
}

func (s Site) serveIndex(w http.ResponseWriter, r *http.Request) {
	full, ok := file(s.Root, "/index.html")
	if !ok {
		http.Error(w, "app not built into this image", http.StatusNotFound)
		return
	}
	s.setHeaders(w)
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	serveFileNoRedirect(w, r, full)
}

// serveDocs mirrors the docs static export rules: extensionless pages are
// .html files, and a missing page is a 404, never the app.
func (s Site) serveDocs(w http.ResponseWriter, r *http.Request) {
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
		if full, ok := file(s.DocsRoot, candidate); ok {
			s.setHeaders(w)
			if strings.HasPrefix(p, "/docs/_next/static/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			serveFileNoRedirect(w, r, full)
			return
		}
	}
	http.NotFound(w, r)
}

// serveFileNoRedirect serves a file without http.ServeFile's index.html
// redirect quirk.
func serveFileNoRedirect(w http.ResponseWriter, r *http.Request, full string) {
	f, err := os.Open(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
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
