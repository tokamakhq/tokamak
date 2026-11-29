# Every customer page renders

Flows 02 and 05 pin the pages a journey depends on, with their headings. This
flow is the net under them: every static route the web app ships, read from
`tokamak-web/src/routes` at collection time so a new page is swept without
editing the spec.

## Seed

- An owner session.

### 1. The route list was found

**Expected results:**
- More than ten routes; the list is recorded. Dynamic routes (`$id` segments)
  are left to the flows that create an object to point at; `/login`, `/auth/*`,
  `/invites/*` and `/cli/authorize` belong to the login flow.

### 2. Each route renders (one test per route)

**Steps:**
1. Open the route as the owner and let its data calls settle.

**Expected results:**
- The shell is served (< 400) and the page stays on the web app.
- The owner is not bounced to `/login`. The one exception is a route that only
  a person's account login may use (MCP consent and connections answer an
  API-key principal 401 `account login required`): under an API-key session it
  reports skipped, naming the refused calls — never passed.
- No "Something went wrong" router error screen, no uncaught exception in the
  page, and no 5xx behind it (the `CONFIGURED_OFF` 503s excepted, as in every
  browser flow). A redirect to another page is recorded, not failed.
- A page whose data is a management/billing concern cannot be exercised by an
  inference-key session: the gateway answers `403
  inference_key_on_management_route` and the page shows "could not load". That
  403 is correct for this credential, so the page is not failed — it still
  must render and degrade cleanly — but it is recorded as **not covered
  (needs a human session)**, so a green run is never read as "this console
  page works". A run with `E2E_STAG_SESSION_TOKEN` (a human session) covers
  these for real.
