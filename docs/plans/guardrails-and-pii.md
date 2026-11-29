# Guardrails and PII protection: plan

> **Status: implemented on `feat/guardrails` (2026-10-02), one PR; not yet merged or deployed.**
> The current behavior is described in
> [tokamak-services/docs/reference/guardrails.md](../../tokamak-services/docs/reference/guardrails.md);
> the local verification record is not kept in this repository.
> The text below is the revision 2 design record (researched against `main` @ `4b8bb77e`) and is
> kept as written. Where the delivery differs:
>
> - **Permissions.** Organization routes use `org.admin` and platform routes
>   `admin.workspace.manage`; no new `org.guardrails.*` permissions or auth migration.
> - **Migration.** Core `000134_guardrails`. `000133` is retired: a local branch had applied a since-dropped
>   `000133_agent_manager_org_role` (163fff68), and a database that ran it needs the recovery in the review record.
> - **Platform enforcement** (`enforce` / `flag_only` / `off`) lives in its own `guardrail_platform_settings`
>   row, not in `adminconfig`.
> - **Not delivered:** the ML/NER sidecar (prompt injection is heuristic only), the `/v1/me/guardrails`
>   endpoint, team-scoped policies and a platform baseline policy.
> - **Regional PII.** The Vietnamese entities (`vn_phone`, `vn_cccd`) and the Vietnam PII preset were removed
>   (2026-10-07). US PII, Europe PII and Singapore PII presets replace it, with `sg_phone`, `us_itin`,
>   `us_aba_routing`, `uk_nino`, `uk_nhs`, `es_nif`, `fr_insee`, `it_fiscal_code` and `sg_nric`.
> - **Performance.** About 0.8–1 ms per 4 KiB and 35–40 ms per 256 KiB on one core; the 2 ms-per-256 KiB target is not met.
> - **Evidence levels** of the research below are unchanged: Tokamak paths were checked against source,
>   the surveyed projects at source or documentation level as marked, and vendor figures are not ours.

## 1. Goal

Organizations need a content policy on the inference path that requires no client change. Tokamak
scans what a caller sends, and later what the model answers, for PII, secrets and denylisted
content. It then **flags** the match, **masks** it, **cloaks** it (reversible stand-ins) or
**blocks** the request. Two levels control it:

- **Platform admin (tokamak-admin).** Switches the feature on or off per organization, sees a
  summary that contains no request content, and holds a platform-wide kill switch.
- **Organization admin (tokamak-web).** Writes the organization's policies, chooses the default,
  binds policies to specific API keys, tests a policy in a sandbox, reads the matches feed, and uses
  history and revert.

Most Tokamak traffic comes from coding agents (Claude Code, Codex, OpenCode, Pi) sending long
conversations full of tool results. The most valuable rule is therefore **stopping secrets and PII
that agents read from files and tool output** (`.env` files, logs, customer CSVs) before those bytes
reach a provider. A good solution must do this without breaking the agent's session.

## 2. Research

### 2.1 OrcaRouter

Sources: [guardrails](https://docs.orcarouter.ai/features/guardrails),
[security overview](https://docs.orcarouter.ai/security/guardrails/overview),
[redaction](https://docs.orcarouter.ai/privacy/redaction.md),
[data cloaking](https://docs.orcarouter.ai/data-protection/data-cloaking.md),
[sensitive data detection](https://docs.orcarouter.ai/privacy/sensitive-data-detection.md),
[firewall](https://docs.orcarouter.ai/features/firewall.md) and
[route PHI](https://docs.orcarouter.ai/privacy/recipes/route-phi.md).

There is no public gateway repository. The GitHub organization `Continuum-AI-Corp` hosts only an
MCP server. Its vocabulary (`/console/token`, pre-consumed quota, channels, skip-retry) suggests a
[new-api](https://github.com/QuantumNous/new-api) lineage, but that is not proven.

- **Policy.** A named policy belongs to a workspace and has `enabled`, `is_default` and ordered
  `rules`. Each rule is a `type` (`keyword`, `regex` (RE2), `pii`, `max_chars`, `external`,
  `llm_judge` or `grounding`), a `stage` (`input`, `output` or `both`) and an `action` (`block`,
  `mask` or `flag`). The security pages add `annotate` and `spotlight`.
- **Resolution.** The key's `guardrail_id` applies first. If that policy is disabled, nothing applies
  and the key never falls back. Otherwise the workspace's single default applies. Otherwise nothing
  runs and the request is byte-identical. Resolution errors fail open.
- **PII detection.**
  - It is regex plus checksum, with no NER.
  - Phone numbers are North American only. Japan My Number, Korea RRN and China resident ID are
    checksum-verified.
  - A rule allows up to 25 custom entities (RE2, optional Luhn, `mask_with`).
  - `entity_actions` sets the action per entity.
  - Tool-call arguments are *not* scanned by PII rules; the Firewall handles them.
- **Blocks.** A block returns `400 guardrail_blocked`, marked skip-retry. Input blocks happen before
  metering. Output blocks refund the pre-consumed quota.
- **Data Cloaking (reversible).**
  - The model receives realistic stand-ins drawn from test-reserved ranges: `example.com` emails,
    `555-01xx` phone numbers, Luhn-valid cards of the same brand, documentation IP ranges and valid
    IBANs. The answer gets the real values back.
  - The mapping lives in memory for the request only. Consistency across turns needs a session
    header.
  - Streams are held back by at most one stand-in's length so values split across chunks can be
    restored.
  - Coverage levels: Essentials (patterns), Recommended (plus an LLM extractor, fall back to
    patterns) and Strict (blocks if the extractor fails).
  - Secrets are **blocked, not cloaked**. Thinking blocks come back still holding stand-ins.
  - It fails closed: `400` for a field it cannot rewrite, `503 cloak_unavailable` when it cannot run.
- **Operations.**
  - Presets: pii, secrets, compliance, brand, safety, cost and agent.
  - A sandbox Test tab and an Eval tab (red-team and benign corpora).
  - A matches feed. Raw text is opt-in and not retroactive.
  - Immutable history with diff and revert.
  - Recommended rollout is flag first.
- **Firewall** (a separate plane). It governs tool definitions, model `tool_calls`, MCP calls and
  egress hosts, with `allow`, `audit`, `deny`, `sanitize`, `pending_approval` and `cap_cost` verdicts.
  It has a shadow mode, and "autonomy levels" that set both planes together.
- **Inconsistency.** Its own pages disagree on whether streamed output is masked in-band. The
  guardrails page says no; the redaction page says yes.

### 2.2 Hosted gateways (docs only)

| | Scopes | Detection | Actions | Streaming output |
|---|---|---|---|---|
| [OpenRouter](https://openrouter.ai/docs/guides/features/guardrails) | Account → workspace → member → key, **stricter wins** | PII presets plus NLP, regex prompt injection, custom regex (no lookaround) | flag, redact, block (403) | Request side only |
| [Portkey](https://portkey.ai/docs/product/guardrails/pii-redaction) (Palo Alto Networks since 2026-05) | Per config | PII, regex, vendor plugins | redact, deny (446) or warn (246) | Checked after `[DONE]`, informational only |
| [Cloudflare](https://developers.cloudflare.com/ai-gateway/features/guardrails/usage-considerations/) | Per gateway | DLP, plus Llama Guard 3 and Prompt Guard 2 (about 500 ms) | flag, block; no redaction | Not enforced, or flattened into a single non-streamed response |

### 2.3 Open-source gateways: how they implement it

| Project | Lang / license | What it does | Pitfall found (source or issues) |
|---|---|---|---|
| [new-api](https://github.com/QuantumNous/new-api) `service/sensitive.go` | Go, AGPL | Aho–Corasick sensitive words, prompt only, error `sensitive_words_detected` | Rune indexes used to slice bytes, which corrupts or panics on CJK text. `/v1/responses` `function_call_output` is unscanned ([#7432](https://github.com/QuantumNous/new-api/issues/7432)). Output scan and policy modes are still open PRs ([#7616](https://github.com/QuantumNous/new-api/pull/7616), [#7565](https://github.com/QuantumNous/new-api/pull/7565) with 422 / 503-on-store-down) |
| [Higress](https://github.com/higress-group/higress) `ai-data-masking` | Rust/WASM, Apache-2.0 | JSONPath fields, deny words, grok/regex `replace\|hash` with **restore**: a per-request map and an SSE window that holds back 2× the longest token | OpenAI shape only. A stream deny silently empties the chunk. Default deny code is **200**. The restore map was capped after CPU stalls ([#4577](https://github.com/higress-group/higress/pull/4577)) |
| [Portkey gateway](https://github.com/Portkey-AI/gateway) `src/middlewares/hooks` | TS, MIT | Plugin manifest plus handler returning `{verdict, transformedData}`, run in parallel, before and after request | A thrown exception counts as a **pass** even with `failOnError`. `getCurrentContentPart` reads only the **last message**, so the Anthropic `system` field and tool results go unscanned |
| [LiteLLM](https://github.com/BerriAI/litellm) `CustomGuardrail` | Python, MIT core | `pre_call` (modify), `during_call` (parallel, block only), `post_call`, streaming iterator hook; policies with inherit, add and remove | The streaming hook never ran in the proxy ([#9639](https://github.com/BerriAI/litellm/issues/9639)). Raw `/v1/messages` passthrough skipped every hook and leaked placeholders ([#42476](https://github.com/BerriAI/litellm/issues/42476)); the fix buffers the whole stream. Overlapping matches corrupt output ([#42130](https://github.com/BerriAI/litellm/issues/42130)). Keepalive and split-UTF-8 edge cases ([#43023](https://github.com/BerriAI/litellm/pull/43023)). A key's opt-out is ignored under a team ([#41431](https://github.com/BerriAI/litellm/issues/41431)) |
| [Bifrost](https://github.com/maximhq/bifrost) `core/schemas/plugin.go` | Go, Apache core (guardrails are Enterprise) | `PreLLMHook`/`PostLLMHook` that can short-circuit, and a stream-chunk hook that can send, drop or end; CEL rule matching; `runtime_reversible` redaction | Any rule that can block **holds the whole stream** |
| [Envoy AI Gateway](https://github.com/theagentrouter/agent-router/pull/2696) (open PR) | Go, Apache-2.0 | A `GuardrailPolicy` with block, monitor or mask, fail mode set per rule, providers that receive extracted text only, masks written back into the original field, logs with no payload | Streams fully buffered |
| Kong [`ai-prompt-guard`](https://github.com/Kong/kong/blob/master/kong/plugins/ai-prompt-guard/schema.lua) / `ai-sanitizer` | Lua; sanitizer is Enterprise | Regex allow and deny (max 10 patterns), 400. The sanitizer calls a Presidio sidecar (`placeholder\|synthetic`, `recover_redacted`) | No output checks. 8 KB body cap |
| [APISIX](https://apisix.apache.org/docs/apisix/plugins/ai-aws-content-moderation/) | Lua, Apache-2.0 | `realtime` stream mode checks 128-character batches and replaces the rest once flagged | Prompt guard reads only the last user message by default. Default deny code is 200 |
| TensorZero / Helicone | — | TensorZero is archived. Helicone switches security on through a **client header** | A client should never be able to opt into or out of policy |

**The pattern across all of them.** Every input-side bypass came from an **extractor that missed a
field**: tool results, `function_call_output`, the Anthropic `system` field, or every message but
the last. Every output-side compromise came from **giving up on SSE**: buffering the whole stream,
reporting after the fact, or leaving output unmasked. Nobody ships a protocol-aware rewriter for all
three wire formats. That is where Tokamak can be better than the others, and it fits because Tokamak
already relays all three formats natively.

### 2.4 Detection libraries (for an in-process Go engine)

| Project | License / lang | Use for Tokamak |
|---|---|---|
| [gitleaks](https://github.com/gitleaks/gitleaks) `config/gitleaks.toml` | MIT, Go; security fixes only | **Vendor the 222 rules as data** (221 have `keywords`). The prefilter trick: one Aho–Corasick pass picks the rules whose regex is worth running. Don't import `detect`: it pulls in heavy dependencies (viper, cobra, archives), lowercases a copy of the whole input, and runs each regex over the whole fragment |
| [betterleaks](https://github.com/betterleaks/betterleaks) | MIT, Go | The gitleaks successor. Watch its natural-language false-positive filter. Its API is still changing |
| [trufflehog](https://github.com/trufflesecurity/trufflehog) | **AGPL-3.0** | Reference only, for token formats. **Do not link or copy:** §13 of the AGPL creates obligations for a network service |
| [detect-secrets](https://github.com/Yelp/detect-secrets) | Apache-2.0, Python | Port its heuristics: base64 entropy 4.5, hex 3.0, `password = "…"` assignment detection, `$VAR` and templated-value filters |
| [secrets-patterns-db](https://github.com/mazen160/secrets-patterns-db) | CC-BY-SA, partly AGPL-derived | **Avoid** |
| [Presidio](https://github.com/data-privacy-stack/presidio) (moved from microsoft/) | MIT, Python | **Port the patterns and validators** from `predefined_recognizers/generic/` (credit card, IBAN with `iban_patterns.py`, crypto, email, IP, MAC, UUID) and `country_specific/` (US SSN/ITIN/ABA/NPI, UK NHS, IN Aadhaar (Verhoeff), SG, AU and others). Also port the context-word model: words up to 5 tokens before a hit add +0.35, with a floor of 0.4. Fix two gaps: the card regex misses Mastercard 2221–2720, and the SSN check misses area 900–999. There is no Vietnam recognizer |
| [awslabs/ferret-scan](https://github.com/awslabs/ferret-scan) | Apache-2.0, Go | The most complete Go PII scanner (Luhn, ABA, IBAN, context confidence, format-preserving redaction). Use it to cross-check our validators and benchmark against it |
| [nyaruka/phonenumbers v2](https://github.com/nyaruka/phonenumbers) | MIT, Go | Validate phone numbers, but **only on digit-run candidates**, because it is slow over full text |
| [petar-dambovaliev/aho-corasick](https://github.com/petar-dambovaliev/aho-corasick) / [BobuSumisu](https://github.com/BobuSumisu/aho-corasick) | MIT | The keyword prefilter, with match positions |
| Go regex engines | | Use stdlib RE2 on **bounded windows**. [go-re2](https://github.com/wasilibs/go-re2) and [coregex](https://github.com/coregx/coregex) only if benchmarks justify them; reports conflict. Hyperscan ([gohs](https://github.com/flier/gohs)) is the fastest but needs cgo and Vectorscan, so it is deferred |

**Measured reference.** [packyme/privacy-filter](https://github.com/packyme/privacy-filter) runs the
gitleaks rules plus PII regex in pure Go and reports about 9 ms for 32 KB of dense input. Running
each regex over the whole text **will not** meet our budget. The prefilter-plus-window design (§5.1)
is required, not optional.

### 2.5 Models and frameworks (for later phases, as sidecars)

| Candidate | License | Verdict |
|---|---|---|
| [Llama Prompt Guard 2](https://huggingface.co/meta-llama/Llama-Prompt-Guard-2-86M) 22M / 86M | Llama 4 Community (gated, attribution, 700M-MAU clause) | **Phase 4 prompt-injection classifier** on ONNX Runtime: 22M on CPU, 86M on GPU. Vendor figures: 512-token window, recall at 1% false positives of 97.5% (86M) and 88.7% (22M), 81% / 78% of AgentDojo attacks prevented. Point it **only at untrusted segments**: `tool_result` / `function_call_output` and the newest user turn |
| [protectai/deberta-v3 prompt-injection v2](https://huggingface.co/protectai/deberta-v3-base-prompt-injection-v2) | Apache-2.0, archived | Fallback if the Llama license is unacceptable. English only, frozen weights |
| [Qwen3Guard](https://github.com/QwenLM/Qwen3Guard) Gen 0.6B / 4B, Stream | Apache-2.0 | **Phase 5 content-safety rule** on vLLM. Covers 119 languages, has Safe/Controversial/Unsafe levels, and lists PII and Jailbreak among its categories. *Stream* classifies per token, but has no vLLM support yet |
| [gpt-oss-safeguard-20b](https://huggingface.co/openai/gpt-oss-safeguard-20b) | Apache-2.0 | Policy-as-prompt reasoning model. Suits **asynchronous** review of flagged traffic, not inline checks |
| [Granite Guardian 3.3 8B](https://huggingface.co/ibm-granite/granite-guardian-3.3-8b) | Apache-2.0 | Only if function-call hallucination or groundedness checks are needed. English only |
| [GLiNER-PII](https://huggingface.co/knowledgator/gliner-pii-small-v1.0) / [openai/privacy-filter](https://huggingface.co/openai/privacy-filter) | Apache-2.0 | **Phase 5 NER** for names and addresses (the gap regex cannot fill). Costs 20–150 ms on CPU, so opt-in only. Vietnamese is unvalidated |
| Llama Guard 4, ShieldGemma 2 | | Llama Guard 4 does not detect injection. ShieldGemma 2 is image-only |
| [NeMo Guardrails](https://github.com/NVIDIA-NeMo/Guardrails) | Apache-2.0, Python | **Do not run it inline:** it wraps the LLM call, speaks OpenAI only, and its perplexity heuristics and YARA code/SQL/XSS rules would flag ordinary coding traffic. Take its streaming algorithm (§5.3) |
| [Guardrails AI](https://github.com/guardrails-ai/guardrails), [LLM Guard](https://github.com/protectai/llm-guard) (archived 2026-07), Rebuff (archived), Vigil (stale), Arch-Guard (stale) | | Use their scanner lists as design checklists, not as dependencies. `reask` / `fix` contradict raw forwarding |
| [LlamaFirewall](https://github.com/meta-llama/PurpleLlama/tree/main/LlamaFirewall), [Invariant](https://github.com/invariantlabs-ai/invariant) | MIT / Apache-2.0 | Their ideas inform a later **tool-call firewall** plane (trace rules, alignment checks). Spotlighting rewrites prompts, which belongs in the agent harness, not the router |

Evaluation corpora:

- [gretelai/gretel-pii-masking-en-v1](https://huggingface.co/datasets/gretelai/gretel-pii-masking-en-v1)
  (Apache-2.0): the safest commercial PII set.
- ai4privacy openpii-1.5m (CC-BY-4.0, 30 languages).
- [SecretBench](https://github.com/setu1421/SecretBench): contains **real** leaked credentials, so
  handle it carefully. It records gitleaks at 46% precision and 88% recall.
- Our own **negative corpus**: git SHAs, UUIDs, base64 blobs, lockfiles, minified JS and
  `.env.example` placeholders. These are where entropy rules produce false positives.

## 3. Tokamak constraints the design must respect

1. **Faithful router.** [faithful-router.md](faithful-router.md) §1 allows exactly two edits to a
   request body (`model` and `stream_options.include_usage`). Responses are relayed byte-for-byte.
   - `flag` and `block` transform nothing.
   - **`mask` and `cloak` rewrite the request, and `cloak` also rewrites the response.** Each needs
     an explicit, documented exception (D1). It applies only when an org admin configured that rule,
     and only to the matched JSON string values.
   - The exception must be written next to the existing edits in `passthrough/body_rewrite.go` and
     [models.md](../../tokamak-services/docs/reference/models.md#what-is-forwarded).
2. **Frozen API compatibility.** The inference routes are `Frozen: true`. A block goes through
   `refusaldialect.Envelope` (`handlers/refusaldialect/dialect.go:151`) and needs new goldens in
   `routes/v1/refusal_golden_test.go`, which require core-owner sign-off.
3. **Money.** An input block happens before `admitForward` (`passthrough.go:450`): no reservation,
   no hold, no charge. An output block happens after the provider did the work (D3). Guardrail
   events are **never billing evidence**.
4. **The wall between platform and organization.** A platform admin switches the feature and sees
   counts. A platform admin does not read an organization's rules or matched content.
5. **Every credential source.** Tokamak capacity, BYOK and Claude Pool all pass through
   `passthrough.Forward`. Claude Pool's `RetryCredential` re-sends the already-masked bytes.
6. **Data capture must see what was forwarded.** Capture is handed the caller's original `raw`
   bytes today (`passthrough.go:728`), while the archive gets the forwarded `body` (`:721`). Once
   mask or cloak is on, capture must receive the protected bytes.
7. **`X-Tokamak-Tag` and every other client header** can never select, skip or weaken a policy.
   Helicone's header opt-in is the counter-example.
8. **Agents re-send their whole history every turn.** A `block` on something in the history bricks
   the session (D4). Masking and cloaking are deterministic, so they stay stable across turns.
9. **Thinking signatures.** Never scan-rewrite `thinking`, `signature` or `redacted_thinking`;
   `capture.RedactValue` already skips them. Never restore cloaked values inside thinking.
10. **Prompt caching.** Deterministic substitution keeps cached prefixes byte-stable.

## 4. Product design

### 4.1 Enablement

| Level | Control | Default | Effect |
|---|---|---|---|
| Platform, global | `admin_config` key `GUARDRAILS_ENFORCEMENT`: `enforce`, `flag_only` or `off` | `enforce` | `flag_only` downgrades every enforcing action to flag (an incident lever). `off` skips the engine |
| Platform, per org | Org feature `guardrails` in `organizations.enabled_features` | **off** (opt-in, like `data_capture` and `byok`) | Org pages say "your platform operator enables this", routes refuse, and requests cost one cached lookup |
| Platform, per org | Org feature `guardrails_ml` | off | Allows sidecar-backed rules (§5.6), which cost money and latency |
| Org | Policies with `enabled`; one org **default**; per-key **binding** | No policy until an admin creates one | No policy means a byte-identical forward |

### 4.2 Resolution

```
if GUARDRAILS_ENFORCEMENT == off or !feature(org, "guardrails"):  no-op
policy = key_binding(api_key_id)        # explicit; disabled → NO policy (never falls back)
      ?? org_default(org)
      ?? none
effective = merge_stricter(platform_baseline, policy)   # baseline is a later phase
```

- **Two scopes in v1: org default and API-key binding.** Team scope can be added later, since the
  principal already carries `TokamakPrincipalTeamID`.
- **"Stricter wins" when policies combine.** Ordering is block > cloak > mask > flag. Entity sets
  are unioned. The lowest limit wins.
- **Who it applies to.** JWT sessions get the org default. Service-account (agent) keys are ordinary
  keys and can be bound.
- **Only org admins can bind.** The bound organization of the key decides the policy, never the
  caller's active context.
- **Caching.** The cache is per organization with a 30 s TTL, singleflight, and a cache drop on the
  replica that took the write. It copies `capture.Service.Decide` (`domain/capture/service.go:204`).

### 4.3 Rules and actions

Every rule has `id`, `type`, `stage` (`input`, `output` or `both`), `action`, `enabled` and `name`.
Actions:

| Action | Request | Response |
|---|---|---|
| `flag` | Unchanged; event recorded | Unchanged; event recorded |
| `mask` | Value → typed tag (`[EMAIL]`, or `mask_with`). One-way | Same, on non-streaming and streaming output (§5.3) |
| `cloak` | Value → a format-valid **stand-in**, deterministic per org (§5.2) | Stand-ins → **real values restored**, including inside tool-call arguments |
| `block` | `400 guardrail_blocked` before admission | Non-streaming: refusal. Streaming: graceful termination in the response's own format (§5.3) |

| Type | Phase | Config | Notes |
|---|---|---|---|
| `secrets` | 1 | `kinds[]` (default all), `entropy` on or off | Vendored gitleaks rules plus Tokamak keys plus detect-secrets heuristics for `.env` assignments. Default action is **mask**. **Never `cloak`** (OrcaRouter does the same) |
| `pii` | 1 | `entities[]`, `entity_actions{}`, `custom[]` (≤25: RE2 `pattern`, `checksum: luhn\|mod97\|none`, `context[]`, `mask_with`) | Built-ins below |
| `keyword` | 1 | `words[]`, `whole_word` | Aho–Corasick. Unicode-aware word boundaries |
| `regex` | 1 | `patterns[]` | RE2. Compiled and limited when saved: ≤100 patterns, ≤10 KB each |
| `max_chars` | 1 | `limit` | Block only |
| `prompt_injection` | 4 | `model: heuristic\|prompt_guard`, `threshold`, `segments: untrusted\|all` | Shadow (flag) by default. Covers tool results and the newest user turn only |
| `content_safety` | 5 | `categories[]`, `level` | Qwen3Guard via the sidecar |
| `pii_ner` | 5 | `entities: [person, address, org]` | GLiNER-PII or privacy-filter via the sidecar. Opt-in, with `fail_open` set per rule |
| `llm_judge`, `webhook` | 5 | as OrcaRouter, with `fail_open` per rule | The judge runs as a **metered Tokamak inference** under the org (`source=guardrail`). The webhook is HMAC-signed and its secret is write-only |

**Built-in `pii` entities for phase 1.** Every one is validated, not just pattern-matched.

| Entity | Check |
|---|---|
| `email` | RFC-ish pattern plus TLD sanity check |
| `phone` | Digit-run candidates → phonenumbers v2, with default regions VN, US, GB, SG, JP and AU. A context word is required for bare numbers under 10 digits |
| `vn_phone` | `(+84\|0084\|0)(3[2-9]\|5[25689]\|7[06-9]\|8[1-9]\|9[0-46-9])\d{7}` |
| `credit_card` | 13–19 digits, Luhn and an IIN table (including Mastercard 2221–2720, UnionPay, JCB and Mir). Known test numbers are excluded unless `include_test_cards` is set |
| `iban` | Per-country length from the SWIFT registry and mod-97 |
| `us_ssn` | Excludes area 000, 666 and 900–999, group 00 and serial 0000. A bare 9-digit run needs a context word |
| `vn_cccd` | 12 digits `PPP G YY NNNNNN`: valid province code, century/gender digit. Context (`CCCD`, `căn cước`, `CMND`) is required. There is no checksum. Province mergers may have changed the codes, so verify before shipping |
| `ip_address` | v4 (excluding private and documentation ranges unless enabled) and v6 |
| `mac_address`, `iban`, `crypto_wallet` | Base58check and bech32 for crypto |
| Phase 2 market IDs | `uk_nhs`, `in_aadhaar` (Verhoeff), `sg_nric`, `jp_my_number`, `kr_rrn`, `cn_resident_id` |

Scores follow Presidio's model: base pattern score, plus 0.35 for a context word within 5 tokens
before the match, with a policy threshold defaulting to 0.5. A bare 9- or 12-digit run therefore
needs context to fire.

### 4.4 What is scanned (the extractor contract)

Missed fields caused the bypasses in §2.3, so the extractor is the **primary security surface**. It
is specified per dialect and fuzz-tested.

| Dialect | Scanned (all turns, all roles) | Never rewritten |
|---|---|---|
| Chat | `messages[].content` (string or `text` parts, including `system`/`developer` and `tool` roles), `tool_calls[].function.arguments`, `name` | `image_url`, `input_audio`, `tools` schemas (scanned for flag only) |
| Messages (and `/count_tokens`) | `system` (string or blocks), `text`, `tool_result.content` (string or text blocks, nested), `tool_use.input` string leaves, `document` blocks of type `text` | `thinking`, `redacted_thinking`, `signature`, `image`/`document` base64 sources |
| Responses | `instructions`, `input` (string, `input_text`, `output_text`), `function_call.arguments`, `function_call_output.output`, custom tool I/O | `input_image`, `input_file`, `reasoning.encrypted_content` |
| System One | Its prompt fields (confirm the shape during implementation) | |

- **Byte offsets everywhere.** Each span is a decoded Go string with the byte offsets of its JSON
  token. A rewrite **replaces the whole JSON string token** with `json.Marshal(newString)`; Higress
  takes the same approach. That avoids the new-api rune/byte bug and escaping bugs.
- **Overlaps.** Matches are resolved before any rewrite: sorted by start, then the longest match,
  then the higher-priority action, with no overlap allowed. This avoids LiteLLM #42130.
- **Scan budget.** `max_scan_bytes` defaults to 4 MiB of extracted text, newest content first. Past
  the budget the event is marked `scan_truncated` and the policy's `on_truncate` decides (`allow` or
  `block`).

### 4.5 Block response

The new refusal code is `guardrail_blocked`, with **HTTP 400** (D2), rendered by `refusaldialect`:

```json
// Anthropic
{"type":"error","error":{"type":"invalid_request_error","code":"guardrail_blocked",
 "message":"Request blocked by guardrail \"pii-strict\" (rule \"no-ssn\": us_ssn in messages[3].content)."},
 "guardrail":{"policy":"pii-strict","rule":"no-ssn","stage":"input","event_id":"gre_…"}}
// OpenAI (chat, responses)
{"error":{"message":"Request blocked by guardrail …","type":"invalid_request_error","param":null,
 "code":"guardrail_blocked"},"guardrail":{…}}
```

- The message never echoes the matched value.
- Every response carries `X-Tokamak-Guardrail: none|flagged|masked|cloaked|blocked`, plus
  `X-Tokamak-Guardrail-Count`. This lets members see that their traffic was changed.
- The status is never 200 (Higress and APISIX use 200) or 2xx/4xx variants (Portkey's 246/446).
- A fail-closed outage is a distinct `503 guardrail_unavailable`, never confused with a content
  refusal.

## 5. Architecture

### 5.1 Detection engine (`core/internal/domain/guardrail`, pure Go, no cgo)

```
guardrail/
  policy.go      Policy, Rule, Validate (RE2 compile, limits), MergeStricter
  extract/       chat.go messages.go responses.go systemone.go → []Span{Path, Text, TokStart, TokEnd, Trust}
  detect/
    prefilter.go one Aho–Corasick automaton per compiled policy, built from:
                 gitleaks keywords · token prefixes (sk-, ghp_, AKIA, xox, -----BEGIN) ·
                 .env key names (PASSWORD=, SECRET, TOKEN, API_KEY) · PII context words (EN + VI) ·
                 policy keywords
    digits.go    single byte scan collecting digit runs (with separators) → card/ssn/iban/cccd/phone candidates
    window.go    per prefilter hit: run only the triggered rules' RE2 regexes over a bounded window
                 (the line, capped at ±512 bytes)
    validate.go  luhn, mod97, ssn ranges, cccd provinces, IIN table, base58/bech32, entropy
    rules/       gitleaks.toml (vendored, MIT, attribution, pinned commit) + tokamak.toml (own rules)
  engine.go      Evaluate(policy, spans) → Decision{Action, Matches[], Edits[]}; overlap resolution
  rewrite.go     ApplyEdits(raw, edits): replace whole JSON string tokens; everything else byte-identical
  cloak.go       stand-in generator + reverse map (§5.2)
  service.go     Resolve(org, apiKeyID) with 30 s cache; Test() for the sandbox
  events.go      bounded non-blocking sink → guardrail_event_outbox → writer (capture's Stage 1/2)
core/internal/domain/secretshapes/   shared by capture's redactor and guardrail (one ruleset, no drift)
```

- **Performance gate.** G1 does not merge until it meets **p99 ≤ 2 ms for 256 KB** and **≤ 15 ms
  for 4 MiB** of extracted text, with the full built-in set, on a corpus of logs, `.env` files, code,
  lockfiles and minified JS.
- Compiled policies are cached per `(org, policy_version)`.
- The prefilter pass is the only full scan of the text. Regexes and validators only see windows and
  candidates.
- **Updating rules.** Bumping the vendored gitleaks commit is an ordinary reviewed PR, with
  `RulesetVersion` recorded on every event.

### 5.2 Cloak: stateless, deterministic stand-ins

OrcaRouter keeps the mapping in memory per request and needs a session header to stay consistent
across turns. Tokamak can do without either:

- **Deterministic stand-ins.** `stand_in = FPE(HMAC-SHA256(org_cloak_key, entity ‖ normalized_value))`,
  rendered into a test-reserved, format-valid range:
  - email `u<hash>@example.com`
  - phone `+1 555-01xx` or the VN equivalent in a reserved block
  - a card of the same brand from test IINs, with a valid Luhn digit
  - IPs from RFC 5737 or RFC 3849 documentation ranges
  - an IBAN of the same country with valid check digits
  - names from a fixed list, once NER exists
- **Why no state is needed.** The same real value always maps to the same stand-in, across turns
  and replicas. Each request rebuilds its own reverse map from the real values found in **that
  request**. That works because the client re-sends the history, and the history contains the
  values Tokamak restored on the previous turn.
- **The key.** `org_cloak_key` is a per-org secret, stored encrypted with the same envelope pattern
  as the Claude Pool cipher (`infra/claudepool/cipher.go`) and rotatable. Rotation changes stand-ins,
  which only costs one prompt-cache miss.
- **Collisions.** Two real values mapping to one stand-in fall back to `mask` for both and are
  counted. The reverse map is bounded at 1,024 entries; beyond that, `mask` applies. This follows
  Higress's cap after its CPU stall.
- **Restore.** Restoration works on response text **and tool-call arguments**. This is essential: a
  coding agent that reads `customers.csv` and writes a fixture file must write the real values, not
  `example.com`. Thinking blocks are never restored.
- **Secrets are never cloaked.** A restored secret in tool arguments would hand a credential to the
  model's chosen action.

### 5.3 Output stage: a protocol-aware SSE rewriter

`inference.PassthroughRequest` gains `Output *guardrail.OutputPlan`, carried like `CaptureBody`. In
`infra/inference/passthrough.go` the plan wraps `dataWriter` at `:625`, before the keep-alive
wrapper (`newSSEKeepAlive(w, next, …)`). The keep-alive writer is applied on the normal path and
reused from `commit.keepAlive` on the committed path.

- **Keep-alives bypass the rewriter.** Pings are written straight to the `ResponseWriter`, so they
  never pass through the rewriter (LiteLLM #43023).
- **Pings still land between events.** The rewriter only emits whole events, so a ping always falls
  on an event boundary.
- **Metering is unaffected.** The usage tee is unchanged, so it always sees the provider's own bytes.

- **Event framing.** The rewriter parses SSE into whole events (it already handles `atBoundary` for
  keep-alives). It understands three dialects: chat `choices[i].delta.content` / `tool_calls[].function.arguments`
  per choice index, Anthropic `content_block_delta` (`text_delta`, `input_json_delta`) per block
  index, and Responses `response.output_text.delta` / `response.function_call_arguments.delta` per
  item.
- **Holdback per text channel**, using NeMo's `stream_first: false` model, sized for deterministic
  rules:
  - `mask` or `block` (deterministic rules): hold back `max_pattern_len` bytes, capped at 256. A
    match spanning chunks is caught before any of its bytes leave.
  - `cloak` restore: hold back the longest stand-in. Higress uses 2× that.
  - **Tool-call arguments:** buffer the whole tool-use block until it closes (`content_block_stop`,
    or the last arguments delta). Agents only run a tool once the block is complete, so this costs
    nothing noticeable, and it gives a full JSON check of the arguments.
  - Flag-only plans hold nothing back. They observe through the usage tee and evaluate at the end.
- **Re-emitting.** Delta events are rewritten with the held text. Every other event (`id`, `usage`,
  `message_start`, `ping`, `[DONE]`) passes through untouched and in order. Unlike Higress, choice
  order and the final `finish_reason` survive.
- **Ending a stream on block**, gracefully and in each dialect's own vocabulary, which clients
  already handle:
  - Chat: a final chunk with `finish_reason: "content_filter"`, then `[DONE]`.
  - Anthropic: close the open block, then `message_delta` with `stop_reason: "refusal"`, then
    `message_stop`.
  - Responses: `response.incomplete` with `incomplete_details.reason: "content_filter"`.
  - In every dialect, the upstream is cancelled and the usage already evidenced is still settled
    (D3).
- **Non-streaming.** Use the existing `heldBody` / `cappedBuffer` pattern (`:620-630`): hold,
  evaluate, rewrite or refuse.
- **Sidecar classifiers on output** (phase 5) never hold the stream. They run windowed (NeMo's
  200-token chunk with a 50-token overlap) with `stream_first: true`: send, then end the stream
  cleanly if a window fails.

### 5.4 Input hook in `passthrough.Forward`

The hook goes after `shape := shapeOf(c, raw)` (`passthrough.go:401`) and **before** `RewriteBody`,
the capacity lease and `admitForward`:

```go
gd := adm.Guardrails.Evaluate(ctx, guardrail.Input{Org: adm.OrganizationID, APIKeyID: principal.APIKeyID,
        Route: path, Raw: raw, Stream: shape.Stream})       // memoized on the gin context
switch gd.Action {
case guardrail.Block:
    gd.Emit(c)                          // event row; no token_usage row; no reservation
    return true, guardrail.Refusal(gd)  // rendered through refusaldialect
case guardrail.Mask, guardrail.Cloak:
    raw = gd.Rewritten                  // RewriteBody, estimate, archive and CAPTURE all see this
    adm.Output = gd.OutputPlan          // cloak reverse map + output rules
}
```

- `/v1/messages/count_tokens` (`messages/route.go:59`) runs the same input stage, because it sends
  the same content to a provider.
- The Claude Pool path and BYOK `AbandonOnRejection` re-enter `Forward` with the memoized decision,
  so evaluation happens once per request.
- The traffic-guard reservation was made on the unprotected body. Stand-ins and tags have bounded
  length differences, so the reservation remains an over-estimate. A unit test pins this.

### 5.5 Events, observability, retention

- **Event writer.** One event per rule hit goes through a bounded channel and an outbox. Drops are
  counted (`tokamak_guardrail_events_dropped_total`). Enforcement never waits on the event write.
- **Metrics:**
  - `tokamak_guardrail_evaluations_total{action,stage,route}`
  - `tokamak_guardrail_eval_seconds`
  - `tokamak_guardrail_scan_truncated_total`
  - `tokamak_guardrail_resolve_errors_total`
  - `tokamak_guardrail_cloak_collisions_total`
  - `tokamak_guardrail_stream_holdback_bytes`
- **Usage label.** `token_usage.routing_decision` gets `{"guardrail":{"policy_id","version","action","ruleset"}}`
  as a label only.
- **Audit.** Every change to a policy, binding, setting, feature, cloak key or false-positive mark
  writes an admin audit entry.
- **Retention.** `guardrail-retention` drops partitions older than each org's retention setting. The
  right-to-erasure path removes a user's events, which OrcaRouter documents as well.

### 5.6 Sidecar (phases 4–5): `tokamak-guard`

- **One internal service** behind core, not a gateway route. Its `POST /v1/classify`
  takes `{task, segments[]}` and returns `{scores[]}`. It runs:
  - Prompt Guard 2 22M/86M on ONNX Runtime (int8 on CPU, or GPU)
  - GLiNER-PII on ONNX
  - Qwen3Guard-Gen through vLLM (served as an internal Tokamak provider, so cost is metered like any
    model)
- **Calls from core.** Each call has a deadline (default 150 ms on input), runs concurrently with
  other advanced rules, and honours `fail_open` per rule (Envoy's design). Results are cached by
  segment hash: tool results repeat on every turn of an agent conversation, so the cache hit rate
  will be high.
- **Opt-in.** Gated by the `guardrails_ml` feature. Each org runs it in **shadow mode first**,
  calibrated on its own traffic before anything blocks. No vendor publishes false-positive data for
  coding-agent traffic.

## 6. Data model

Core migrations take the next free numbers (expected `000133`+) and auth the next one (expected
`000033`). Verify both first.

```sql
CREATE TABLE llm_api.guardrail_policies (
  id BIGSERIAL PRIMARY KEY, public_id TEXT NOT NULL UNIQUE,                       -- grd_…
  organization_id BIGINT REFERENCES llm_api.organizations(id) ON DELETE CASCADE, -- NULL = platform baseline (later)
  name VARCHAR(64) NOT NULL, description TEXT NOT NULL DEFAULT '',
  enabled BOOLEAN NOT NULL DEFAULT TRUE, is_default BOOLEAN NOT NULL DEFAULT FALSE,
  rules JSONB NOT NULL DEFAULT '[]', version INT NOT NULL DEFAULT 1,
  created_by TEXT NOT NULL, updated_by TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (organization_id, name)
);
CREATE UNIQUE INDEX ux_guardrail_one_default  ON llm_api.guardrail_policies (organization_id) WHERE is_default;
CREATE UNIQUE INDEX ux_guardrail_one_platform ON llm_api.guardrail_policies ((1)) WHERE organization_id IS NULL;

CREATE TABLE llm_api.guardrail_policy_versions (   -- immutable; revert = new version
  policy_id BIGINT REFERENCES llm_api.guardrail_policies(id) ON DELETE CASCADE, version INT,
  name VARCHAR(64) NOT NULL, enabled BOOLEAN NOT NULL, rules JSONB NOT NULL,
  changed_by TEXT NOT NULL, changed_at TIMESTAMPTZ NOT NULL DEFAULT now(), change_note TEXT,
  PRIMARY KEY (policy_id, version)
);

CREATE TABLE llm_api.guardrail_key_bindings (
  organization_id BIGINT NOT NULL REFERENCES llm_api.organizations(id) ON DELETE CASCADE,
  api_key_id UUID NOT NULL,                      -- tokamak_auth.api_keys id; cross-schema, no FK
  policy_id BIGINT NOT NULL REFERENCES llm_api.guardrail_policies(id) ON DELETE CASCADE,
  bound_by TEXT NOT NULL, bound_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (organization_id, api_key_id)
);

CREATE TABLE llm_api.org_guardrail_settings (
  organization_id BIGINT PRIMARY KEY REFERENCES llm_api.organizations(id) ON DELETE CASCADE,
  fail_mode TEXT NOT NULL DEFAULT 'open' CHECK (fail_mode IN ('open','closed')),
  log_matched_content BOOLEAN NOT NULL DEFAULT FALSE,
  retention_days INT NOT NULL DEFAULT 30 CHECK (retention_days BETWEEN 1 AND 365),
  max_scan_bytes INT NOT NULL DEFAULT 4194304,
  cloak_key_ciphertext TEXT, cloak_key_id TEXT,  -- envelope-encrypted, write-only, rotatable
  updated_by TEXT NOT NULL, updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE llm_api.guardrail_events (            -- range-partitioned by created_at
  id BIGSERIAL, public_id TEXT NOT NULL, organization_id BIGINT NOT NULL,
  execution_id TEXT,                               -- NULL for an input block
  api_key_id UUID, user_id TEXT, team_id BIGINT, client TEXT,
  policy_id BIGINT NOT NULL, policy_version INT NOT NULL, ruleset_version TEXT NOT NULL,
  rule_id TEXT NOT NULL, rule_type TEXT NOT NULL, entity TEXT, stage TEXT NOT NULL,
  action TEXT NOT NULL, effective_action TEXT NOT NULL, match_count INT NOT NULL,
  json_path TEXT, route TEXT NOT NULL, model TEXT, score REAL,
  sample TEXT,                                     -- only with log_matched_content; secrets-redacted, ≤256 chars
  false_positive_by TEXT, false_positive_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(), PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);
```

- **Feature keys.** `FeatureGuardrails = "guardrails"` and `FeatureGuardrailsML = "guardrails_ml"`
  go in `domain/organization/features.go`, in the opt-in exclusion of `featureDefault` (`:116`) and in
  `KnownFeatures`. Both org templates get them as `false`.
- **Permissions** come from an auth seed migration, following `000031_org_providers_manage`, with Go
  constants and both apps' RBAC stores kept aligned:
  - `org.guardrails.manage` and `org.guardrails.view` for owner and admin.
  - Platform routes reuse `admin.workspace.manage` and `admin.settings.manage`.

## 7. API surface

Every route goes through `contract.Registrar` and gets a gateway `route_policies.go` row with
`KeyClassManagement`.

**Organization** (`org.guardrails.manage`; `[view]` marks `org.guardrails.view`):

```
GET    /v1/admin/active-org/guardrails                    list + 7-day counts                   [view]
POST   /v1/admin/active-org/guardrails                    create (preset or blank)
GET    /v1/admin/active-org/guardrails/meta               rule types, entities, presets, limits, ruleset version [view]
GET|PUT|DELETE /v1/admin/active-org/guardrails/:id        PUT needs If-Match: version (409 on race)
POST   /v1/admin/active-org/guardrails/:id/default
GET    /v1/admin/active-org/guardrails/:id/history[/:v]  · /history/diff?from=&to=             [view]
POST   /v1/admin/active-org/guardrails/:id/revert
POST   /v1/admin/active-org/guardrails/test               sandbox: no upstream, no event, no charge [view]
POST   /v1/admin/active-org/guardrails/:id/eval           run bundled/uploaded corpora (later)  [view]
GET    /v1/admin/active-org/guardrails/bindings           [view]
PUT|DELETE /v1/admin/active-org/guardrails/bindings/:apiKeyId
GET    /v1/admin/active-org/guardrails/events[/stats|/export]                                   [view]
POST|DELETE /v1/admin/active-org/guardrails/events/:id/false-positive
GET|PUT /v1/admin/active-org/guardrail-settings           incl. POST …/cloak-key/rotate
GET    /v1/me/guardrails?api_key_id=                      member transparency: policy name + rule summary
```

**Platform** (content-free):

```
PATCH /v1/admin/organizations/:id/features            {"guardrails": bool, "guardrails_ml": bool}  (existing)
GET   /v1/admin/organizations/:id/guardrails/summary  counts by action/stage, default name, bound keys — no rules, no samples
GET   /v1/admin/guardrails/overview                   orgs enabled, counts, resolve errors, ruleset version
GET|PUT /v1/admin/config  GUARDRAILS_ENFORCEMENT       (existing adminconfig)
```

## 8. UI

### 8.1 tokamak-admin

- **Features list.** Add `guardrails` and `guardrails_ml` to `FEATURE_LABELS`
  (`components/admin/organization-admin.tsx:87`).
- **Organization sheet tab.** Add `"guardrails"` to `SHEET_TABS` (`routes/organizations.tsx:11`)
  and give it a `GuardrailsPanel` modelled on `capture-panel.tsx`. The panel shows the switch, the
  default policy name, the bound-key count, 7-day counts by action and resolve errors.
- **Platform page.** Add Platform → Guardrails to `ADMIN_NAV` (`admin-shell.tsx:124`). It holds the
  enforcement selector (with an AlertDialog), a cross-org overview, and the ruleset version.

### 8.2 tokamak-web

- **Navigation.** Add a `Guardrails` tab to `ORGANIZATION_SETTINGS_TABS`
  (`components/workspace/nav-model.tsx:31`) with `feature: "guardrails"` and the `org.guardrails.view`
  permission. The route is `routes/admin/organization/guardrails.tsx` with sub-tabs **Policies,
  Matches, Test, Settings**, kept in `validateSearch`.
- **Access gate.** Use the access state machine from `capture-settings-page.tsx`, and a
  `useGuardrailAccess` hook that fails closed against the **active organization**.
- **Presets.**

  | Preset | Rules |
  |---|---|
  | Coding-agent secrets | `secrets` mask, `stage: both` |
  | PII Shield | flag, then mask |
  | Customer data (cloak) | email, phone, card and IBAN cloaked; secrets masked |
  | PII Blocker (strict) | — |
  | PCI | cards blocked |
  | Vietnam PII | `vn_phone` and `vn_cccd` |
  | Brand keywords | — |
  | Size cap | — |

- **Policy editor.**
  - A rules table, and a rule drawer with an entity checklist, per-entity actions, custom entities
    and a regex list that shows compile errors inline.
  - A banner that suggests **flag first**.
  - History in a sheet with diff and revert.
- **Test.** The user pastes text or a full request body in any dialect, then sees highlighted
  matches, scores, the decision and the protected preview.
- **Matches.** Filters, CSV export and false-positive marking. Samples appear only when logging of
  matched content is on.
- **Settings.** Fail mode, logging of matched content, retention, scan budget and cloak-key rotation.
- **API keys.** A Guardrail select in key create and edit, and a badge on each key row.
- **Store.** `stores/guardrail-store.ts`: immutable, keyed by organization, invalidated when the
  active organization changes, and ignoring late responses for another organization.
  Use `@tokamak/ui` and `@tokamak/analytics` primitives.

### 8.3 Docs

- `tokamak-docs/content/docs/getting-started/guardrails.mdx` (customer guide)
- `tokamak-docs/content/docs/admin/guardrails.mdx` (operator guide)
- `tokamak-services/docs/reference/guardrails.md`
- The forwarding exceptions in `models.md#what-is-forwarded`
- The refusal code in the API reference
- `ARCHITECT.md`, `INDEX.md`, and an `AGENTS.md` product-scope bullet. That bullet states that
  guardrail events are never billing evidence or authorization, and that tags or headers never
  select a guardrail.
- A `THIRD_PARTY_NOTICES` entry for the vendored gitleaks rules and the Presidio-derived patterns.

## 9. Setting it up (target walkthrough)

1. **Platform admin.** Console → Organizations → *Acme* → Features → switch on **Guardrails**.
2. **Org admin.** Web → Organization → Settings → **Guardrails** → New → **Coding-agent secrets**
   (mask) and **PII Shield** (flag) → **Make default**. Clients change nothing.
3. **Test.** Run `AWS_SECRET_ACCESS_KEY=… email jane@acme.com`. The output is
   `AWS_SECRET_ACCESS_KEY=[AWS_SECRET_KEY] email jane@acme.com`, with a flag on the email.
4. **Watch Matches** for a week, mark false positives, then move PII to **cloak** for email and
   phone and **block** for cards.
5. **Per-key override.** API keys → *ci-agent* → Guardrail → **PII Blocker (strict)**.

```json
{
  "name": "acme-default", "enabled": true, "is_default": true,
  "rules": [
    {"id": "secrets", "type": "secrets", "stage": "both", "action": "mask"},
    {"id": "pii", "type": "pii", "stage": "both", "action": "cloak",
     "entities": ["email", "phone", "vn_phone", "credit_card", "iban", "us_ssn", "vn_cccd"],
     "entity_actions": {"credit_card": "block", "us_ssn": "block", "vn_cccd": "mask"},
     "custom": [{"name": "employee_id", "pattern": "\\bEMP-\\d{6}\\b", "mask_with": "[EMPLOYEE_ID]"}]},
    {"id": "rival", "type": "keyword", "stage": "both", "action": "flag", "words": ["acme-rival"], "whole_word": true}
  ]
}
```

## 10. Delivery

PRs are stacked. Each one carries its migrations, tests, regenerated swagger, manifests and docs.

| PR | Scope | Ships? |
|---|---|---|
| **G1** engine | `domain/guardrail` (extractors, prefilter, digit scanner, windows, validators, vendored gitleaks and Tokamak rules, overlap resolution, `ApplyEdits`), `domain/secretshapes` with capture moved onto it unchanged, fuzzing, benchmarks, **the p99 gate**, precision and recall on Gretel, SecretBench and the negative corpus | No |
| **G2** control plane | Migrations, permissions, feature keys, org and platform routes, gateway rows, sandbox, presets, audit, manifests | APIs only |
| **G3** input enforcement | `Forward` hook (including `count_tokens`), flag, mask and block, `guardrail_blocked` with goldens, capture and archive fed the protected body, response headers, events, metrics, kill switch, retention | **Yes**, per-org opt-in |
| **G4** UIs and docs | Web tab, API-key select, admin switch, tab and page, both RBAC stores, customer and operator guides | Yes |
| **G5** output stage | The SSE rewriter for three dialects: flag, mask, block with graceful termination, tool-call buffering, non-streaming hold | Yes |
| **G6** cloak | Stand-in generator, encrypted per-org key and rotation, input cloak, output restore (text and tool arguments), collision fallback | Yes |
| **G7** ML sidecar | `tokamak-guard` (Prompt Guard 2 for `prompt_injection` in shadow mode), feature `guardrails_ml`, segment cache, per-rule fail-open | Opt-in |
| **Later** | `content_safety` (Qwen3Guard), `pii_ner` (GLiNER or privacy-filter), `llm_judge`, `webhook`, team scope, platform baseline, eval corpora UI, a tool-call firewall plane (OrcaRouter Firewall, LlamaFirewall, Invariant ideas) | — |

**Why this order.** G1–G4 ship the highest-value case (secrets and PII on input) with no response
transformation and no new infrastructure. G5 does what no surveyed gateway does well, on top of the
streaming code Tokamak already owns. G6 makes PII protection usable for agents, so the model can
still write the email or fixture. ML waits until deterministic coverage and the shadow-mode tooling
exist to calibrate it.

## 11. Verification

**Engine (G1).**

- Detector precision on negatives: Luhn, mod-97, IIN, SSN ranges, CCCD provinces, phones against
  versions, timestamps and SHAs.
- Golden byte-preservation tests in the style of `body_rewrite_test.go`.
- Multibyte text (Vietnamese, CJK) with offsets checked in bytes.
- Overlapping matches.
- Thinking blocks and signatures untouched.
- `go test -fuzz` on every extractor.
- Benchmarks enforcing the p99 gate.
- A test that fails if the vendored ruleset changes without a version bump.

**Handler (G3, G5, G6).**

- A block takes no reservation and writes no `token_usage` row.
- Protected bytes reach the upstream, the archive and **capture**.
- BYOK and Claude Pool retries send the protected bytes.
- `count_tokens` is screened.
- A disabled binding means no policy at all.
- `flag_only` downgrades enforcing actions.
- Fail-closed returns 503, distinct from a content refusal.
- SSE edge cases: split UTF-8, matches spanning chunks, keep-alives, multiple choices, interleaved
  tool blocks, `[DONE]` ordering, termination events per dialect.
- Usage is still settled after an output block.
- Cloak works across turns (determinism) and survives a rotation.

**Boundaries.**

- An inference key is refused on management routes.
- Org A cannot read org B's data.
- The platform summary contains no rules and no samples.
- Tags and headers cannot change a policy.

**DB.** Migrations run up and down on Postgres. The partial unique indexes hold.

**Frontends.**

```
pnpm --filter @tokamak/web exec tsc -b && pnpm --filter @tokamak/web test
pnpm --filter @tokamak/admin exec tsc -b && pnpm --filter @tokamak/admin test
```

**Live.** Browser QA on the local stack, then a real Claude Code and a real Codex session through a
mask-and-cloak policy. Confirm three things: the session is not bricked, prompt caching still hits,
and restored values land in the files the agent writes.

## 12. Decisions for the owner

| # | Question | Recommendation |
|---|---|---|
| D1 | `mask` and `cloak` rewrite the request, and `cloak` also rewrites the response, against the faithful-router rule | **Allow both as documented, opt-in exceptions** that touch only matched string values. Without them the feature is detection and blocking only, which is little help for agent traffic |
| D2 | Block status | **400 `invalid_request_error` / `guardrail_blocked`**, which is not retried. Never 200 and never non-standard codes |
| D3 | Charging after an output block | **Charge the evidenced usage.** The provider did the work and billed Tokamak (or the org, on BYOK). Label it `blocked_output` |
| D4 | `block` and agent history | **Default to scanning the whole request.** That is secure: a latest-turn-only default could be bypassed by putting content in fabricated history. Coding-agent presets use `mask` or `cloak`, which do not brick sessions. Offer `block_scope: latest_turn` per rule, documented as a usability trade-off |
| D5 | Default failure mode | **Fail open** with metrics. `closed` returns 503, distinct from a refusal. ML rules set `fail_open` per rule |
| D6 | Platform view of org rules | **No.** The platform sees counts and names only |
| D7 | Logging matched content | **Off by default and not retroactive.** When on, keep ≤256 characters with secrets redacted |
| D8 | Platform baseline policy | **Later.** It needs a customer-facing notice before it rewrites an org's traffic |
| D9 | NER for names and addresses | **Sidecar, opt-in (`guardrails_ml`).** Never on the hot path |
| D10 | Vendor the gitleaks rules (MIT) rather than import the library | **Vendor them as data** with attribution and a pinned commit. Never trufflehog (AGPL) or secrets-patterns-db (share-alike) |
| D11 | Prompt Guard 2 is under the Llama 4 Community license (attribution, 700M-MAU clause) | **Get legal sign-off before G7.** The fallback is the Apache-licensed ProtectAI v2 (English only, archived) |
| D12 | Cloak secret custody | A per-org key, envelope-encrypted like the Claude Pool cipher, rotatable and never returned |

## 13. Risks

- **False positives on code.** Hex as card numbers, versions as phone numbers, UUIDs and SHAs as
  secrets. Mitigations: validators, context scoring, gitleaks allowlists and stopwords, the negative
  corpus, flag-first presets, and false-positive marking.
- **Latency on large agent bodies.** The design itself is the mitigation (prefilter, windows, digit
  scanner, scan budget, compiled-policy cache), and the G1 benchmark is a hard gate.
- **Streaming rewriter complexity.** It is the riskiest code here. It is isolated behind
  `OutputPlan`, so orgs without output rules keep today's byte-for-byte path. It needs heavy
  fixture tests and a fuzz test per dialect.
- **Cloak correctness.** A wrong restore corrupts agent output. Mitigations: deterministic mapping,
  collision fallback to mask, the bounded map, no restore inside thinking, and secrets never cloaked.
- **30 s policy lag** after an edit, documented as it is for capture.
- **Overclaiming.** This is best-effort pattern detection. Make no HIPAA, PCI or GDPR compliance
  claims, and name presets for their patterns.
- **Ruleset maintenance.** gitleaks is in security-fixes-only mode. Track betterleaks and refresh the
  vendored rules each quarter.

## Sources

**OrcaRouter:** [guardrails](https://docs.orcarouter.ai/features/guardrails) ·
[security overview](https://docs.orcarouter.ai/security/guardrails/overview) ·
[redaction](https://docs.orcarouter.ai/privacy/redaction.md) ·
[data cloaking](https://docs.orcarouter.ai/data-protection/data-cloaking.md) ·
[sensitive data detection](https://docs.orcarouter.ai/privacy/sensitive-data-detection.md) ·
[firewall](https://docs.orcarouter.ai/features/firewall.md) ·
[route PHI](https://docs.orcarouter.ai/privacy/recipes/route-phi.md)

**Hosted gateways:**
[OpenRouter](https://openrouter.ai/docs/guides/features/guardrails) ·
[Portkey PII](https://portkey.ai/docs/product/guardrails/pii-redaction) ·
[Cloudflare guardrails](https://developers.cloudflare.com/ai-gateway/features/guardrails/usage-considerations/) ·
[Cloudflare DLP](https://developers.cloudflare.com/ai-gateway/features/dlp/)

**Open-source gateways:**
[new-api](https://github.com/QuantumNous/new-api) ·
[Higress](https://github.com/higress-group/higress) ·
[Portkey gateway](https://github.com/Portkey-AI/gateway) ·
[LiteLLM](https://github.com/BerriAI/litellm) ([policies](https://docs.litellm.ai/docs/proxy/guardrails/guardrail_policies)) ·
[Bifrost](https://github.com/maximhq/bifrost) ([guardrails](https://docs.getbifrost.ai/enterprise/guardrails)) ·
[Envoy AI Gateway PR #2696](https://github.com/theagentrouter/agent-router/pull/2696) ·
[Kong ai-prompt-guard](https://github.com/Kong/kong/blob/master/kong/plugins/ai-prompt-guard/schema.lua) ·
[APISIX ai-aws-content-moderation](https://apisix.apache.org/docs/apisix/plugins/ai-aws-content-moderation/)

**Detection libraries:**
[gitleaks](https://github.com/gitleaks/gitleaks) ·
[betterleaks](https://github.com/betterleaks/betterleaks) ·
[trufflehog](https://github.com/trufflesecurity/trufflehog) ·
[detect-secrets](https://github.com/Yelp/detect-secrets) ·
[Presidio](https://github.com/data-privacy-stack/presidio) ·
[ferret-scan](https://github.com/awslabs/ferret-scan) ·
[privacy-filter (Go)](https://github.com/packyme/privacy-filter) ·
[phonenumbers v2](https://github.com/nyaruka/phonenumbers) ·
[aho-corasick](https://github.com/petar-dambovaliev/aho-corasick) ·
[go-re2](https://github.com/wasilibs/go-re2) ·
[coregex](https://github.com/coregx/coregex)

**Models and frameworks:**
[Prompt Guard 2](https://huggingface.co/meta-llama/Llama-Prompt-Guard-2-86M) ·
[ProtectAI v2](https://huggingface.co/protectai/deberta-v3-base-prompt-injection-v2) ·
[Qwen3Guard](https://github.com/QwenLM/Qwen3Guard) ·
[gpt-oss-safeguard](https://huggingface.co/openai/gpt-oss-safeguard-20b) ·
[Granite Guardian](https://huggingface.co/ibm-granite/granite-guardian-3.3-8b) ·
[GLiNER-PII](https://huggingface.co/knowledgator/gliner-pii-small-v1.0) ·
[openai/privacy-filter](https://huggingface.co/openai/privacy-filter) ·
[NeMo Guardrails](https://github.com/NVIDIA-NeMo/Guardrails) ·
[Guardrails AI](https://github.com/guardrails-ai/guardrails) ·
[LLM Guard](https://github.com/protectai/llm-guard) ·
[LlamaFirewall](https://github.com/meta-llama/PurpleLlama/tree/main/LlamaFirewall) ·
[Invariant](https://github.com/invariantlabs-ai/invariant) ·
[Spotlighting](https://arxiv.org/abs/2403.14720) ·
[OWASP LLM Top 10 2025](https://genai.owasp.org/llm-top-10/)

**Datasets:**
[Gretel PII](https://huggingface.co/datasets/gretelai/gretel-pii-masking-en-v1) ·
[SecretBench](https://github.com/setu1421/SecretBench)
