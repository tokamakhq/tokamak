# Personal and shared organization onboarding

Status: implemented, locally validated and live-verified on a developer cluster; PRs remain open. Delivered before the open-source cut. Original source baseline: e01ee28c. Deployment and acceptance evidence: verification record.

## Requested behavior

Every eligible human customer account has exactly one owned personal organization,
independent of shared memberships. Verified email-domain enrollment and accepted
invitations add shared memberships; they do not replace the personal account.
Platform-only operators and service accounts must not acquire tenant ownership
merely by authenticating. Restricted accounts must retain the access gate.

## Original source findings

- `tokamak-web/src/lib/post-login.ts` calls bootstrap for the login flows but
  discards the response body, including personal provisioning status.
- `tokamak-web/src/routes/__root.tsx` redirects an authenticated, access-approved
  user with a successfully loaded empty organization list to organization creation.
  It does not wait for personal provisioning to complete.
- `tokamak-services/services/core/internal/handlers/mebootstrap/handler.go` runs
  enrollment before personal provisioning and returns HTTP 200 even when personal
  provisioning is unavailable; the response then carries an unavailable state.
- `tokamak-services/services/core/internal/domain/orgprovisioning/bootstrap.go`
  skips provisioning when any membership exists; provisioning is feature-gated.
- `tokamak-services/services/auth/internal/application/org_provisioning_bootstrap.go`
  independently rejects an intent when any membership exists.
- `tokamak-services/services/core/internal/domain/organization/personal_org.go`
  additionally refuses minting when an ordinary organization membership exists.
  It already contains owner uniqueness and concurrent-intent recovery safeguards.
- `tokamak-services/services/core/internal/domain/organization/organization.go`
  auto-enrolls only into the default organization. Exact case-insensitive email
  domain matching exists; per-organization domain configuration and explicit
  existing-user backfill exist, but first-login enrollment does not scan all orgs.
- The web organization service has a partial bootstrap type (pending/active only),
  while the backend can also report failed/unavailable states.

These are source findings, not a new cluster verification. The earlier disposable
account's 403 access restriction is a separate issue; provisioning must not bypass it.

## Implementation sequence

1. Define customer eligibility and revise the zero-org-only provisioning contract
   across core bootstrap, auth intent admission, the mint guard and API-key callers.
   Resolve by owned personal organization, not any membership. Preserve one personal
   owner, idempotent intents, lifecycle outbox, billing subjects and archived-org
   recovery. Do not change an existing API key's bound organization or wallet.
2. Auto-enroll into all eligible, non-archived shared organizations whose configured
   domains match a verified email. Trace verified-email evidence for password,
   email-code and OIDC identities before allowing enrollment. Never trust an
   arbitrary email claim or frontend suffix test. Preserve existing roles; grant
   only the configured supported member baseline to new memberships. Exclude
   personal organizations. Reconcile mirror propagation before reporting readiness.
3. Return/consume a typed onboarding status: pending, ready, failed or unavailable,
   with authoritative memberships and active context. Add bounded polling/retry
   through the existing bootstrap contract or an explicitly registered status route.
   Empty/error/pending must remain distinct. Do not hide failures behind HTTP 200.
4. Replace automatic create-org onboarding with personal-account setup status.
   Keep create organization as an explicit optional action. Preserve invite
   destinations, safe return paths and platform-only operator navigation.
5. Show an accessible organization popup after successful onboarding: personal
   account plus all shared memberships, total count, role and current selection.
   For one organization show a concise personal-account welcome; for multiple,
   show a picker. Show once per login, not on every render. Default to the last
   valid server-confirmed active org, otherwise personal; never silently switch
   a returning user to a newly matched shared org. Switching uses the existing
   server-authorized endpoint and invalidates scoped state.
6. Reconcile existing eligible accounts via idempotent bootstrap; decide whether
   a separate resumable backfill is operationally needed. Inspect current migration
   numbers and open work before any schema change. Update the architecture and
   provisioning contract, rather than treating this as a frontend-only adjustment.

## Acceptance and rollout

- New verified customer without matches: one personal org, no mandatory create form.
- One domain match: personal plus one shared org; several matches: personal plus N.
- Existing invited/shared member: personal added once; roles and active org retained.
- Repeated/concurrent bootstrap and delayed outbox: no duplicates or premature redirect.
- Unverified email, partial suffix, unrelated subdomain, archived org: no enrollment.
- Restricted account, platform-only operator, service account: no authority escalation.
- Failed/disabled provisioning: explicit recoverable state, not an empty picker.
- Revoked membership and identity change: stale lists and scoped responses discarded.
- Password, email-code, OIDC, invite return, mobile and keyboard flows covered.
- Run targeted Go unit and disposable-DB lifecycle tests, web typecheck/unit tests,
  and mocked Playwright onboarding checks. Then use authorized developer-cluster fixtures for
  real password/email-code verification and screenshots. No other cluster writes.

## Mock

Local illustrative HTML and PNGs live under ignored
`todos/screenshots/organization-onboarding-mock/`. They contain synthetic data,
are not production UI, and are not evidence that provisioning is implemented.
