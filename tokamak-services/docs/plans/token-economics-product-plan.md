# Token economics product plan: cost to serve, quality of work, and the path to a product

> **Status, source-reviewed 2026-10-05 at `4fe1d0a4`: partially delivered.**
> The cost evidence, workload runs/comparisons, and GitHub evidence and gated workload comparisons were delivered. See the current
> [implementation reference](../reference/token-economics.md); the larger product
> proposal below is historical, not a claim that every work package shipped.
> Deployment activation and real workload acceptance are separate. FOCUS remains
> deferred from verified product scope. Original proposal: `4999ee93`, reviewed
> against `b593c686`.
> Two author-provided research PDFs informed the original draft; they are not
> included in this repository and were not independently revalidated in this
> review. Their findings below are historical inputs requiring
> reproduction before implementation, not a substitute for current source evidence.

## 0. One-paragraph decision

Turn Tokamak from "a metered router with analytics" into **the place a team can
explain and control the cost of useful AI work**: who spent, on which workload,
through which attempts, with what result, under which policy. The wedge is that
Tokamak already sits in the money path (exact admission, settlement, ledger) and
can now be joined to a trustworthy *acceptance* signal. For coding teams that
signal lives in GitHub. So the product is: **cost per accepted unit of work**,
first for pull requests produced with AI, delivered as a GitHub App plus the
existing console, on top of the router customers already pay through.

Sequence: make the numbers true → connect a run to its money → connect a run to
GitHub evidence → prove one optimisation under quality gates → sell it.

## 1. What the two reports say, in ten lines

1. Tokamak's **strong base** is per-execution attribution, exact admission and ledger, and scoped analytics. Its weak side is everything that connects those facts to *successful* work.
2. `estimated_cost_usd` is **lifecycle-dependent**: settled rows carry the committed customer charge, bypassed rows carry an estimate, shadow rows are not billed. Summing them yields a mixture, not a margin.
3. The automatic provider selector compares the **minimum price line across unlike units**. A per-request fee is compared with a per-1K-token rate. The research fixture: provider A at 1/100 USD per M vs provider B at 2/3 gives 0.101 vs 0.005 USD for a 1K+1K request; the current rule picks A.
4. Cost to serve is a **catalog-derived estimate**, not a supplier invoice. Its "priced" flag is true when any rate exists, so an output-bearing request with only an input rate looks fully priced.
5. Workload class is a **caller label**, not a measured Big-T class. It must never grant permission, dodge a budget, or change billing, and cardinality is unbounded.
6. Outcomes let a **same-org reporter overwrite another reporter's record**, let overlapping outcomes each claim full execution cost (200 % attribution is arithmetically reachable), pool heterogeneous units, and freeze attribution at report time.
7. There is **no run identity**: nothing groups N executions into one task, and the CLI's local `run_id` never leaves the machine.
8. Proposed architecture: three independently auditable records (execution evidence, economic evidence, outcome evidence) joined by scoped IDs; workload → run → step → execution → provider child.
9. Optimise only after facts are credible: request-mix quote → explicit policy → offline eval → shadow → opt-in canary → rollout, always at a stated quality floor. RouteLLM is a candidate experiment, not evidence.
10. First pilot proposed: a grounded document-summary workflow with predeclared acceptance, non-inferiority tolerance, one-sided 95 % lower bound, and cost per accepted result including failed attempts.

### 1.1 What changed since the reports were written

The earlier workstreams are merged in source. Findings below retain
baseline `4999ee93`; they do not establish live behavior on any deployment.
Reproduce each finding against the current tree before opening implementation PRs.
Documentation that excludes FOCUS from verified product scope is an intentional
verification boundary, not evidence that the source route is missing.

## 2. Source findings at `4999ee93`

| # | Gap | Where | Why it matters |
|---|---|---|---|
| G1 | No cost provenance: two cost columns, no record of which pricing tier or lifecycle produced `estimated_cost_usd` | `token_usage` (000089); `settlement_adapters.go:119`, `creditgate/settle.go:403,420,265` | Margin and "spend" mix estimate, committed charge and not-billed |
| G2 | Provider ranking is min over unnormalised price lines; duplicated | `provider_handler.go:727-741`, `model_handler.go:131` | Wrong provider for a given request mix; no expected-cost model exists (`billingceiling` is a bound, by design) |
| G3 | Outcome upsert replaces ownership and attribution on `(org, kind, external_id)` | `outcomerepo/repository.go:48-55`; route is auth-only, org-static, no permission | Any inference key in the org can rewrite another reporter's outcome |
| G4 | Overlapping outcomes double count; attribution frozen at report time | `outcome/service.go:80-100`, `repository.go:119-158` | `attributed_share` > 1; late usage never reconciles |
| G5 | Window attribution keys on `api_key_id`, which is NULL on the gateway-fronted path | `usage-metering.md:355-357` | The documented CI reporter can silently attribute zero |
| G6 | `workload_class` has a 64-char CHECK and nothing else: no allow-list, no cap, no index | 000090; `usagemeta.go:95-108` | Unbounded GROUP BY cardinality in analytics and outcomes |
| G7 | No run identity server-side; CLI has `run_id`, commits, changed files, never sent | `orchestrator/types.rs:97`, `run_file.rs`, `git.rs` | Cannot answer "what did this task cost" |
| G8 | Outcomes never reviewed with the rest of metering | `usage-consistency-audit-2026-09-05.md:159` | Requires an attribution audit before treating customer figures as verified |
| G9 | FOCUS export reads rollups: no `provider_cost_usd`, no `workload_class` tag; all four cost columns equal | `focus-export.md:27-37` | Export cannot carry cost to serve |
| G10 | Source/deployment distinctions need revalidation per §1.1 | several | Avoid presenting source presence as deployed capability |

Migration numbers are not reserved by this plan. At `b593c686`, core reaches
`000094` and billing reaches `000021` (including the merged Airwallex changes).
Inspect the current tree and all open migration work when each PR starts; allocate
strictly above every applied or reserved number and never reuse retired gaps.

## 3. Product thesis and market position

### 3.1 Competitive hypotheses to validate

Compare Tokamak with gateway/observability products (LiteLLM, Portkey, Helicone,
OpenRouter, Langfuse), FinOps platforms (CloudZero, Finout, Vantage), and GitHub's
native developer analytics. Pricing, acquisition history and feature coverage
have not been independently verified here. Do not infer that competitors lack
settlement, outcome attribution or accepted-work metrics.

The proposed differentiation is joining scoped request costs to accepted GitHub
work across providers. Validate demand and competitive overlap with design
partners before treating that join as a unique market position.

### 3.2 Standards tailwind, used carefully

- The **Tokenomics Foundation** launched on 2026-08-04 to develop AI economics and ROI practices. This motivates collaboration, not a compliance claim. [Linux Foundation announcement](https://www.linuxfoundation.org/press/linux-foundation-launches-the-tokenomics-foundation-to-define-the-economics-and-roi-of-ai-value).
- **FOCUS 1.4** is the current specification; Tokamak's source export uses a 1.2 shape. Evaluate a 1.4 mapping separately and retain compatibility. A future 1.5 mapping depends on its final specification. [FOCUS specification](https://focus.finops.org/docs/specification/v1-4/).
- **OpenTelemetry GenAI** maintains its own evolving semantic-conventions repository. Pin an adapter revision instead of treating conventions as the database contract. [Official repository](https://github.com/open-telemetry/semantic-conventions-genai).
- **FinOps unit economics** extends token measures toward task/action and business-outcome costs. Publish explicit metric definitions and coverage. [FinOps Foundation guidance](https://www.finops.org/framework/capabilities/unit-economics/).

Position Tokamak as *an implementation the working groups can point at*, not as
"X % compliant". Consider Foundation membership once WP3 ships something citable.

### 3.3 Ideal customers (in order)

1. **Teams running coding agents through Tokamak** (Claude Code, Codex, the Tokamak CLI orchestrator). Pain: "we spend $X per month on agents and cannot say what it bought." Buyer: engineering manager + finance partner.
2. **Internal AI platform teams** routing several products through one gateway who must charge back and prove unit economics. Buyer: platform lead + FinOps practitioner.
3. **Resellers/agencies** using prepaid credit who need margin per customer. Buyer: owner. The administrative source surface provides estimates; it does not reconcile supplier invoices.

## 4. Engineering plan: work packages, PR boundaries, gates

Sizes: S localised, M crosses one workflow, L crosses services with fixtures.
Every PR: Go tests then lint sequentially, DB-backed suites, an independent
code review before opening, both gating bots approve.

### WP0 — Establish truth (S–M) — *first, unblocks everything*

- **Next core migration: `token_usage.cost_basis`** enum (`per_source_estimate | catalog_estimate | fallback_estimate | committed_charge | not_billed_shadow | not_billed_bypass`) plus `pricing_version text NULL`. Written by the same three writers as 000089/000090; restate the current `record_usage_batch` definition without dropping intervening writer changes. Rollups untouched (fact-table read, same precedent).
- **Analytics read model**: separate `usage_estimate`, `committed_charge`, `not_billed`, `provider_estimate` sums; Spend tile shows its basis; cost-to-serve margin only over rows where both bases are comparable and coverage is shown.
- **Provider cost completeness**: `ProviderCostUSD` returns `partial` when an observed dimension has no rate; NULL stays "unknown", explicit zero stays zero.
- **Workload class cardinality**: per-org cap on distinct values per day (e.g. 200) with an `other` bucket in breakdowns; index for the GROUP BY.
- **Docs**: revalidate the historical documentation gaps; add outcomes/value/cost-to-serve/FOCUS rows to `INDEX.md`.
- Gate: fixtures for settled, bypassed and shadow rows cannot produce an undifferentiated margin; two-org fixtures; every displayed amount has a defined basis.

### WP1 — Request-aware provider quote (M)

- New pure domain package `internal/domain/routingcost`: input = dialect, estimated input units, expected output per choice, non-token units, candidate rate snapshot; output = decimal amount, currency, rate version, `complete|partial|unknown`, missing dimensions, assumptions.
- Replace `calculateLowestPrice` and `lowestPricingAmount` with the quote; selection order: eligibility → capabilities/residency → quality/SLO policy → smallest **complete** quote on the same currency and basis → configured order with `cost_comparison_unavailable` recorded. Same-model only; no model substitution.
- Output expectation: versioned per-workload profile; until one exists, a configured value labelled *assumed*.
- Record a **routing decision record** on the execution: policy version, rate version, expected cost, chosen and rejected candidates, reason.
- Gate: the 1/100 vs 2/3 fixture; input-heavy, cache-heavy, per-request-only, missing-rate, tie stability, primary/fallback parity; settlement rounding unchanged.

### WP2 — Trustworthy outcomes (M) — *repairs what shipped*

- **Reporter namespaces**: server-registered, bound to a principal; identity key becomes `(org, reporter_ns, kind, external_id)`. Creator immutable; amendments are **revisions** with expected previous revision, payload hash, actor, reason, acceptance status, rubric version.
- **Permissions**: `outcomes.report` (own runs) and `outcomes.verify` (org-wide, integrations) across auth catalog, gateway policy, core route, UI. Key class alone grants nothing.
- **Exclusive attribution v1**: one execution → at most one primary run; one run → at most one primary outcome identity; DB-enforced. Supplementary links are non-additive. Window matching kept as exploratory and excluded from verified cost-per-success.
- **Cohorts**: completion cohort vs spend cohort; pending/partial/complete states; idempotent late reconciliation through a durable projection job (repo outbox pattern).
- **Fix G5**: populate `api_key_id` on the gateway path (analytics A5) before advertising window attribution.
- Gate: two reporters reusing an external ID cannot seize ownership; duplicates and revisions do not multiply cost; late usage reconciles; month boundaries correct; forged run/org refs denied.

### WP3 — Run identity (L)

- **Workload registry** (org-scoped): stable name, owner, purpose, acceptance definition, permitted reporter namespace, permitted model family, SLO.
- **Runs**: `POST /v1/workload-runs` (idempotent on `(org, ns, external_id)`), `POST …/{id}/end`, `GET …/{id}` returning executions, provider children, costs by basis, coverage, outcome state. Names are proposals.
- **Header `X-Tokamak-Run-Id`** (+ optional step) on all three dialects; metadata only, org authority stays with the signed principal. Add to gateway CORS allow-list and expose `X-Tokamak-Execution-Id` (currently missing).
- **CLI**: `tokamak orchestrate` begins a run, stamps the header on its inference calls, ends the run, and writes a `Tokamak-Run: <server run id>` git trailer on commits it makes. `tokamak outcome record` exists for manual reports.
- **Versioned usage envelope**: reported vs normalised vs rateable quantities; Claude input excludes cache tokens so its adapter adds them; reasoning is a subset of output. Pin an OTel GenAI adapter revision.
- Gate: one run explains all generations/children through retries and fallback with no double count; unknowns explicit; browser preflight and header exposure tested.

### WP4 — Tokamak for GitHub (L) — *the quality-of-work integration*

See §5 for design. Depends on WP2 (reporter namespaces) and benefits from WP3
(run trailers). Ship the outcome **GitHub Action** from WP2 onward so early
customers can report before the App exists.

### WP5 — Pilot, gates and the comparison screen (M)

Two pilots, different purposes:

- **Pilot A, product**: coding-agent PR workflow on the project's own repositories (dogfood). Acceptance = merged **and** CI green **and** not reverted within 14 days; rejected = closed unmerged; pending otherwise. Metric: cost per accepted PR including failed runs, retries and review rounds. Output proxy, stated as such.
- **Pilot B, routing**: the reports' grounded document-summary workflow with Promptfoo (harness caching off), 30–50 dev cases plus holdout, predeclared non-inferiority tolerance (2 pp illustrative), one-sided 95 % lower bound, p95 latency SLO, ≥10 % cost-per-accepted improvement illustrative. This is the evidence for enabling WP1's quote as *policy* rather than as *observation*.
- Comparison UI in `@tokamak/analytics`: workload, cohort, basis at top; accepted/failed/pending; cost per accepted; p50/p95; coverage; uncertainty; missing pricing beside the headline; run drill-down; promote button only when gates and permissions pass.

### WP6 — Operate and expand (L, later)

Supplier invoice reconciliation (adjustment path, never rewriting sealed rows),
fractional allocation with cross-row sum ≤ 1 under a locked parent, forecasting
with low/base/high scenarios and reported forecast error, FOCUS 1.4/1.5 fact-table
export, run budgets (reserve before dispatch, charge descendants once).

### PR sequence

| Order | PR | Migration | Size |
|---|---|---|---|
| 1 | `feat/cost-basis`: cost basis + read model + Spend basis + docs drift | next core migration | M |
| 2 | `feat/routing-quote`: routingcost + comparator replacement + decision record | none | M |
| 3 | `feat/outcomes-v2`: namespaces, revisions, permissions, exclusive attribution, projection job, `api_key_id` fix, GitHub Action file | next core migrations | M–L |
| 4 | `feat/workload-runs`: registry, runs, header, CORS, envelope | next core migration | L |
| 5 | `feat/cli-runs`: CLI begin/end run, header, trailer, `outcome record` | none | M |
| 6 | `feat/github-app`: installation mapping, webhooks, check run, mapping UI | next core migration | L |
| 7 | `feat/workload-compare`: pilot harness, comparison UI, promotion gate | none | M |

WP0/WP1 can run in parallel; 3 before 6; 4 before 5. Do not reserve numbers
until each PR starts; recheck open branches.

## 5. GitHub integration design ("quality of work")

### 5.1 Shape: a GitHub App, not a bot

Tokamak core has no PM/GitHub bot, and a depguard fence (`services/tools/depguard/main.go`) keeps it that way. This proposal requires a separate architecture decision before backend integration
or any depguard change. Preserve the product-scope fence and do not add a
PM/agent product. The intended integration is narrow: it
**reads delivery evidence and writes one check**. It never edits code, comments
in threads, or triggers agents.

| Item | Choice |
|---|---|
| Installation | GitHub App installed on a GitHub org/repos; an org admin in Tokamak maps the installation to one Tokamak organization (approval recorded). One installation → one org; many repos. |
| Permissions | Pull requests: read. Checks: write. Contents: read (metadata only; no file bodies stored). Metadata: read. Commit statuses: read. Actions: read (for `workflow_run`). |
| Webhooks | `pull_request` (opened, ready_for_review, closed with `merged`), `pull_request_review` (submitted: approved / changes_requested), `check_suite` and `workflow_run` (completed), `push` on default branch (revert detection via `Revert "…"` / `This reverts commit` trailer). Signature verified with the App webhook secret; replay-safe on `delivery_id`. |
| Route | Proposed signed webhook and outcome-evidence adapter; deployment placement and typed route policy require the architecture decision above. Do not weaken depguard as part of this documentation PR. |
| Reporter | The installation is a **trusted integration reporter namespace** with `outcomes.verify` for its mapped org. Humans' inference keys never gain that. |
| Storage | `github_installations`, `github_repositories`, `github_pr_evidence` (PR number, head SHA, state, merged_at, review rounds, changes_requested count, CI conclusion, reverted_at, linked run IDs). No diff content. |

### 5.2 Linking a PR to spend (three mechanisms, all optional, all metadata)

1. **Git trailer** `Tokamak-Run: <run id>` on commits (WP3 CLI writes it; humans can add it). The App reads commit trailers on the PR.
2. **PR body marker** `<!-- tokamak-run: <run id> -->` for agents that open PRs without our CLI.
3. **CI reporter** (GitHub Action, shipped in WP2): `tokamak-ai/report-outcome@v1` posts execution IDs or run IDs captured during the job. Requires `api_key_id` populated on the gateway path (G5).

If none is present the PR becomes an outcome with **no attribution**, counted in
coverage as unmatched. Never time-window-match a PR to spend for a verified
metric.

### 5.3 What "quality of work" means here

Per workload the owner picks an acceptance definition from a fixed menu:

| Signal | Source | Role |
|---|---|---|
| Merged | `pull_request.closed` with `merged=true` | Required for accepted |
| CI green on head SHA | `check_suite` / `workflow_run` completed | Required for accepted |
| Not reverted in N days (default 14) | `push` revert detection | Turns accepted into `reverted` revision |
| Review rounds, changes-requested count, time to first review, time to merge | `pull_request_review`, timestamps | Rework cost indicators, shown beside cost, never summed into "value" |
| Closed unmerged | `pull_request.closed` merged=false | Rejected |
| Human review minutes (optional) | reviewer-entered or estimated from review events, labelled | Included cost when the owner opts in |

Cost per accepted PR = all included run costs in the cohort (accepted, rejected,
pending, failed attempts, retries) ÷ accepted PRs of that workload. Undefined
when zero accepted, never zero. Show inference-only and included-review versions
separately.

### 5.4 What the developer sees

A **Check Run** named `Tokamak cost` on every PR that carries a run link:
summary = estimated cost basis, number of executions and provider attempts,
model mix, retries, link to the run page. Neutral conclusion; it never blocks
merge. Optional org policy: fail the check when a run exceeded its declared
budget. This is the distribution surface: the number appears where the work is
reviewed, not in a dashboard nobody opens.

### 5.5 Security and privacy rules

Verify signatures; store no code, diffs or comment bodies; installation tokens
are short-lived and never persisted; mapping requires Tokamak org admin;
uninstall webhook deletes the mapping and stops ingestion; PR evidence is
org-scoped data under the existing tenant wall. Reuse or delete the dead
`github_not_connected` client handler in both web apps.

## 6. How things get submitted

### 6.1 Outcome evidence, by customers

| Path | Who | Ships in |
|---|---|---|
| `POST /v1/outcomes` with revisions and reporter namespace | any integration | WP2 |
| GitHub Action `report-outcome` (real workflow in this repo, used by our own CI) | CI pipelines | WP2 |
| GitHub App (automatic PR evidence) | coding teams | WP4 |
| `tokamak outcome record` and automatic run reporting from `tokamak orchestrate` | CLI users | WP3/5 |

### 6.2 The App, to GitHub Marketplace

Marketplace packaging and billing remain an owner decision. GitHub requires a
public, supported listing and publisher verification for paid plans. If an app
has a paid version outside Marketplace, a free listing that qualifies for paid
apps must offer at least one paid Marketplace plan. A free listing is therefore
not a blanket way to avoid Marketplace billing or revenue share. Evaluate the
app's eligibility and payment integration before launch; separately evaluate an
Action listing. [GitHub's listing requirements](https://docs.github.com/en/apps/github-marketplace/creating-apps-for-github-marketplace/requirements-for-listing-an-app).

### 6.3 Code, to this repo

The seven PRs in §4, each with the verification block pasted in the body,
30–60 min run budgeted for. Migrations follow the backend guide (populated-DB
drill, up/down/up, writer replacement tests).

## 7. Cost-to-serve model and metric contracts

Every metric carries scope, cohort, source, completeness and definition version.

| Metric | Definition | Guardrail |
|---|---|---|
| Estimated supplier cost | Σ rateable units × versioned catalog/contract rates | State missing units and rate source |
| Net customer charge | committed debits − refunds/credits in an accounting period | Deposits excluded |
| Contribution before overhead | comparable customer basis − supplier basis | Label estimated vs reconciled; list exclusions |
| Cost per accepted outcome | included cohort cost ÷ accepted outcomes of one kind | Show coverage; undefined at zero |
| Outcome success rate | accepted ÷ eligible completed runs | HTTP 200 is not acceptance |
| Attribution coverage | unique known spend with authorised allocation ÷ eligible spend, same cohort | Unknown cost reported separately |
| Calls and retries per run | descendants and provider attempts counted separately | A span is not a supplier call |
| Cache benefit | no-cache counterfactual − measured, incl. write cost | Label assumptions; read share ≠ hit rate |

Proposed boundary: Tokamak owns routing and admission evidence, observes provider
cache behavior, and imports supplier invoice evidence in WP6. Do not infer
supplier infrastructure costs from token counts alone.

## 8. Business plan

### 8.1 Offer

"Tokamak: route AI across providers, pay exactly, and see what each unit of
accepted work cost." Three surfaces: the router (existing), the console
(existing plus workload economics), Tokamak for GitHub (new).

### 8.2 Pricing (illustrative, to be validated with design partners)

Test a **platform tier** alongside prepaid model credit. Do not assume competitor
markup policies or promise pass-through pricing without a commercial decision.
All tiers below are proposals, including FOCUS availability:

| Tier | Includes | Illustrative price |
|---|---|---|
| Free | router, budgets, analytics, FOCUS export, 1 GitHub installation, 30-day retention | 0 |
| Team | workload registry, runs, outcomes v2, GitHub App on unlimited repos, 90-day retention | ~0.5–1 % of routed spend or a flat monthly floor, whichever is higher |
| Business | supplier reconciliation, forecast, SSO, 13-month retention, comparison/promotion gates, support SLA | negotiated; anchored on FinOps tools that charge on spend under management |

Validate willingness to pay with design partners and current primary pricing
pages. No external cost-per-PR range or market price benchmark is established
by this plan; measure our pilot cohorts before publishing such comparisons.

### 8.3 Go-to-market

1. **Dogfood** on the project's own repositories with the Tokamak CLI (Pilot A). Publish our own cost-per-accepted-PR monthly. This is the proof and the content.
2. **Five design partners** from existing prepaid-credit customers running coding agents; free Team tier for six months against feedback and a case study.
3. **GitHub Marketplace** listings (App + Action) as the discovery channel.
4. **Standards presence**: publish our metric definitions and FOCUS 1.4 mapping; engage the Tokenomics Foundation cost-to-serve and value working groups once WP3 is live.
5. Content: "what a merged PR really costs", "estimate vs charge vs supplier cost", Big-T observed vs declared.

### 8.4 KPIs

- North star: **share of routed spend covered by an accepted-outcome allocation** (attribution coverage).
- Cost per accepted PR, per workload, trend.
- Active GitHub installations; runs per week with links.
- Routing quote adoption: % of requests routed by complete quotes; observed vs expected cost error.
- Revenue: routed spend, platform-tier MRR, gross contribution per org (from cost to serve).

### 8.5 Risks and mitigations

| Risk | Mitigation |
|---|---|
| GitHub keeps adding native ROI views | Ours is provider-neutral and exact; ship the Check Run so we live inside the PR |
| Merged ≠ valuable; gaming via trivial PRs | Show rework signals beside cost; per-workload acceptance definitions; never a single "value" number |
| OTel GenAI and FOCUS 1.5 still moving | Versioned adapters; implement and verify the proposed 1.4 export before advertising it |
| Outcome data trust after G3/G4 | WP2 first; hold "Value" claims until its gates pass |
| Migration risk on partitioned `token_usage` | Fact-table-only columns, same precedent as 000089/000090; populated-DB drills |
| Privacy of GitHub data | No content storage; org-admin mapping; uninstall = delete |

## 9. Ninety-day sequence and decisions needed

| Weeks | Deliverable | Gate |
|---|---|---|
| 1–3 | WP0 cost basis + docs drift; WP1 quote (parallel) | mixed-mode fixtures; price-inversion fixture |
| 3–7 | WP2 outcomes v2 + Action | ownership/duplicate/late-usage tests |
| 6–10 | WP3 runs + CLI | one run traced through retries |
| 9–13 | WP4 GitHub App, Pilot A running on the project's own repositories | first monthly cost-per-accepted-PR report |
| 11–13 | WP5 comparison UI; Pilot B harness prepared | promotion gate demonstrable |

Decisions for the owner:

1. Pilot A acceptance default: merged + CI green + 14-day no-revert. Agree or change.
2. Same-model-only for the WP1 quote (reports' recommendation). Agree.
3. Marketplace eligibility, pricing and billing arrangement consistent with §6.2.
4. Whether to seek Tokenomics Foundation membership before or after WP3.

## 10. Sources

Repo: `tokenomics-alignment.md`, `usage-metering.md`, `workload-class.md`,
`focus-export.md`, `value-outcomes.md`, `usage-consistency-audit-2026-09-05.md`,
code paths cited inline (all at `4999ee93`).

Primary web sources checked on 2026-09-06 are linked beside the standards and
Marketplace claims above. Competitive positioning and pricing remain hypotheses;
the unavailable research PDFs and their original secondary-source summaries
are not independently verified evidence.
