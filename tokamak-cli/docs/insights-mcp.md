# Insights and usage MCP

MCP is on by default for a personal account. In a shared organization an
administrator must enable it in **Organization settings → Insights & usage MCP**
before members can connect; the switch defaults off there. Disabling revokes its connections; after re-enabling, run login
again to give fresh consent. This connector does not use your
inference API key or change any coding-client provider configuration.

## Connect

Clients with remote MCP and OAuth support (Claude Code, Claude Desktop, Cursor)
need no bridge: `claude mcp add --transport http tokamak https://gateway.example.test/v1/mcp`
opens the browser consent page (`/mcp/authorize`) on first use. The bridge below is
for stdio-only clients.

Open **Organization settings → MCP** (`/admin/organization/mcp`). Copy the
login command from that deployment; dev and staging use their own CLI names.
For a custom gateway:

```sh
tokamak mcp login --name org-42 --api-url https://gateway.example.test --organization-id 42 --email member@example.test
```

The browser shows your verified account, the fixed organization and requested
read-only categories. Approve only a connection you initiated. Add `--summaries`
to request optional generated-summary access; it remains unchecked until you
explicitly consent in the browser. `--no-browser` prints the link without opening
a browser. The loopback callback must reach the same machine running the CLI.

Configure a stdio-capable MCP client to execute:

```json
{
  "mcpServers": {
    "tokamak": {
      "command": "tokamak",
      "args": ["mcp", "serve", "--name", "org-42"]
    }
  }
}
```

This is the common `mcpServers` JSON shape, not a claim that every client uses
that format. Use an absolute executable path if the client's PATH cannot find
Tokamak. Preserve other servers/settings; do not replace the whole client file.
The bridge implements newline-delimited MCP stdio and Streamable HTTP protocol
versions `2025-11-25` / `2025-06-18`. It performs no automatic client installation.
Named commercial client versions have not been certified by this change.

Ask the client to call `tokamak_get_access` with your `user_email` first, then
ask for your usage or insights. Every tool requires that caller email. To query
a member, an authorized administrator keeps their own `user_email` and supplies
`scope: "member"` plus `member_email`. Never replace the caller with the target.

## Security and storage

- Email is an assertion, **not authentication**. OAuth PKCE grants are bound to
  one organization and one MCP resource. Normal API keys cannot access MCP.
- Tokens live in the OS credential store: macOS Keychain, Windows Credential
  Manager, or an unlocked Linux Secret Service over the session D-Bus. Headless
  Linux without Secret Service fails closed; there is no plaintext fallback.
- Connection names are isolated by CLI band, but not by gateway: use different
  names for different gateways/accounts. Logging in under an existing name
  replaces that local entry; it does not revoke the old server grant. A running
  bridge rejects changed account, email, grant or organization bindings until
  restarted.
- The CLI writes only a non-secret lock file under its configuration directory.
  Concurrent bridge processes serialize refresh rotation for the same name.
  Keep the normal shared configuration directory; separate HOME directories
  sharing the same OS keychain must not reuse a connection name.
- Access tokens last 15 minutes; the connection expires after at most 30 days.
  A failed refresh/storage operation may require a new login. A consumed token
  is never retried automatically; replay revokes its connection family.
- Diagnostics go to stderr; stdout is reserved for MCP messages. Requests are
  bounded to 64 KiB; the bridge permits 16 concurrent requests and 25-second HTTP
  operations. Cancellation notifications are forwarded with your identity.
- Revoke in **MCP connections**. `tokamak mcp forget --name org-42` deletes only
  local credentials. `tokamak auth logout` concerns inference credentials, not
  these independent read-only grants.

## Visibility and provenance

Owners/admins can read organization usage and insights. Billing administrators
can read organization usage but only their own insights. Members and team-only
administrators read themselves. Platform standing grants no tenant access.
Consent and organization feature flags can only narrow these permissions.

Usage comes from `token_usage` and its rollups; decimal costs are strings and are
not wallet debits. BYOK usage is not billed. Insights come from client sessions;
client-reported activity/cost is not billing evidence. Cached generated summaries
are sensitive, optional and may be pending/stale; reads never generate them.

Direct HTTP clients must implement the registered-client OAuth flow **and** send
`X-Tokamak-User-Email` on every authenticated message to `/v1/mcp`, including
initialize, discovery and notifications. Use the bridge if custom headers are
unsupported. The connection organization does not follow browser workspace
switches. Reconnect explicitly to change it.

See the [delivery plan](../../docs/plans/insights-usage-mcp.md) and
[operator reference](../../tokamak-services/docs/reference/insights-mcp.md).
