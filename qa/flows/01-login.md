# Login

Signing in to the Tokamak web app. The sign-in dialog draws the provider
buttons the gateway's `/v1/auth-config` lists in `login_methods` (Google only
when the field is absent), plus the Tokamak-served methods the auth service
reports at `/auth/signin-methods`. A platform admin changes both from the
console's Sign-in methods page. Google and Microsoft hand off to Keycloak and
come back signed in. The email and password form posts only to Tokamak's own
`/auth/password/*` routes, never to Keycloak from the browser. A preview-mode
stack bootstraps a sandbox session by itself.

## Seed

- The deployment answers at the web origin and the gateway serves
  `/v1/auth-config`.
- Either auth runs in preview mode (a local compose stack), or an owner
  credential exists: `E2E_API_KEY`, or `E2E_USER_EMAIL` / `E2E_USER_PASSWORD`
  where the identity provider is reachable.

### 1. An unauthenticated visitor is sent to the sign-in page (SSO deployments)

**Steps:**
1. Open `/admin/organization/settings` in a fresh browser. (The old
   `/admin/organization/overview` bookmark forwards to Home, which is public:
   a visitor gets the landing page there, not `/login`.)

**Expected results:**
- The URL is `/login`, carrying the requested path as `redirect`. A
  permission-guarded organization page sends a visitor to sign in, never to
  Home's "permission required" notice.
- A "Continue with Google" button is visible, plus one per other advertised
  provider, and the email and password fields when `password` is advertised.
- No organization content (the Organization nav group) is rendered.

### 2. The sign-in button hands off to the identity provider (SSO deployments)

**Steps:**
1. Open `/login`.
2. Click "Continue with Google".

**Expected results:**
- Before the click, the app shows no password field of its own unless the
  auth service advertises `password`.
- The browser leaves the app's origin for the `auth_url` the gateway named.
- The email and password fields, when shown, submit to the app's own API
  origin; no password is ever sent to the identity provider by the browser.

### 3. A preview stack signs the visitor in by itself (preview stacks only)

**Steps:**
1. Open `/account` in a fresh browser.

**Expected results:**
- The browser is not sent to `/login`; the session is bootstrapped through
  `/auth/preview-login` and the workspace shell renders with a Home link and account menu. The landing URL is recorded.
- No request to the gateway answered 5xx while the session was bootstrapped.

### 4. A signed-in owner lands on Home

**Steps:**
1. With the owner session, open `/`.

**Expected results:**
- The URL stays `/` and the heading is the Home greeting ("Good morning", "Good afternoon" or "Good evening").
- The current organization and role are explicit.

### 5. Signed in, the account surface renders

**Steps:**
1. With the owner session, open `/account`.

**Expected results:**
- The URL stays `/account` and the "Profile" heading renders.
- The breadcrumb reads "Account › Profile" (not the organization's name), and the account row at the foot of the rail is highlighted.
- No API call during the page answers 5xx.

### 6. The SSO form signs a real user in (where the identity provider is reachable)

**Steps:**
1. Open `/login`, click "Continue with Google", continue to Keycloak's own form.
2. Enter `E2E_USER_EMAIL` and `E2E_USER_PASSWORD`, submit.

**Expected results:**
- The browser returns to the app's origin, signed in, away from `/login`.

### 7. A wrong password is refused (where the identity provider is reachable)

**Steps:**
1. As in 6, but with a wrong password.

**Expected results:**
- Keycloak keeps the credential form and shows an error.
- The browser never returns to the app signed in.

### 8. Tokamak's email and password form signs a real user in (where `/auth/signin-methods` reports `password`)

**Steps:**
1. Open `/login`.
2. Enter `E2E_USER_EMAIL` and `E2E_USER_PASSWORD` in the dialog's own email and password fields, submit.

**Expected results:**
- The credentials are posted to `/auth/password/login` on the app's API origin, not to the identity provider.
- The browser stays on the app's origin and leaves `/login`, signed in.

### 9. A wrong password on Tokamak's form is refused (where `/auth/signin-methods` reports `password`)

**Steps:**
1. As in 8, but with a wrong password.

**Expected results:**
- The dialog stays open with "Incorrect email or password."
- `/auth/password/login` answers 401 with code `invalid_credentials`, not 5xx.
