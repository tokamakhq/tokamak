# API smoke

The gateway's public contract, read once per run: it is up, says which build it
is, tells the SPA how to authenticate, and serves a model catalog to a signed-in
caller. Cheap, and the first thing to look at when every other flow is red.

## Seed

- An owner session.

### 1. The gateway is healthy

**Steps:**
1. `GET /healthz`.

**Expected results:**
- 200 with `status: ok` and `service: tokamak-gateway`.

### 2. The build is identifiable

**Steps:**
1. As owner, `GET /v1/version` (the route sits behind the internal-access
   gate; an anonymous caller is refused with 403).

**Expected results:**
- 200 with a non-empty `version` string.

### 3. The auth configuration is coherent

**Steps:**
1. `GET /v1/auth-config`.

**Expected results:**
- 200. `auth_mode` is `oauth` or `preview_local`.
- Under `oauth`, `auth_url`, `auth_realm`, `auth_client_id` and
  `oauth_redirect_uri` are all non-empty, and the redirect URI is on the web
  origin under test.

### 4. A signed-in caller sees the model catalog

**Steps:**
1. As owner, `GET /v1/models`.

**Expected results:**
- 200, `object: list`, `data` is an array whose entries carry an `id`. The
  count is recorded as an annotation, not asserted: a fresh stack may have
  none.
