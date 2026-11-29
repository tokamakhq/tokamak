# @tokamak/analytics

The usage-analytics kit both Tokamak frontends render: one `AnalyticsWorkspace`
that answers the same questions — how much, by whom, on what, how reliably —
at every scope level (an API key, the caller, a team, an organization, the
whole platform).

The kit is level-agnostic. An app describes a level as an `AnalyticsSource`
(where the analytics API is mounted, which filters and breakdown dimensions
that surface honours, whether it exposes the raw request listing) and hands
the workspace a source plus URL-backed view state. `createHttpAnalyticsSource`
builds one from a base path and the app's authenticated `fetchJson`.

- `tokamak-web` mounts the caller, team and organization levels
  (`/v1/usage/me/analytics`, `/v1/usage/teams/:teamId/analytics`,
  `/v1/admin/active-org/usage/analytics` or the member view).
- `tokamak-admin` mounts the platform level (`/v1/admin/analytics`), which is
  the only cross-organization surface — the Platform → Organization wall keeps
  it out of the customer app.

Styling uses design-system tokens only (`var(--chart-N)`, semantic Tailwind
colors); nothing here hardcodes a hex value, and charts run with entrance
animation off so the page paints its final state at once.

## Tool insights

The shared workspace's Tools tab calls the current surface's `/tools` endpoint.
It uses the same organization/team/member/key filters and cache namespace as the
other analytics views, clears prior data while filters change, and caps the range
at 92 days. Both customer and platform applications receive this through
`createHttpAnalyticsSource`; unsupported custom sources can omit `tools`.

Inference shares include unknown attribution. Active owners count credential
owners, not unique human operators; owner shares overlap across tools. Status and
token-usage coverage distinguish unknown from zero. Decimal money remains a
string on the wire, with exact values available on cost cells. Reported OTLP
activity is separate from billable inference and unavailable with provider filters.
The tab explains existing governance controls without granting authority to tool
labels. Historical rollup totals are not fetched or shown on this raw-inference view.
Nonzero costs below the display precision show `<$0.0001` rather than zero;
exact decimal values remain available on cost cells.
