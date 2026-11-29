# Edge security headers and CORS

What a browser is told about the web app and the gateway before any page logic
runs. Reads only.

## Seed

- None.

### 1. The web app sends browser hardening headers (`/`, `/login`, `/account`)

**Expected results:**
- `x-content-type-options: nosniff`.
- The app cannot be framed by another site: `x-frame-options` `DENY` or
  `SAMEORIGIN`, or a CSP `frame-ancestors 'none'|'self'`.
- The CSP sets `object-src 'none'` and `base-uri 'self'|'none'`.
- A `referrer-policy` is set.
- A CSP without `script-src` is recorded as a hardening note, not failed.

### 2. The gateway sends API hardening headers

**Expected results:**
- `/healthz` answers with `x-content-type-options: nosniff` and
  `x-frame-options: DENY`.

### 3. CORS: the web app is a credentialed origin; a foreign origin never is

**Steps:**
1. Preflight `/v1/me/identity` from the web app's origin.
2. Preflight `/v1/me/identity`, `/v1/chat/completions` and
   `/v1/admin/active-org/members` from a foreign origin.

**Expected results:**
- The web app's origin is echoed with `access-control-allow-credentials: true`.
- A foreign origin is never echoed back, and is never granted credentials. (A
  bearer API answering `*` without credentials is fine: the browser then sends
  no cookies.)

### 4. An anonymous foreign-origin read of a private route is refused

**Expected results:**
- `GET /v1/me/identity` with a foreign `Origin` and no credential is 401.
