# ADR: GitHub economic evidence adapter

Status: proposed for review with the implementation PR. Disabled until configured.

Core owns a narrow economic-evidence adapter under `domain/outcome` and
`infra/githubsignals`. The depguard product-scope import fence remains unchanged. This adapter
reads PR, commit and check metadata and writes a neutral `Tokamak cost` check.
It cannot edit code, post comments, open PRs or launch agents.

An operator first approves an installation-to-organization binding through deployment
configuration; an authenticated organization administrator then records the mapping,
permitted reporter namespace and required check names. Both approvals are required.
This deliberately avoids treating an arbitrary installation ID as proof of ownership.
The integration is disabled when App credentials or approved bindings are absent.

The only public endpoint is the exact signed webhook POST. HMAC verification precedes
parsing and storage. Store delivery IDs and digests, minimal queue metadata, PR states
and run links; never persist code, diffs, PR bodies or commit messages. Resolve current
GitHub state when processing notifications to handle reordering. Installation tokens
are short-lived and memory-only. A durable retry queue drives evidence refresh and
idempotent check reconciliation. Uninstallation removes the binding and stops workers.

Acceptance requires merged, all configured checks green on the same head, and a
14-day observation interval without an observed revert. A signed default-branch
revert event changes acceptance to reverted. Missing evidence stays pending. This is
a delivery rubric, not a claim that merged code is valuable. No real 14-day pilot is
established by local fixtures.

The reporting API remains a separate trust boundary: inference keys report their own
work; they cannot verify it. GitHub may allocate only the explicitly permitted reporter's
runs in its mapped organization. Existing primary allocations cannot be stolen.

API references: [signature validation](https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries),
[installation tokens](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-an-installation-access-token-for-a-github-app),
[check runs](https://docs.github.com/en/rest/checks/runs).
