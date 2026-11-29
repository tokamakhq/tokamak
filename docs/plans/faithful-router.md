# Tokamak faithful-router plan

> **Status: delivered.** The three PRs landed on `main` on 2026-09-03 (`f9e0f8f2`, `a1eeb664`, `37c7fd06`); core migrations `000082`–`000085` dropped the schema. Kept as the design record; the forwarding contract it defines is documented in [models.md](../../tokamak-services/docs/reference/models.md#what-is-forwarded) and [ARCHITECT.md](../../ARCHITECT.md). Moved here from the repository root on 2026-09-30.

Owner directive (2026-09-03): Tokamak must not transform the requests it routes.
The admin "Prompt templates" page is the visible tip of a much larger set of
rewrites. This plan removes all of them, drops the schema that only existed to
feed them, and leaves a router whose one job is: authenticate, pick the provider
model and credential, admit and meter, forward the caller's body unchanged, relay
the provider's answer.

Audit of `main` @ cc36bd09.

## 1. The rule every PR is measured against

A request body leaves core with exactly these differences from what the client sent:

| Allowed change | Why it is routing or metering, not transformation |
|---|---|
| `model` replaced by the provider's own model id | The public id is Tokamak's; the provider needs its id |
| `stream_options.include_usage: true` on a streaming OpenAI-dialect body | The dialect reports usage only on request; without it a stream cannot be settled against evidence (D8) |
| Authorization / credential headers | Tokamak's credential, not the caller's |
| Tokamak-only fields stripped **until the PR that removes them lands** | They are not part of any provider's API |

Nothing is injected, clamped, trimmed, reordered or sanitized. A request whose
output length cannot be bounded for billing — no `max_tokens` (or dialect
spelling) in the body and no `max_completion_tokens` cap on the model catalog —
is refused 422 for a billed organization rather than having a limit written
into the body (this resolves D1: with raw forwarding there is nothing to clamp).

A response reaches the client byte-for-byte as the provider sent it — status,
headers, JSON or SSE, including the provider's own model id. Core adds exactly
one response header, `X-Tokamak-Execution-Id`, so the settled charge can be
looked up on `GET /v1/generation`; `usage.cost` / `execution_id` are no longer
written into bodies. Usage metering reads the bytes on the way past (a tee) and
never changes them.

If the provider rejects what the client sent, the client receives the
provider's error. Tokamak does not fix, pad, trim, translate, enrich or reorder.

## 2. Inventory: what rewrites requests today

### Flow 1 — prompt orchestration and prompt templates (core, `/v1/chat/completions`)
- `internal/domain/prompt/` processor + modules: timing (Jan identity + date), user_profile, memory, tool_instructions, code_assistant, chain_of_thought, deep_research. Inserts/appends system messages.
- `internal/domain/prompttemplate/`, `internal/domain/modelprompttemplate/`: DB-backed template bodies, global per org plus per-model overrides. `EnsureDefaultTemplates` seeds 7 rows at boot regardless of the env flag.
- Handlers `prompttemplates/`, `modelprompts/`; repos; `dbschema`; `gormgen`; routes in `admin_route.go`, `v1_route.go`, `models/admin_route.go`.
- `chat_handler.go` ~L376-434: builds preferences from custom body fields `deep_research`, `image`, `agent`, headers `X-Prompt-Persona`, `X-Prompt-Memory`; sets `X-Applied-Prompt-Modules`; `collectPromptMemory` / `recentConversationMemory` (~L1105) mine conversation metadata and recent turns; `shouldBypassPromptCustomization` reads `X-REQUEST-SRC` / `X-JAN-SRC`.
- Personalization inputs: `usersettings.ProfileSettings` (style, nickname, occupation, custom instructions) — only consumer is `UserProfileModule`. `MemoryConfig` and `AdvancedSettings` have no consumer left.
- Config: `PROMPT_ORCHESTRATION_{ENABLED,MEMORY,TEMPLATES,TOOLS}` (+ adminconfig entries). Dev env = false. `env.prod.example` and core `.env.example` = true.
- RBAC: `org.prompt_templates.manage`, `admin.prompt_templates.manage` (core `rbac/permissions.go`, `organization/permissions.go`, auth seeds 000006/000018, gateway `route_policies.go` L143 and L241).
- Web: `/admin/organization/prompt-templates` page, nav entry (`nav-model.tsx`), `admin-service.ts` client, `nav-visibility.test.ts`; Preferences page profile fields. Admin app: template assignment panel in `catalogs-management.tsx`, `admin-service.ts`.
- Docs: `organizations.mdx`, `rbac.mdx`, services `architecture/*`, `reference/{api,models,env}.md`, `prompt/README.md`, swagger. E2E: `tests/e2e/boundary/boundary_test.go` probes `/v1/admin/prompt-templates`.

### Flow 2 — content rewrites in the chat route that are not template-driven
- `prependConversationItems` (L259): server-side history injected when a `conversation` / referrer is present (moves to F5).
- `ApplyImageVisionFallback` (`image_fallback.go`): images → `<image_description>` via a second model when the target lacks vision; failures silently strip the image. Driven by `provider_models.image_model_id`.
- `injectFileContent` (L2103): `[FILE_URL:…]` → `<attached_document>` with extracted text. Driven by the documents feature (`handlers/documents`, `domain/document`, `document_contents` table, `DOCUMENT_*` config, OCR).
- `message_trimmer.go` (842 lines): `TruncateLargeUserContent`, `TruncateLargeToolContent`, `LimitImagesInMessages`, `TrimMessagesToFitBudget`, legacy `TrimMessagesToFitContext`, `ValidateUserInputSize`. Keep only the token *estimators* the billing gate uses.
- `SanitizeMessages` / `mergeLeadingSystemMessages` in `httpclients/chat/chat_completion_client.go:1146`.
- `applyModelDefaultsFromCatalog` (L1042): fills unset sampling params from `model_catalogs.supported_parameters.default`.
- Model rewrites: `agent_type == "claude"` → Opus; empty/`auto` → `TASK_AGENT_INFERENCE_MODEL`; `enable_thinking: false` → silent swap to `provider_models.instruct_model_id`. (Decision D4.)

### Flow 3 — Anthropic `/v1/messages` and Responses rewrites
- `normalizeInlineSystemMessages` (`messages_handler.go:116`): relocates system/developer-role entries into the top-level `system` field.
- Claude Pool `all_clients` scope + `injectClaudeCodeIdentity` (`pool_dispatch.go:215`, added 2026-09-02): prepends the Claude Code identity block for non-Claude-Code callers on subscription tokens. `claude_code_only` (the default) never rewrites and stays.
- `ApplyAnthropicImageVisionFallback` (same as Flow 2, Anthropic dialect).
- `extractServerTools` + `web_search_interceptor.go` (521 lines): replaces Anthropic server tools `web_search_20250305` / `web_fetch_20250910` with Tokamak function tools, forces `stream=false`, executes the searches itself via `domain/websearch` + Serper, re-emits synthetic SSE. Also `hoistThinkingBlocks`, `stripEmptyTextBlocks` (response-side).
- `sanitizeRequestForProvider` (~L1935): strips `thinking`, thinking blocks, `cache_control`, citations for non-Anthropic upstreams.
- Silent fallback provider on 429 for Claude models (~L500), which also re-sanitizes the body. (Decision D3.)
- Tokamak-only fields on the Anthropic request: `conversation`, `store`, `store_reasoning` (stripped at L397; removed in F5).
- Responses API transforming path (`responses/stream_handler.go`, `domain/response/completion_adapter.go`): emulates `/v1/responses` over chat completions, runs a server-side tool loop whose loopback target `/v1/mcp` no longer exists (dead), stores responses for `previous_response_id`. (Decision D2.)

## 3. Decisions

| # | Question | Recommendation | Status |
|---|---|---|---|
| D1 | AZ-27 clamps outbound `max_tokens` to the admitted ceiling. Keep, or refuse 422 when the caller asks for more than admitted? | **Resolved by architecture (PR 2).** Every dialect forwards raw bytes through the passthrough ceiling, which never injects or clamps: unboundable requests are refused 422 for billed orgs. | resolved |
| D2 | `/v1/responses`: passthrough-only (native providers) or remove the endpoint? | **Forwarded (PR 3).** POST goes to the model's provider; id-addressed routes go to the provider that minted the id via `response_routes`. A provider that does not speak the dialect answers with its own error. | resolved |
| D3 | Silent fallback to another provider on Anthropic 429? | **Removed (PR 2 chat, PR 3 messages).** The caller gets the provider's answer; only the Claude Pool rotates, and only across its own credentials for the same provider. | resolved |
| D4 | `auto` / empty model default and `agent_type` model resolution? | **Remove both.** `model` becomes required; 400 when missing. Verify `tokamak-cli` `launch/agents.rs` sends an explicit model before merging F2. | open |
| D5 | Response-side reorders: `hoistThinkingBlocks`, `stripEmptyTextBlocks`, empty `text_delta` suppression in the relay? | **Remove** all three. Keep only public-model-id substitution in responses. | open |
| D6 | `user_settings` table (memory, profile, advanced) | **Drop.** Every sub-config existed to feed injected prompts; none has a consumer after F1. Preferences page keeps only theme (device-local). | resolved (PR 2) |
| D8 | Streaming OpenAI-dialect bodies get `stream_options.include_usage: true` written in. Metering necessity or forbidden transformation? | **Allowed, documented.** Without it every stream from a client that did not ask for usage is unevidenced and released uncharged (AT-39). The only visible effect is the dialect's own terminal usage chunk. | open |
| D7 | `token_usage.conversation_id` after conversations are gone | **Stop writing in F5; drop the column in F5 only if the 000080 rollup SQL can be updated in the same migration and tested against a dump.** Otherwise leave nullable and record as follow-up. | open |

Owner has approved removing Flows 1–3 wholesale. D1–D7 refine edges; the
implementer proceeds with the recommendation unless overridden per PR.

## 4. Delivery — three stacked PRs, one per flow

Owner decision (2026-09-03): ship as three PRs, one per flow, stacked so each
builds on the previous. Branch prefix `faithful/`. Every PR: code + its own
migration(s) + tests + docs + swagger regen + env examples, so schema and docs
match the binary at every merge (the 000056 precedent). 
### PR 1 — `faithful/f1-prompt-orchestration` (Flow 1)
Base: `main`.
- Delete `internal/domain/prompt/`, `prompttemplate/`, `modelprompttemplate/`, `usersettings/`; handlers `prompttemplates/`, `modelprompts/`, `settings/`; repos `prompttemplaterepo/`, `modelprompttemplaterepo/`, `usersettingsrepo/`; `dbschema/prompt_template*.go`, `model_prompt_template*.go`, `user_settings.go`; the three `gormgen` files (the shared `JSONB` helper moves to `dbschema/jsonb.go`).
- Wiring: `domain/provider.go`, `routes_provider.go`, `wire_gen.go` (regenerated), `data_initializer.go` (`EnsureDefaultTemplates`), routes in `admin_route.go`, `v1_route.go`, `models/admin_route.go`.
- `chat_handler.go`: processor block, `collectPromptMemory`/`recentConversationMemory`/`firstTextFromItem`, `shouldBypassPromptCustomization`, `X-Prompt-*`, `X-Applied-Prompt-Modules`, user-settings loading. `requests/chat/chat.go`: drop `deep_research`, `agent`. `response_handler.go`: drop the unused settings dependency.
- Config: the four `PROMPT_ORCHESTRATION_*` keys + adminconfig entries + env examples. RBAC: `org.prompt_templates.manage` / `admin.prompt_templates.manage` constants, gateway route policies, auth migration 000022 (catalog rows + grants), `rbac-manifest` regenerated.
- Web: prompt-templates page/route/nav/client/types; Preferences keeps theme only; user-settings store/types. Admin app: template assignment panel, client, types, RBAC tree entries.
- Docs: architecture, reference, admin docs, env docs; e2e boundary probe rows.
- Migration `000082_drop_prompt_templates`: drop `model_prompt_templates`, `prompt_templates`, `user_settings`.

### PR 2 — `faithful/f2-chat-body-rewrites` (Flow 2)
Base: PR 1 branch.
- **Architecture:** `/v1/chat/completions` no longer binds the body into a struct and re-encodes it (which silently dropped every field the vendored OpenAI struct did not know). The route captures the raw bytes and hands them to `passthrough.Forward` for every provider (`Admission.Unconditional`), with `RewriteBody` applying the two permitted edits; admission, dispatch and settlement are the passthrough producer's, under the chat route's own billing classification and `source=proxy`. The handler shrinks from ~2,000 lines to ~150. `/v1/messages` and `/v1/responses` follow in PR 3.
- Vision fallback (`image_fallback.go`, `anthropic_image_fallback.go`), `provider_models.image_model_id`.
- Document injection and the documents feature (`handlers/documents`, `domain/document`, `document_contents`, `DOCUMENT_*` config, OCR, `FILE_URL` placeholder parsing).
- `message_trimmer.go` mutators + `ValidateUserInputSize`; token estimators move to `usagelimits`.
- `SanitizeMessages` / `mergeLeadingSystemMessages` in the chat client.
- `applyModelDefaultsFromCatalog`; `supported_parameters.default` becomes informational.
- Model rewrites (D4): `agent_type`, `auto`/empty default, `TASK_AGENT_INFERENCE_*`, instruct swap + `enable_thinking` + `image` fields, `provider_models.instruct_model_id`.
- Server-side conversations (formerly F5): `prependConversationItems`, referrer handling, title generation, sharing, `conversation`/`store`/`store_reasoning` fields on chat and Anthropic requests, `handlers/conversation`, `handlers/share`, `domain/conversation`, `domain/share`, web `janProvider`, docs pages. D7 for `token_usage.conversation_id`.
- Migrations: `000083_drop_fallback_model_columns` (image/instruct columns, `document_contents`), `000084_drop_conversations` (four conversation tables).

### PR 3 — `faithful/f3-anthropic-responses-rewrites` (Flow 3)
Base: PR 2 branch.
- **Architecture:** `/v1/messages`, `/v1/messages/count_tokens` and `/v1/responses` join the chat route on `passthrough.Forward`. The provider's `passthrough` flag is gone — every provider is forwarded to. The forwarder gained credential rotation (`RetryCredential`: an upstream 401/403/429 before anything was written re-sends the same bytes on the next Claude Pool credential, bounded by the session's retry cap), reports the credential that answered, captures the upstream's own object id, and keeps a bounded response head for the request archive (`Admission.Archive`, 256 KiB).
- Anthropic: `normalizeInlineSystemMessages`, `injectClaudeCodeIdentity` + the pool's `all_clients` scope (migration 000084 drops `client_scope`), `extractServerTools` + the whole web-search stack (`domain/websearch`, `infra/websearch`, Serper/SearXNG/Exa/Tavily config), `sanitizeRequestForProvider`, `checkContextWindow`, the 429 provider fallback, `hoistThinkingBlocks`/`stripEmptyTextBlocks`, the transforming SSE relay and its cost merge, the local token estimator (count_tokens is forwarded to the provider, unmetered).
- Responses: the emulation over chat completions, the dead MCP tool loop, stored responses (`responses`, `response_items` dropped by migration 000085) and the list/plan endpoints are gone. POST forwards to the model's provider; retrieve/delete/cancel/input_items forward to the provider that minted the id via the new `response_routes` index (`domain/responseroute`, written from the upstream's `id` as it streams past). `/:response_id/items` stays as an alias of `/input_items`.
- Clients: `httpclients/chat/chat_completion_client.go` and `anthropic_messages_client.go` (and the dead `infra/provider` package) are deleted; only the model-listing client remains.
- Gateway: the two policy entries PR 1 retained for rollout skew are removed.
- Frontend: Claude Pool scope selector and the provider "passthrough" checkbox removed. Docs: fidelity section extended to all routes; search guide removed.

## 5. Order and dependencies

PR 1 → PR 2 → PR 3, each based on the previous branch and retargeted to
`main` as the one below merges. Estimated removal: roughly 20k lines across
core, web, admin and docs; four core migrations and one auth migration.

## 6. Verification per PR

- `make lint` and `go test ./...` in `tokamak-services`; `pnpm -r typecheck && pnpm -r test` for web/admin; `gormgen` and swagger regenerated and committed.
- F0 harness: the assertions owned by that phase flip from expected-fail to pass; no other assertion changes state.
- Migration up/down applied against a dump of dev; row counts of surviving tables unchanged.
- Manual: `tokamak-browser-test` sweep of admin nav — no dead links; `tokamak-local-stack` boot log free of "failed to ensure default prompt templates".
- Dev deploy soak: Loki query for `prompt-processor`, `web_search`, `vision fallback`, `injectClaudeCodeIdentity` returns nothing after 24 h.

## 7. Out of scope (recorded, not done here)

- D1 clamp semantics — billing workstream.
- Claude Pool `claude_code_only` routing and credential rotation — unchanged.
- Request archives (`request_archives`, S3 payload copies) — observability, not a rewrite.
- Gateway CORS / header allow-lists — no `X-Prompt-*` entries exist there today.
