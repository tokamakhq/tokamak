package routing

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// ServiceProxy forwards gateway traffic to a downstream service that
// still validates the caller's original Authorization header itself.
// It is used for the auth boundary; core uses
// HTTPDispatcher because it requires a gateway-minted delegation JWT.
type ServiceProxy struct {
	upstream       *url.URL
	proxy          *httputil.ReverseProxy
	stripPrefix    string
	upstreamPrefix string
	targetName     string
}

type ServiceProxyOptions struct {
	TargetURL      string
	TargetName     string
	StripPrefix    string
	UpstreamPrefix string
}

func NewServiceProxy(opts ServiceProxyOptions) (*ServiceProxy, error) {
	if strings.TrimSpace(opts.TargetURL) == "" {
		return nil, errors.New("routing.NewServiceProxy: TargetURL required")
	}
	u, err := url.Parse(opts.TargetURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("routing.NewServiceProxy: invalid TargetURL %q", opts.TargetURL)
	}
	target := strings.TrimSpace(opts.TargetName)
	if target == "" {
		target = u.Host
	}
	transport := otelhttp.NewTransport(&http.Transport{
		MaxIdleConns:          400,
		MaxIdleConnsPerHost:   200,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	})
	p := &ServiceProxy{
		upstream:       u,
		stripPrefix:    opts.StripPrefix,
		upstreamPrefix: opts.UpstreamPrefix,
		targetName:     target,
	}
	p.proxy = &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Director:      p.director, //nolint:staticcheck // SA1019: Rewrite changes the hop-by-hop/X-Forwarded handling of the frozen proxy path; migrate deliberately
		ErrorHandler:  p.errorHandler,
	}
	return p, nil
}

func (p *ServiceProxy) Handler() gin.HandlerFunc {
	return func(c *gin.Context) {
		p.proxy.ServeHTTP(c.Writer, c.Request)
	}
}

func (p *ServiceProxy) director(r *http.Request) {
	r.URL.Scheme = p.upstream.Scheme
	r.URL.Host = p.upstream.Host
	r.Host = p.upstream.Host
	r.URL.Path = rewritePath(r.URL.Path, p.stripPrefix, p.upstreamPrefix)
}

func (p *ServiceProxy) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	log.Error().
		Err(err).
		Str("method", r.Method).
		Str("path", r.URL.Path).
		Str("target", p.targetName).
		Str("upstream_url", p.upstream.String()).
		Msg("[service_proxy] proxy error")
	http.Error(w, "bad gateway", http.StatusBadGateway)
}

func rewritePath(in, stripPrefix, upstreamPrefix string) string {
	out := in
	if stripPrefix != "" && strings.HasPrefix(out, stripPrefix) {
		out = strings.TrimPrefix(out, stripPrefix)
	}
	if out == "" {
		out = "/"
	}
	if upstreamPrefix == "" {
		return out
	}
	return "/" + strings.TrimPrefix(path.Join(upstreamPrefix, out), "/")
}
