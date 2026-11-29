# Definition of done — Tokamak QA flows

The bar every flow in `qa/tests` clears before it is committed, and the bar a
replay holds it to.

- **Runs against a deployment, not a mock.** The web app, the gateway, core
  and auth are the real ones; nothing is stubbed. A flow that would only pass
  with a fixture in front of the API does not belong here.
- **Deterministic.** No model in the loop deciding a verdict, no time-of-day or
  ordering dependence, one worker. The inference flows call a model as the
  product under test, and assert only the contract around its answer (status,
  shape, token accounting, stream framing), never its wording. The same commit against the same deployment gives the
  same verdict.
- **Refuses to run blind.** A deployment the suite cannot authenticate to fails
  in the setup project with the credential to provision named — never as a
  login timeout in every flow.
- **Skipped is not passed.** A row of the RBAC matrix without a session for its
  role, or an SSO scenario on a deployment whose identity provider this machine
  cannot reach, is reported as skipped with the reason; it is never asserted
  vacuously.
- **A rendered page is not a pass.** Every browser flow records the gateway
  responses behind the page and fails on any 5xx, because the SPA falls back to
  a second endpoint quietly and the screen looks healthy while the API is not.
  The one exception is a 503 whose body names an optional capability the
  deployment or organization has not configured (`CONFIGURED_OFF` in
  `tests/fixtures.ts`, today only Insights summaries without a model). The
  page is built to show that state; the run records it as a "configured off"
  annotation instead of a failure. The same code with any other message fails.
- **Denied is the guard's answer, and it says which guard.** The admin prefix
  refuses a plain member with 403; a missing credential is 401 everywhere. A
  status is pinned exactly wherever the code pins it.
- **Leaves the deployment as it found it, or nearly — and says what "nearly"
  is.** The API-key flow mints one key named `qa-key-<run>` and revokes it
  in a `finally` block, even when the flow fails; what remains is the revoked
  row, which the auth service never purges. The Agents tests create disposable
  agents and delete them in `finally` blocks, revoking their keys. The RBAC
  matrix is reads only. The inference and catalog flows write nothing but
  spend: each request is capped at 16 output tokens on the cheap model the
  environment names, and at 64 once per advertised chat model (image generation is
  listed, never called).
- **Fails with the assertion, not a trace.** Every `expect` that can fail on a
  product defect carries the response body or the role and route, so the flow
  result names what broke.
- **Written in the planner format.** Each spec has a plan under `qa/flows` with
  the same numbered scenarios, so a reviewer can check the spec against what it
  claims to test.
