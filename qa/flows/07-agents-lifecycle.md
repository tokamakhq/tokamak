# Flow 07 — Agents on service accounts

Spec: [`tests/agents-lifecycle.spec.ts`](../tests/agents-lifecycle.spec.ts). Feature reference:
[agents](../../tokamak-services/docs/reference/agents.md).

1. The owner creates an organization-owned agent with a one-day first key; the secret is returned once.
2. The key authenticates as the agent (`service_account_id`) and lists models.
3. The key is refused (`403 service_account_forbidden`) on `/auth/api-keys` and `/auth/service-accounts`.
4. The member persona lists the agent with `can_manage: false` and is refused on create and on the key list.
5. Disable refuses the key (`401`); enable restores it.
6. Delete revokes the key (`401`) and the agent reads as `404`.

The agent is deleted in a `finally` block, so a failed assertion leaves no usable key behind.
Mutating: run it only against the intended test environment.

The member-denial scenario is a separate test with its own disposable agent.
It reports skipped when no plain-member credential is configured; the owner's
full create/use/disable/delete lifecycle still runs. Supply `E2E_MEMBER_API_KEY`
or `E2E_MEMBER_SESSION_TOKEN` for a member whose credential resolves to the owner's organization to
exercise that scenario.
