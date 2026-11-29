// Package routing — HTTPDispatcher proxies gateway-unmatched requests
// to a downstream service (tokamak-core today).
// The wire-time half of the gateway/core split (see
// docs/architecture/microservices.md).
//
// One HTTPDispatcher instance corresponds to one downstream target. The
// gateway constructs one: a core dispatcher (audience=tokamak-core,
// purpose=core-access) used as the global NoRoute fallback.
//
// Compared to InProcessProxy, the HTTP path adds:
//
//  1. Authorization envelope: every outbound call carries
//     `Authorization: Bearer <gateway-jwt>` minted by
//     internal/gateway/delegation.Minter with the dispatcher's
//     configured purpose+audience. The downstream's verifier (core's
//     AcceptGatewayJWT) rejects any token that doesn't match the
//     audience it expects.
//  2. SSE flush: httputil.ReverseProxy buffers by default. FlushInterval
//     = -1 forwards each write immediately so streaming routes
//     (/v1/responses, /v1/chat/completions, /v1/messages/*,
//     /v1/pm/issues/:issueId/events, /v1/pm/notifications/stream) keep
//     their existing latency profile.
//  3. Trace propagation: the underlying http.Client uses
//     otelhttp.NewTransport so W3C traceparent flows across the hop
//     and Grafana shows a single trace spanning gateway and core.
//  4. Body re-readability for ScopeFromBody routes: the gateway
//     middleware that resolved the scope already consumed the body;
//     this dispatcher restores it on the proxied request via gin's
//     Body re-set so core can re-parse.
package routing

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/core/internal/gateway/delegation"
)

// HTTPDispatcher implements Dispatcher by proxying to a remote downstream
// service. Construct one with NewHTTPDispatcher per target. Inject into
// the HTTPServer fallback registration (core).
type HTTPDispatcher struct {
	client     *http.Client
	upstream   *url.URL
	minter     *delegation.Minter
	proxy      *httputil.ReverseProxy
	audience   string
	purpose    string
	targetName string // short label for logs/metrics ("core")
}

// HTTPDispatcherOptions are the wire-time inputs. CoreURL and Minter
// are required; Audience and Purpose default to the core values so
// existing call sites keep working unchanged.
type HTTPDispatcherOptions struct {
	// CoreURL is the upstream base URL (e.g. http://tokamak-core:8090).
	// Kept named CoreURL for back-compat with existing wire providers.
	CoreURL string
	// Minter is the gateway-shared delegation token minter. Must be
	// non-nil; the dispatcher cannot synthesize a key on demand because
	// production deployments need the matching public key to be served
	// via the gateway's JWKS endpoint.
	Minter *delegation.Minter
	// Audience is the `aud` claim baked into every minted token. Defaults
	// to contract.AudienceCore when empty.
	Audience string
	// Purpose is the `purpose` claim baked into every minted token.
	// Defaults to contract.PurposeCoreAccess when empty.
	Purpose string
	// TargetName is a short label used in log lines (e.g. "core").
	// Defaults to "core" when empty.
	TargetName string
}

// NewHTTPDispatcher constructs a wired dispatcher. Returns an error if
// CoreURL is missing/malformed or the minter is nil. The minter
// requirement keeps dev convenience (ephemeral keys at boot) confined
// to the existing delegation.ProvideKeyMaterial path.
func NewHTTPDispatcher(opts HTTPDispatcherOptions) (*HTTPDispatcher, error) {
	if opts.CoreURL == "" {
		return nil, errors.New("routing.NewHTTPDispatcher: CoreURL required")
	}
	u, err := url.Parse(opts.CoreURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("routing.NewHTTPDispatcher: invalid CoreURL %q", opts.CoreURL)
	}
	if opts.Minter == nil {
		return nil, errors.New("routing.NewHTTPDispatcher: Minter required")
	}

	audience := opts.Audience
	if audience == "" {
		audience = contract.AudienceCore
	}
	purpose := opts.Purpose
	if purpose == "" {
		purpose = contract.PurposeCoreAccess
	}
	target := opts.TargetName
	if target == "" {
		target = "core"
	}

	transport := otelhttp.NewTransport(&http.Transport{
		MaxIdleConns:        400,
		MaxIdleConnsPerHost: 200,
		IdleConnTimeout:     90 * time.Second,
		// ResponseHeaderTimeout deliberately covers connect+TLS+first
		// byte. Streaming bodies are governed by the kernel/TCP layer
		// once the proxy is flushing — see FlushInterval below.
		ResponseHeaderTimeout: 30 * time.Second,
	})
	client := &http.Client{Transport: transport}

	d := &HTTPDispatcher{
		client:     client,
		upstream:   u,
		minter:     opts.Minter,
		audience:   audience,
		purpose:    purpose,
		targetName: target,
	}
	d.proxy = &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,         // immediate per-write flush for SSE (plan §4.4)
		Director:      d.director, //nolint:staticcheck // SA1019: Rewrite changes the hop-by-hop/X-Forwarded handling of the frozen proxy path; migrate deliberately
		ErrorHandler:  d.errorHandler,
	}
	return d, nil
}

// Handler returns the gin.HandlerFunc that the gateway engine mounts as
// its NoRoute fallback. The Handler closes over the dispatcher so the
// proxy can be reused across requests (it is safe for concurrent use).
func (d *HTTPDispatcher) Handler() gin.HandlerFunc {
	return func(c *gin.Context) {
		d.proxy.ServeHTTP(c.Writer, c.Request)
	}
}

// director rewrites the outbound request: scheme + host swapped to the
// configured upstream URL, Cookie stripped (gateway is the only
// token-aware hop), and Authorization replaced with a freshly-minted
// JWT carrying the resolved AuthorizedRequest and the dispatcher's
// configured audience+purpose.
func (d *HTTPDispatcher) director(r *http.Request) {
	// Buffer the body once so the request can be re-read if a custom
	// transport (e.g. otelhttp) chooses to. For ScopeFromBody routes
	// the gateway middleware has already consumed the body once; gin
	// re-attaches a buffered copy before reaching this point. Re-read
	// here is cheap (in-memory) and gives Director a stable r.Body to
	// forward.
	if r.Body != nil && r.GetBody == nil {
		buf, err := io.ReadAll(r.Body)
		if err == nil {
			r.Body = io.NopCloser(bytes.NewReader(buf))
			snapshot := buf
			r.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(snapshot)), nil
			}
			r.ContentLength = int64(len(buf))
		}
	}

	r.URL.Scheme = d.upstream.Scheme
	r.URL.Host = d.upstream.Host
	r.Host = d.upstream.Host
	r.Header.Del("Cookie")
	r.Header.Del("Set-Cookie")

	token, err := d.mintAccessToken(r)
	if err != nil {
		// Director cannot return an error; surface it via a header that
		// the downstream verifier will reject, ensuring the request fails
		// 401 rather than reaching the upstream with no auth.
		log.Warn().Err(err).Str("target", d.targetName).Msg("[http_dispatcher] mint access token failed; forwarding without Authorization (will 401)")
		r.Header.Del("Authorization")
		return
	}
	r.Header.Set("Authorization", "Bearer "+token)
}

// mintAccessToken mints a 60s token for the request's AuthorizedRequest,
// using the dispatcher's configured audience+purpose. Unauthenticated
// public requests (no AR on the context) get a service-principal token
// so the downstream's middleware still accepts them; downstream handlers
// continue to enforce their own authz where the route requires it.
func (d *HTTPDispatcher) mintAccessToken(r *http.Request) (string, error) {
	ar, hasAR := authorizedRequestFromRequest(r)

	subject := ""
	pType := pkgdelegation.PrincipalService
	email := ""
	orgID := int64(0)
	teamID := int64(0)
	// Default placeholder when AR has no resolved permission: use the
	// dispatcher's purpose string. The downstream typically only checks
	// presence of the *expected* permission claim (gateway-side RBAC
	// already enforced scope), so this default is harmless ("core-access").
	permissions := []string{d.purpose}
	snapshot := int64(0)

	if hasAR {
		subject = strconv.FormatInt(ar.Principal.ID, 10)
		if ar.Principal.ID == 0 && ar.Principal.Subject != "" {
			subject = ar.Principal.Subject
		}
		pType = pkgdelegation.PrincipalType(ar.Principal.Type)
		if pType == "" {
			pType = pkgdelegation.PrincipalService
		}
		email = ar.Principal.Email
		orgID = ar.Principal.OrgID
		teamID = ar.Principal.TeamID
		if ar.Permission != "" {
			permissions = []string{ar.Permission}
		}
		snapshot = ar.SnapshotVersion
	}

	if subject == "" {
		subject = "anonymous"
	}

	requestID := r.Header.Get("X-Request-ID")
	if hasAR && ar.RequestID != "" {
		requestID = ar.RequestID
	}
	if requestID == "" {
		requestID = uuid.NewString()
	}

	return d.minter.Mint(delegation.MintRequest{
		Subject:        subject,
		Type:           pType,
		Email:          email,
		OrganizationID: orgID,
		// See forwarder.go: the credential's container must survive the
		// re-mint, or the team dimension is lost on every dispatched hop.
		PrincipalTeamID: teamID,
		Audience:        d.audience,
		Purpose:         d.purpose,
		Permissions:     permissions,
		Snapshot:        snapshot,
		RequestID:       requestID,
		ScopeKind:       string(ar.Scope.Kind),
		ScopeID:         ar.Scope.ID,
		TTL:             60 * time.Second,
	})
}

func (d *HTTPDispatcher) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	log.Error().
		Err(err).
		Str("method", r.Method).
		Str("path", r.URL.Path).
		Str("target", d.targetName).
		Str("upstream_url", d.upstream.String()).
		Msg("[http_dispatcher] proxy error")
	http.Error(w, "bad gateway", http.StatusBadGateway)
}

// authorizedRequestFromRequest reads the AR from the *http.Request
// context. Mirrors contract.AuthorizedRequestFromContext but lives in
// the routing package so the dispatcher does not need a *gin.Context —
// the reverse-proxy Director sits below gin and only sees raw
// *http.Request. Plan §4.3.
func authorizedRequestFromRequest(r *http.Request) (contract.AuthorizedRequest, bool) {
	if r == nil {
		return contract.AuthorizedRequest{}, false
	}
	return contract.AuthorizedRequestFromRequestContext(r.Context())
}

// EphemeralMinter is a dev convenience that mints a brand-new Ed25519
// keypair, wraps it in a Minter, and logs at WARN. Production must
// inject the gateway's shared Minter via wire.
//
// Useful for unit tests of NewHTTPDispatcher; production code never
// calls it.
func EphemeralMinter() (*delegation.Minter, ed25519.PublicKey, string, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, "", err
	}
	kid := "ephemeral-routing-" + uuid.NewString()
	m, err := delegation.NewMinter(kid, priv)
	if err != nil {
		return nil, nil, "", err
	}
	return m, pub, kid, nil
}

// CoreURLFromEnv reads TOKAMAK_CORE_URL with a sensible empty default.
// Centralized so cmd/gateway can use the same constant as the wire
// provider and tests.
func CoreURLFromEnv() string {
	return os.Getenv("TOKAMAK_CORE_URL")
}
