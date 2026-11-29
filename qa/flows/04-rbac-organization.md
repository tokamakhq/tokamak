# RBAC: organization routes

The gateway and core enforce typed route permissions. Members can read the
organization roster through org.members.view; writes and settings still require
org.admin. Billing administrators manage budgets and credit without roster rights.
Every caller can read their own identity and memberships; credentials remain required.

| caller | `/v1/me/identity` | `/v1/me/organizations` | `/v1/admin/active-org/settings` | `/v1/admin/active-org/members` | `/v1/admin/active-org/usage` |
| --- | --- | --- | --- | --- | --- |
| owner | 200 | 200 | 200 | 200 | 200 |
| member | 200 | 200 | 403 | 200 | 403 |
| nobody | 401 | 401 | 401 | 401 | 401 |

## Seed

- An owner session. A member session (`E2E_MEMBER_API_KEY`, or
  `E2E_MEMBER_EMAIL` / `E2E_MEMBER_PASSWORD`) in the same organization unlocks
  the member row; without one it is reported as skipped.

### 1. The owner reaches every org-scoped read

**Steps:**
1. As owner, `GET` each route in the table.

**Expected results:**
- Every route answers 200.
- `/v1/me/organizations` lists the organization the flows act in with role
  `owner` or `admin`, marked active.

### 2. A member reads the roster but is refused management

**Steps:**
1. As member, `GET` each route in the table.

**Expected results:**
- Identity and memberships answer 200, and the memberships include the same
  organization.
- Settings and organization usage answer 403; the roster answers 200 — the guard's answer, never
  404 (the routes exist) and never 5xx.

### 3. No credential, no data

**Steps:**
1. With no `Authorization` header, `GET` each route in the table.

**Expected results:**
- Every route answers 401.

### 4. The public surface stays public

**Steps:**
1. With no credential, `GET /healthz` and `GET /v1/auth-config`.

**Expected results:**
- Both answer 200.
