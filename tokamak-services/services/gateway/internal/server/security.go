package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// clientIPResolver derives the real caller address from the connection
// address plus X-Forwarded-For, honouring only proxies the operator has
// declared trustworthy.
//
// Gin's default is to trust every proxy, which makes ClientIP() return a
// value the caller chose. That is harmless for a log line and not harmless
// for a rate-limit bucket: an attacker who picks a fresh X-Forwarded-For
// per request gets a fresh bucket per request. This resolver walks the
// forwarded chain from the right and stops at the first hop that is NOT in
// the trusted set — that hop is the furthest address the infrastructure
// actually vouches for.
//
// With no trusted proxies configured it ignores the header entirely and
// uses the peer address, which is the correct fail-closed default: an
// unconfigured deployment should under-trust, not over-trust.
type clientIPResolver struct {
	trusted []*net.IPNet
}

// newClientIPResolver parses a CIDR list, refusing anything it cannot
// understand.
//
// It returns an error rather than skipping bad entries, and that matters most
// for the access lists. A skipped entry is invisible, and when the ONLY entry
// in GATEWAY_IP_ALLOW is a typo the parsed list comes back empty — which
// ipAccessControl reads as "no restriction configured" and answers with a
// pass-through handler. A typo in a sole restriction would therefore disable
// the restriction, silently, in the direction that admits traffic. Failing
// boot surfaces it at deploy time instead.
func newClientIPResolver(cidrs []string, setting string) (*clientIPResolver, error) {
	r := &clientIPResolver{}
	for _, raw := range cidrs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if !strings.Contains(raw, "/") {
			// A bare address is a /32 or /128.
			if ip := net.ParseIP(raw); ip != nil {
				bits := 32
				if ip.To4() == nil {
					bits = 128
				}
				raw = raw + "/" + strconv.Itoa(bits)
			}
		}
		_, network, err := net.ParseCIDR(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %q is not a valid address or CIDR", setting, raw)
		}
		r.trusted = append(r.trusted, network)
	}
	return r, nil
}

// mustResolver is for the handful of call sites that genuinely cannot fail —
// tests, and an empty list.
func mustResolver(r *clientIPResolver, err error) *clientIPResolver {
	if err != nil {
		panic(err)
	}
	return r
}

func (r *clientIPResolver) trusts(ip net.IP) bool {
	for _, n := range r.trusted {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func (r *clientIPResolver) resolve(req *http.Request) string {
	peer := peerIP(req)
	if len(r.trusted) == 0 || peer == nil || !r.trusts(peer) {
		if peer == nil {
			return ""
		}
		return peer.String()
	}
	forwarded := req.Header.Values("X-Forwarded-For")
	if len(forwarded) == 0 {
		return peer.String()
	}
	var chain []string
	for _, v := range forwarded {
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				chain = append(chain, p)
			}
		}
	}
	for i := len(chain) - 1; i >= 0; i-- {
		ip := net.ParseIP(chain[i])
		if ip == nil {
			continue
		}
		if !r.trusts(ip) {
			return ip.String()
		}
	}
	// Every hop was trusted: the leftmost entry is the originating client.
	if len(chain) > 0 {
		if ip := net.ParseIP(chain[0]); ip != nil {
			return ip.String()
		}
	}
	return peer.String()
}

func peerIP(req *http.Request) net.IP {
	host, _, err := net.SplitHostPort(strings.TrimSpace(req.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(req.RemoteAddr)
	}
	return net.ParseIP(host)
}

// callerIPKey is the gin context key the resolver writes and the rate
// limiter reads, so the derivation happens exactly once per request.
const callerIPKey = "tokamak.caller_ip"

func resolveClientIP(resolver *clientIPResolver) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(callerIPKey, resolver.resolve(c.Request))
		c.Next()
	}
}

func callerIP(c *gin.Context) string {
	if v, ok := c.Get(callerIPKey); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return c.ClientIP()
}

// hashCredential reduces a secret to a short, non-reversible bucket key.
//
// Rate-limit keys are held in memory, appear in eviction scans and can end
// up in a heap dump; keying them on the raw API key would put live
// credentials there. The truncation to 128 bits is ample for bucket
// identity and keeps the map entries small.
func hashCredential(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:16])
}

// ipAccessControl refuses denied sources before anything else runs, so a
// blocked address costs no auth round-trip and no upstream hit.
//
// Allow is evaluated first and is exclusive when non-empty: an allow-list
// deployment refuses everything it does not name.
func ipAccessControl(allow, deny []string) (gin.HandlerFunc, error) {
	allowNets, err := newClientIPResolver(allow, "GATEWAY_IP_ALLOW")
	if err != nil {
		return nil, err
	}
	denyNets, err := newClientIPResolver(deny, "GATEWAY_IP_DENY")
	if err != nil {
		return nil, err
	}
	if len(allowNets.trusted) == 0 && len(denyNets.trusted) == 0 {
		return func(c *gin.Context) { c.Next() }, nil
	}
	return func(c *gin.Context) {
		// Neither the orchestrator's probe nor a peer's JWKS fetch may be
		// locked out. A deployment that allow-lists ingress or client CIDRs
		// has no reason to think about cluster-internal addresses, and every
		// caller of these two endpoints arrives from one:
		//
		//   health — the container's own `curl localhost/healthz` is refused
		//     403 before it reaches the health route, so a perfectly healthy
		//     gateway reports unhealthy forever and gets restarted, solely
		//     because its prober is not a customer.
		//   JWKS — core and billing fetch the delegation key set straight
		//     from this gateway (their compose and rendered manifests default
		//     TOKAMAK_DELEGATION_JWKS_URL to it) from pod addresses that no
		//     client allow-list names. A 403 there is not a degraded edge: it
		//     is core and billing unable to VERIFY any gateway-minted token,
		//     so the whole API fails closed on the first cold start or key
		//     rotation after the allow-list is turned on.
		//
		// The JWKS document is public key material by construction, so
		// serving it to an address the allow-list does not name discloses
		// nothing. This gate is also the outermost of the two — the rate
		// limiter still sees both endpoints.
		if isSelfServedInfra(c.Request.Method, c.Request.URL.Path) {
			c.Next()
			return
		}
		ip := net.ParseIP(callerIP(c))
		if ip == nil {
			c.Next()
			return
		}
		if len(allowNets.trusted) > 0 && !allowNets.trusts(ip) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden", "code": "ip_not_allowed"})
			return
		}
		if denyNets.trusts(ip) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden", "code": "ip_denied"})
			return
		}
		c.Next()
	}, nil
}

// securityHeaders sets the response headers a public API edge should own.
//
// HSTS is emitted only when a max-age is configured AND the request
// arrived over TLS — announcing HSTS on a plaintext hop is either ignored
// or, behind a terminating proxy, a promise the origin cannot keep.
func securityHeaders(cfg Config) gin.HandlerFunc {
	trusted := mustResolver(newClientIPResolver(cfg.TrustedProxies, "GATEWAY_TRUSTED_PROXIES"))
	hsts := ""
	if cfg.HSTSMaxAge > 0 {
		hsts = "max-age=" + strconv.Itoa(cfg.HSTSMaxAge) + "; includeSubDomains"
	}
	return func(c *gin.Context) {
		if cfg.DisableSecurityHeaders {
			c.Next()
			return
		}
		h := c.Writer.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		if hsts != "" && isTLSRequest(c.Request, trusted) {
			h.Set("Strict-Transport-Security", hsts)
		}
		c.Next()
	}
}

func isTLSRequest(r *http.Request, trusted *clientIPResolver) bool {
	if r.TLS != nil {
		return true
	}
	peer := peerIP(r)
	if trusted == nil || peer == nil || !trusted.trusts(peer) {
		return false
	}
	// Only the immediate configured proxy may assert a single scheme. Lists,
	// duplicate fields and malformed values fail closed, never choose a hop.
	values := r.Header.Values("X-Forwarded-Proto")
	return len(values) == 1 && values[0] == "https"
}
