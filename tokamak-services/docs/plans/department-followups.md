# Department follow-ups: acceptance and unresolved decisions

Status: draft follow-up after the department hierarchy was delivered. This document
does not approve new authority, policy inheritance or department budget behavior.
Baseline: main `4fe1d0a4`, source reviewed 2026-10-05. No deployment observation.

## Current contract

- `team.Service.SubtreeIDs` resolves only within the authenticated organization.
  Analytics adds these IDs as a team predicate while retaining the organization
  predicate. Direct reads do not implicitly include descendants.
- Roll-up uses the current live tree, not historical membership. Moving a child
  changes the current subtree aggregate of old facts but does not rewrite their
  recorded `team_id`, organization, cost or payer. Archived teams are not live
  descendants; querying an archived team resolves only itself.
- Auth does not consult `ancestor_ids`. A parent-team role grants no child role.
- Usage-limit `AncestorChain` is kind-typed: team/user → organization → platform.
  Nested team ancestors do not become admission budgets. The organization pays.
- Model/provider policy evaluation uses its existing exact team → org containment,
  not ancestor-team inheritance. It filters `tokamak/auto` candidates only;
  direct inference does not enforce these policies.

## Decisions for owners, not implicit implementation

| Decision | Proposal for review | Acceptance still required |
|---|---|---|
| B7 department budgets | Track department accounting and clamping with Spend Accounts, not a second payer or a new RBAC scope | Product and billing owners must accept placement and name the accountable owner; no owner acceptance is recorded here |
| Parent/child model/provider policies | Preserve noninheritance until an explicit precedence design is approved | Product/security owners must choose inheritance, deny/allow conflict rules and direct-inference scope, with authorization tests before activation |

No issue is closed by these proposals. Do not represent a proposed parent deny
as an enforced control today.

## Local evidence and later deployment acceptance

`teamrepo/TestDepartmentSpendRollupPostgres` migrates an isolated PostgreSQL
schema, builds a department and two children plus an unrelated team, and checks
exact direct versus subtree cost, cross-org rejection, and a child move that
changes the roll-up without rewriting attribution through the real move service.
Synthetic usage enters through `CreateBatchWithRollups`; raw-fact, five-minute
and daily-aligned totals are checked. Foreign-org refusal uses a real second org
and asserts not-found, rather than accepting any error. No financial-table writes
are performed. Existing People tree tests exercise the UI
fold separately. These are not a recorded staging browser run.

When staging tests are authorized, use an isolated synthetic organization and
record the deployed tag/SHA, caller grants, selected UTC window, exact API totals
and People screenshots in `qa/reviews/`. Observe direct and include-descendants
views before and after a child move. Do not mutate a real department, wallet or
provider policy. Keep this item open until that record and owner decisions exist.
