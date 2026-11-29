# API key lifecycle

An inference key is the credential every Tokamak customer actually uses. The
flow mints one, proves the gateway honours it as the caller who minted it,
revokes it, and proves the gateway then refuses it. Everything is HTTP against
the gateway the SPA uses; the auth service's routes are proxied under `/auth`.

## Seed

- An owner session. The flow works for a JWT session and for an API-key
  session alike (a key may mint keys).

### 1. Mint a key

**Steps:**
1. `POST /auth/api-keys` with `{"name": "qa-key-<run>"}`.

**Expected results:**
- 201. The body carries `id`, `status: active`, and `key` beginning `sk_live_`.
- The key belongs to the organization the flows act in (`organization_id`).

### 2. The key is listed

**Steps:**
1. `GET /auth/api-keys`.

**Expected results:**
- 200; an item with the new `id` and name is present, without the secret.

### 3. The key authenticates as its owner

**Steps:**
1. `GET /v1/me/identity` with `Authorization: Bearer <key>`.
2. `GET /v1/models` with the same bearer.
3. `GET /v1/models` with `x-api-key: <key>` instead.

**Expected results:**
- Identity is 200, `auth_method` is `api_key`, `api_key_id` is the new id and
  the email is the owner's.
- Both model listings are 200 with `object: list`.

### 4. Revoke the key

**Steps:**
1. `DELETE /auth/api-keys/{id}`.
2. `GET /auth/api-keys/{id}`.

**Expected results:**
- 204, then 200 with `status: revoked` and a `revoked_at` timestamp.

### 5. A revoked key is refused

**Steps:**
1. `GET /v1/models` with `Authorization: Bearer <key>`.

**Expected results:**
- 401.

## Residue

The revoked key stays in the organization's key list as a `revoked` row, named
`qa-key-<run>`. The auth service never purges keys; that is the one thing
this flow leaves behind, and it is revoked on failure too.
