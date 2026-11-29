# Browser OAuth and local session security

The customer app and platform console use opaque, random OAuth state. The
PKCE verifier and intended redirect stay in tab-scoped session storage, never
in the authorization URL. A transaction expires after ten minutes and is
consumed once. Unsolicited, mismatched, malformed or replayed callbacks fail
closed without consuming a different pending flow. Storage loss requires
restarting sign-in. Flows started before this change must also restart.

Auth and core issue local access JWTs with `type=access`. Both auth's identity
resolver and core's HS256 validator require expiry and reject every other
explicit purpose, including through core's composite validator. Auth enforces its
configured issuer and audience; core enforces its configured issuer on the
legacy local-validation path. In the normal gateway-delegated deployment,
`AcceptGatewayJWT` verifies the gateway's EdDSA delegation first, so local HMAC
validation is not the ordinary ingress path. The HS256 hardening covers the
conditional legacy path when delegation verification is not configured and the
presented token has a compatible local signing key and issuer; it is not a claim
of a demonstrated production bypass.

Existing untyped access JWTs remain accepted only with the issuer's
`tokamak.token.lightweight=true` marker until their existing expiry. Untyped
third-party HMAC JWTs are no longer accepted. API keys and external RS256 OIDC
tokens retain their separate paths. Local refresh JWTs never authorize resource
requests, including after logout.

Refresh rotation locks the active account, atomically consumes one unrevoked,
unexpired refresh hash and inserts the replacement in the same PostgreSQL
transaction. Concurrent attempts have one winner. Failed insertion rolls back
consumption, and any rotation/storage/commit error returns no token pair.
Disabled or deleted accounts cannot rotate. Clients must serialize refreshes
for one session and retain the successful replacement; a consumed token cannot
be retried. Losing the successful response requires sign-in again.

## Refresh cookies and browser origins

Auth's self-issued sessions (preview, refresh and emailed-code verification) use
`refresh_token`, a host-only cookie with `Path=/`, `HttpOnly` and `SameSite=Lax`.
`TOKAMAK_AUTH_REFRESH_COOKIE_SECURE` defaults to `true` and controls `Secure` on
both issuance and deletion. It is deployment-owned, not selected by request
`Host`, TLS or forwarded headers. Cookie expiration is the refresh JWT's signed
expiration, also passed to persistence; the public `expires_at` remains the
access token expiration, and no refresh-expiration field is added to JSON.

`TOKAMAK_AUTH_BROWSER_ORIGINS` is a comma-separated allowlist of exact
`scheme://host[:port]` origins. Startup rejects paths (including a trailing `/`),
userinfo, wildcards, queries, fragments, invalid ports and nonlocal HTTP origins.
The dev/stag/prod settings profiles include their customer and admin HTTPS
origins. Explicit deployment values override profiles; review these values
alongside the release, especially deployments serving additional frontends.
An empty allowlist fails closed for requests supplying browser origins and for
cookie-selected refresh/logout. This is independent of global CORS and does not
change bearer/API-key inference authentication.

Refresh credential precedence remains cookie, then JSON `refresh_token`, then
Authorization. A present cookie, including an empty one, selects cookie policy:
refresh/logout requires exactly one valid allowlisted `Origin`. Missing, `null`,
malformed, duplicate and unapproved origins are refused before token validation,
rotation, revocation or cookie mutation. Adding body/header credentials cannot
bypass that check. Origin-less explicit body/header clients without a refresh
cookie remain supported. Preview and emailed-code start/verify validate any
supplied origin and require one when a refresh cookie is present; rejection
precedes identity/session creation or challenge redemption. Non-browser
session-setting clients without cookies may omit Origin.

Logout is POST-only on `/auth/logout` and `/api/auth/logout`. Other methods return
405 with `Allow: POST`, never fall through to CoreCompat and do not revoke or
delete cookies. Credential routes set `Cache-Control: no-store` and
`Pragma: no-cache` before validation, origin refusal, disabled-service and error
responses as well as success/logout. Core's OIDC token proxy does the same while
preserving the upstream status and response body. The public gateway applies both
headers before its own body-limit, admission, rate-limit, IP-access and transport
refusals for these routes, `/v1/auth/oidc/token` and Auth's MCP OAuth routes
(`/auth/mcp/`), each with or without the `/api` prefix, so responses that never
reach Auth or Core are not cacheable either.

### Local HTTP and rollout

Local Compose defaults remain secure. For an explicitly HTTP-only local browser
setup, set `TOKAMAK_AUTH_REFRESH_COOKIE_SECURE=false` **and** configure only local
HTTP origins (for example `http://localhost:3001,http://localhost:3003`). Insecure
policy requires a nonempty list limited to localhost/loopback; production refuses
the opt-out. Do not rely on browser-specific exceptions for Secure cookies on
localhost, or weaken the policy for a public HTTP deployment.

Gateway recognizes forwarded HTTPS for HSTS only from a configured trusted
immediate peer (`TOKAMAK_GATEWAY_TRUSTED_PROXIES`); native TLS remains
valid. Duplicate, list-shaped, malformed or untrusted forwarded schemes fail
closed. Configure the real ingress peer networks rather than caller-provided
forwarded client addresses. This does not change auth's cookie Secure policy.

This does not revoke already-issued access JWTs or introduce refresh-family
revocation. Access tokens keep their configured expiry; the remaining lifecycle,
logging and dependency work stays tracked in the open lifecycle work. No migration, global key rotation or production
session invalidation is performed.

Local regressions cover exact origins, credential-source precedence, denial
without session effects, POST-only logout, issuance/deletion attributes, aligned
JWT/persistence/cookie expiry, persistence failures, credential cache headers,
OIDC forwarding/errors and trusted-peer HSTS. Existing PostgreSQL rotation tests
cover races, rollback and disabled accounts when their isolated DB fixture is
configured. Source/local-test evidence is not deployment or live IdP verification.
