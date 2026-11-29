#!/usr/bin/env python3
"""sync-model-pricing.py - reprice models from the OpenRouter catalog.

    scripts/ops/sync-model-pricing.py report                     # default: show the diff
    scripts/ops/sync-model-pricing.py apply                      # dry run: list the writes
    scripts/ops/sync-model-pricing.py apply  --confirm           # write sell prices (catalog admin API)
    scripts/ops/sync-model-pricing.py sql --with-limits > l.sql  # token limits only, apply by hand

WHAT THIS IS FOR. Every live row in tokamak_core.provider_models currently
carries pricing '{"lines": null}'. Nothing prices them: migration 000032 seeded
by model_public_id ('gpt-4o', 'claude-3-opus', ...) and the rows that exist today
are the Jan Router set ('anthropic/claude-opus-5', 'openai/gpt-5.6-sol', ...), so
not one UPDATE matched. A null-priced row is not a free model - it is a model the
cost calculator reports as Completeness "unknown", which is a different and worse
thing than a wrong price.

THE UNIT IS MICRO-USD PER 1K TOKENS, and getting it wrong is a 1000x billing
error, so it is spelled out here once. domain/routingcost/quote.go computes
per-1K units as amount * count * 1e-6 * 1e-3 USD. OpenRouter publishes USD PER
TOKEN. Therefore:

    amount_micro_usd = openrouter_usd_per_token * 1e9
    ($3/1M = 0.000003/token -> 3000 micro-USD/1K, matching 000032's Sonnet rows.)

The flat units (per_image, per_web_search, per_request) are NOT shifted by -3 in
quote.go - they are micro-USD per occurrence - so they scale by 1e6 instead.
That asymmetry is the single most likely thing to get wrong here; the two
converters below are deliberately separate functions for that reason.

WHAT IS EMITTED, AND WHAT IS DELIBERATELY NOT.

  emitted  per_1k_prompt_tokens          <- openrouter prompt
  emitted  per_1k_completion_tokens      <- openrouter completion
  emitted  per_1k_cache_read_tokens      <- openrouter input_cache_read
  emitted  per_1k_cache_creation_tokens  <- openrouter input_cache_write
  opt-in   per_image                     <- image_output x --image-tokens N
  opt-in   per_web_search                <- openrouter web_search  (--web-search)
  never    per_internal_reasoning        <- unit-semantics mismatch, see below

per_web_search is opt-in because it is not only a price. creditgate Ticket.
PricedWebSearches() returns 0 - meaning UNBOUNDED - when the model has no
per_web_search line, and the configured cap (default 5) once it has one. Adding
the line therefore starts both reserving credit for searches and capping them on
every search-enabled request against that model. That is a traffic-shaping
change and it should be made deliberately, not as a side effect of a repricing.

per_internal_reasoning is never emitted. OpenRouter's internal_reasoning is
priced per TOKEN, but quote.go treats tokamak's per_internal_reasoning as a flat
per-occurrence charge (no -3 shift). Copying the number across would misprice it
by 1000x, and billingceiling explicitly treats the unit's absence as "this model
has no such fee" rather than as a gap. Leave it absent.

per_image is opt-in for a unit reason, not a policy one. OpenRouter prices image
output PER OUTPUT TOKEN under `image_output`; it has no flat per-image rate.
gemini-3-pro-image is the proof - it lists `image_output` 0.00012 next to `image`
0.000002, and that second number is exactly its prompt rate, i.e. the per-INPUT-
token charge for an attached image. tokamak's per_image is flat per generated
image (quote.go does not shift it by -3). Copying image_output straight across
would therefore under-bill by roughly the token count of an image - about 1000x.
Converting needs a tokens-per-image assumption, which depends on the resolution
requested, so it is supplied explicitly with --image-tokens N or not at all.

That matters because billingceiling.missingRequiredUnits requires per_image OR
per_request for DialectImages: an image model left without one has an incomplete
ceiling. The fix is to choose the tokens-per-image number deliberately, not to
let this script guess it.

Anthropic's 5-minute cache write (`input_cache_write`) is the one mapped to
per_1k_cache_creation_tokens. `input_cache_write_1h` is the 1-hour-TTL variant
and tokamak has only one cache-creation unit, so the default TTL is the right
one to carry.

--margin applies a multiplier to every line, for running a markup over provider
cost; it defaults to 1.0 (pass-through).

CONTEXT LIMITS (--with-limits). provider_models.token_limits is a separate
column from pricing and is NULL for every live row, so the gate has no idea how
large a prompt these models can take. billingceiling treats ContextLength 0 as
"undeclared" and clampInputToContext then applies no cap at all, so the
InputSafetyBasisPoints margin inflates the prompt estimate with nothing bounding
it. That direction is safe - it over-reserves credit rather than under-billing -
but the over-reservation is exactly what the clamp exists to prevent.

creditgate/units.go reads provider_models.TokenLimits first and falls back to
model_catalogs.ContextLength, so writing token_limits covers both the prompt cap
and the completion cap in one column; the catalog's context_length is the
vendor-level fact and is left alone here. context_length is taken as the min of
OpenRouter's model-level and top_provider values so the ceiling never claims more
context than the serving provider will actually accept.

WHERE PRICES ARE WRITTEN. Sell prices are versioned per model in the
catalog admin API (/v1/admin/models/manage). `apply` appends a version with a
reason (--reason) instead of editing provider_models.pricing, which the
provider-model PATCH no longer changes (409). It writes ONE OVERRIDE PER
OFFERING it prices, never a model's default sell price. Every write is
conditional on the version of exactly the offering it reprices, so no write
can move an offering the run did not read and report: a default write is
conditional only on the default's version, and an offering that starts to
inherit it after the run read the model (an override closed, an offering
mapped onto the model) would be repriced behind the report. A model's default
is an administrator's decision, made in the console.

EACH OFFERING IS PRICED AS THE UPSTREAM MODEL IT FORWARDS TO. Its
tariff and token limits come from the listing's upstream_model_key (the key
of provider_original_model_id, the upstream id requests are sent to), not
from model_public_id, the public name it is routed under: an offering of
model A remapped to upstream model B is priced as B. Every write carries
expected_upstream_model_id, the provider_original_model_id the listing
showed, and the server refuses it with 409 once the offering forwards to
another upstream id (a remap committed after the listing), so a price or
limits computed for one upstream model never land on another. That 409 is
skipped as "changed concurrently", like a stale version. A listing row that
names no upstream id or key (a server older than this check) is reported
and the run exits 1 before writing anything.

Each row is resolved to its model through the provider model's own link
(model_catalog_id in the provider-model listing), never by searching for its
routing key. A row with NO model (an unlinked offering, such as a routing
name the backfill left unlinked) is priced through the guarded
PUT /offerings/{offering_id}/price, with the numeric offering_id and the
legacy price from the listing as expected_price; a price that changed since
the listing is the same stale-version 409 as a sell price write. A row whose
model or offering the catalog admin API does not return, or an unlinked row
the listing gives no offering_id, is reported and the run exits 1 before
writing anything.

An offering that already sells at the computed price AND whose legacy billing
lines (provider_models.pricing, what a request is charged) equal it is
skipped, so a re-run writes nothing new; one whose resolved sell price matches
but whose legacy lines bill another rate gets an override. Whether an offering has an
open override and its price in effect come from one read,
GET /models/{id}/prices. An OPEN OVERRIDE IS NEVER REPLACED, whoever wrote it
(an administrator, the backfill or an earlier run of this script): no
provenance is inferred from a version's reason. Such an offering is listed
as "skipped (open override)"; to reprice it, close or change the override in
the console. Every override this script writes is conditional on no override
being open (expected_open_version_id 0), so one opened after the read is a
stale-version 409, skipped as "changed concurrently". With
--with-limits, token_limits go through the same API, one offering at a time.

Until the platform prices from offerings, the server also records each written
sell price as the offering's legacy cost, as the single pricing column did
before. --margin therefore applies to that cost as well.

PROPAGATION. No restart is needed. The catalog admin API invalidates the pricing
caches after each write commits; other replicas follow within the 5-minute TTL.

SAFETY. report and sql touch nothing. apply without --confirm only reads (it
resolves each row to its model and offering) and lists the writes it would make.
With --confirm it writes one version at a time and stops on the first non-2xx,
exiting 1 with the API's message. The one exception is a sell price write that
lost a race: each is conditional on the state it read (an override's
expected_open_version_id, an unlinked offering's expected_price), and the 409
carrying that conflict's error code is skipped as "changed concurrently". Any other 409, such as the refusal of a
price that would leave a model key routed to an unbillable offering, stops the
run like any failure. A partial run is safe to re-run: what already matches is
skipped.

`sql` emits token_limits only. A SQL write to provider_models.pricing would
bypass the price versions and be overwritten by the next catalog write, so the
SQL path no longer prices anything.
"""

from __future__ import annotations

import argparse
import json
import os
import ssl
import sys
import urllib.error
import urllib.parse
import urllib.request
from decimal import Decimal, ROUND_HALF_UP

OPENROUTER_MODELS_URL = "https://openrouter.ai/api/v1/models"
DEFAULT_API_BASE = "https://admin.tokamak.sh"

# admin.tokamak.sh sits behind Cloudflare, which bans the default
# "Python-urllib/3.x" agent outright (error 1010, browser_signature_banned) before
# the request ever reaches core. The token is fine; the agent string is not. Send
# a normal browser agent so the admin API is reachable at all.
USER_AGENT = ("Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 "
              "(KHTML, like Gecko) Chrome/152.0.0.0 Safari/537.36")

# Per-token rates: USD/token -> micro-USD per 1000 tokens.
PER_TOKEN_SCALE = Decimal(10) ** 9
# Flat rates: USD/occurrence -> micro-USD per occurrence.
PER_UNIT_SCALE = Decimal(10) ** 6

TOKEN_UNITS = [
    ("per_1k_prompt_tokens", "prompt"),
    ("per_1k_completion_tokens", "completion"),
    ("per_1k_cache_creation_tokens", "input_cache_write"),
    ("per_1k_cache_read_tokens", "input_cache_read"),
]

# Tokamak model_public_id -> OpenRouter model id.
#
# Only the pairs a rule cannot derive live here. The normaliser below already
# handles the mechanical cases: dotted versions written with dashes
# ('claude-opus-4-6' -> 'claude-opus-4.6'), trailing release dates
# ('claude-sonnet-4-5-20250929' -> 'claude-sonnet-4.5'), the reasoning-effort
# suffixes tokamak appends to one upstream model ('-low', '-high', '-medium'),
# and OpenRouter's '-preview' suffix.
#
# A value of None means "no OpenRouter equivalent" - the model is skipped and
# reported, never guessed at. Guessing a sibling model's price here would be
# indistinguishable from a correct row once it is in the database.
EXPLICIT_MAP = {
    # Retired Anthropic models: OpenRouter has dropped the listings, so there is
    # no live rate to copy. Anthropic's own published rates are in the fallback
    # table below rather than being invented here.
    "anthropic/claude-3-5-haiku-20241022": None,
    "anthropic/claude-3-7-sonnet-20250219": None,
    # Thinking variants bill at the parent model's token rates.
    "anthropic/claude-opus-4-6-thinking": "anthropic/claude-opus-4.6",
    # Internal routing aliases with no upstream listing.
    "codex-auto-review": None,
    "google/gemini-pro-agent": None,
    "openai/gpt-image-2": None,
}

# Rates Anthropic/OpenAI publish but OpenRouter no longer lists, in USD per 1M
# tokens as (prompt, completion). Cache lines are derived with the Anthropic
# multipliers the schema already uses: creation = 1.25x prompt, read =
# 0.10x prompt. Kept separate from EXPLICIT_MAP so it is obvious which numbers
# came from a live feed and which are pinned here by hand.
FALLBACK_USD_PER_M = {
    "anthropic/claude-3-5-haiku-20241022": (Decimal("0.80"), Decimal("4.00")),
    "anthropic/claude-3-7-sonnet-20250219": (Decimal("3.00"), Decimal("15.00")),
}

IMAGE_MODEL_HINTS = ("-image", "image-")


def log(msg: str) -> None:
    print(msg, file=sys.stderr)


def fetch_json(url: str, token: str | None = None, method: str = "GET",
               payload: dict | None = None, insecure: bool = False) -> tuple[int, dict]:
    data = json.dumps(payload).encode() if payload is not None else None
    req = urllib.request.Request(url, data=data, method=method)
    req.add_header("accept", "application/json")
    req.add_header("user-agent", USER_AGENT)
    if data is not None:
        req.add_header("content-type", "application/json")
    if token:
        req.add_header("authorization", f"Bearer {token}")
    ctx = ssl._create_unverified_context() if insecure else None
    try:
        with urllib.request.urlopen(req, timeout=60, context=ctx) as resp:
            body = resp.read().decode()
            return resp.status, (json.loads(body) if body.strip() else {})
    except urllib.error.HTTPError as exc:
        body = exc.read().decode(errors="replace")
        try:
            parsed = json.loads(body)
        except json.JSONDecodeError:
            parsed = {"raw": body[:500]}
        return exc.code, parsed


def normalise(model_public_id: str) -> list[str]:
    """Candidate OpenRouter ids for a tokamak model id, best guess first."""
    base = model_public_id.strip()
    cands: list[str] = [base]

    # 'anthropic/claude-opus-4-6' -> 'anthropic/claude-opus-4.6'; also strips a
    # trailing release date, which OpenRouter does not carry.
    if "/" in base:
        vendor, name = base.split("/", 1)
    else:
        vendor, name = "", base

    parts = name.split("-")
    # Drop a trailing 8-digit release date.
    if parts and len(parts[-1]) == 8 and parts[-1].isdigit():
        parts = parts[:-1]
    # Drop reasoning-effort / variant suffixes tokamak appends locally.
    while parts and parts[-1] in ("low", "medium", "high", "thinking", "minimal"):
        parts = parts[:-1]

    # Rejoin trailing numeric segments with dots: ['claude','opus','4','6'] ->
    # 'claude-opus-4.6'.
    rebuilt: list[str] = []
    for part in parts:
        if rebuilt and part.isdigit() and rebuilt[-1][-1].isdigit():
            rebuilt[-1] = f"{rebuilt[-1]}.{part}"
        else:
            rebuilt.append(part)
    stem = "-".join(rebuilt)

    for name_variant in (stem, name):
        full = f"{vendor}/{name_variant}" if vendor else name_variant
        for variant in (full, f"{full}-preview"):
            if variant not in cands:
                cands.append(variant)
    return cands


def resolve(model_public_id: str, catalog: dict) -> tuple[str | None, str]:
    """Return (openrouter_id, how) - how is 'explicit', 'exact', 'derived' or ''."""
    if model_public_id in EXPLICIT_MAP:
        target = EXPLICIT_MAP[model_public_id]
        if target is None:
            return None, "unmapped"
        return (target, "explicit") if target in catalog else (None, "explicit-missing")

    cands = normalise(model_public_id)
    if cands and cands[0] in catalog:
        return cands[0], "exact"
    for cand in cands[1:]:
        if cand in catalog:
            return cand, "derived"
    return None, "unmapped"


def micro_per_1k(usd_per_token: str | float, margin: Decimal) -> int | None:
    """USD/token -> micro-USD per 1K tokens, never silently collapsing to free."""
    try:
        raw = Decimal(str(usd_per_token))
    except Exception:
        return None
    if raw < 0:
        return None
    value = raw * PER_TOKEN_SCALE * margin
    rounded = int(value.quantize(Decimal("1"), rounding=ROUND_HALF_UP))
    # A nonzero rate that rounds to zero would be billed as free. Floor it at the
    # smallest representable amount instead; the report flags every such line.
    if rounded == 0 and value > 0:
        return 1
    return rounded


def micro_per_unit(usd: str | float, margin: Decimal) -> int | None:
    """USD/occurrence -> micro-USD per occurrence (per_image, per_web_search)."""
    try:
        raw = Decimal(str(usd))
    except Exception:
        return None
    if raw < 0:
        return None
    value = raw * PER_UNIT_SCALE * margin
    rounded = int(value.quantize(Decimal("1"), rounding=ROUND_HALF_UP))
    if rounded == 0 and value > 0:
        return 1
    return rounded


def is_image_model(row: dict) -> bool:
    mid = row.get("model_public_id", "")
    if any(h in mid for h in IMAGE_MODEL_HINTS):
        return True
    return bool(row.get("supports_images")) and "image" in mid


def build_limits(or_model: dict | None) -> dict | None:
    """OpenRouter context/output caps -> tokamak TokenLimits, or None."""
    if not or_model:
        return None
    top = or_model.get("top_provider") or {}
    ctxs = [c for c in (or_model.get("context_length"), top.get("context_length"))
            if isinstance(c, int) and c > 0]
    if not ctxs:
        return None
    # The smaller of the two: the serving provider may accept less than the model
    # advertises, and the clamp must never permit more than it will take.
    limits = {"context_length": min(ctxs)}
    mx = top.get("max_completion_tokens")
    limits["max_completion_tokens"] = mx if isinstance(mx, int) and mx > 0 else 0
    return limits


def outputs_images(or_model: dict | None) -> bool:
    if not or_model:
        return False
    arch = or_model.get("architecture") or {}
    return "image" in (arch.get("output_modalities") or [])


def build_lines(row: dict, or_model: dict | None, margin: Decimal,
                want_web_search: bool, image_tokens: int = 0) -> tuple[list[dict], list[str]]:
    notes: list[str] = []
    lines: list[dict] = []
    mid = row["model_public_id"]

    if or_model is None:
        fallback = FALLBACK_USD_PER_M.get(mid)
        if not fallback:
            return [], ["no OpenRouter listing and no pinned fallback"]
        prompt_m, completion_m = fallback
        # USD per 1M -> micro-USD per 1K is a factor of 1000.
        p = int((prompt_m * 1000 * margin).quantize(Decimal("1"), rounding=ROUND_HALF_UP))
        c = int((completion_m * 1000 * margin).quantize(Decimal("1"), rounding=ROUND_HALF_UP))
        lines = [
            {"unit": "per_1k_prompt_tokens", "amount_micro_usd": p, "currency": "USD"},
            {"unit": "per_1k_completion_tokens", "amount_micro_usd": c, "currency": "USD"},
            {"unit": "per_1k_cache_creation_tokens",
             "amount_micro_usd": int((Decimal(p) * Decimal("1.25")).quantize(Decimal("1"), rounding=ROUND_HALF_UP)),
             "currency": "USD"},
            {"unit": "per_1k_cache_read_tokens",
             "amount_micro_usd": int((Decimal(p) * Decimal("0.10")).quantize(Decimal("1"), rounding=ROUND_HALF_UP)),
             "currency": "USD"},
        ]
        notes.append("pinned fallback rate (not from OpenRouter)")
        return lines, notes

    pricing = or_model.get("pricing") or {}
    if "overrides" in pricing:
        # Time-of-day or long-context tiers. The base rate is the one billed for
        # ordinary traffic; a tiered ceiling has no representation in
        # Pricing.Lines, so the base is taken and the divergence is reported.
        notes.append("upstream has tiered overrides; base rate used")

    for unit, or_key in TOKEN_UNITS:
        if or_key not in pricing:
            continue
        amount = micro_per_1k(pricing[or_key], margin)
        if amount is None:
            continue
        lines.append({"unit": unit, "amount_micro_usd": amount, "currency": "USD"})

    if outputs_images(or_model) or is_image_model(row):
        rate = pricing.get("image_output")
        if rate is None:
            notes.append("outputs images but upstream lists no image_output rate")
        elif image_tokens:
            amount = micro_per_unit(Decimal(str(rate)) * Decimal(image_tokens), margin)
            if amount is not None:
                lines.append({"unit": "per_image", "amount_micro_usd": amount, "currency": "USD"})
                notes.append(f"per_image = {image_tokens} output tokens x ${rate}/token (assumed)")
        else:
            notes.append(f"outputs images: upstream charges ${rate} per OUTPUT TOKEN, not "
                         "per image - pass --image-tokens N to derive a flat per_image line")

    if want_web_search and "web_search" in pricing:
        amount = micro_per_unit(pricing["web_search"], margin)
        if amount is not None:
            lines.append({"unit": "per_web_search", "amount_micro_usd": amount, "currency": "USD"})

    # quote.go marks a Pricing with a duplicated unit as Completeness "unknown",
    # which silently disables costing for the model. Refuse to emit one.
    seen = [l["unit"] for l in lines]
    if len(seen) != len(set(seen)):
        return [], ["INTERNAL: duplicate units computed, refusing"]

    if not any(l["unit"] == "per_1k_prompt_tokens" for l in lines) and not is_image_model(row):
        notes.append("no prompt rate upstream")
    return lines, notes


def usd_per_m(amount_micro_usd: int) -> str:
    """Render a micro-USD-per-1K rate the way humans quote it: USD per 1M."""
    return f"${Decimal(amount_micro_usd) / 1000:,.4f}"


def load_current(args) -> list[dict]:
    if args.models_file:
        with open(args.models_file) as fh:
            return json.load(fh).get("data", [])
    token = read_token(args)
    rows: list[dict] = []
    offset = 0
    while True:
        url = f"{args.api_base}/v1/admin/models/provider-models?limit=100&offset={offset}"
        status, body = fetch_json(url, token=token, insecure=args.insecure)
        if status != 200:
            log(f"error: listing provider models failed with HTTP {status}: {body}")
            sys.exit(1)
        page = body.get("data", [])
        rows.extend(page)
        if len(page) < 100:
            break
        offset += 100
    return rows


def read_token(args) -> str:
    if args.token_file:
        with open(args.token_file) as fh:
            return fh.read().strip()
    token = os.environ.get("TOKAMAK_ADMIN_TOKEN", "").strip()
    if not token:
        log("error: no admin token. Pass --token-file or set TOKAMAK_ADMIN_TOKEN.")
        sys.exit(1)
    return token


def plan(args) -> list[dict]:
    if args.openrouter_file:
        with open(args.openrouter_file) as fh:
            or_data = json.load(fh)["data"]
    else:
        status, body = fetch_json(OPENROUTER_MODELS_URL, insecure=args.insecure)
        if status != 200:
            log(f"error: OpenRouter catalog fetch failed with HTTP {status}")
            sys.exit(1)
        or_data = body["data"]
    catalog = {m["id"]: m for m in or_data}

    rows = load_current(args)
    if args.only:
        wanted = set(args.only.split(","))
        rows = [r for r in rows if r["model_public_id"] in wanted]

    margin = Decimal(str(args.margin))
    out: list[dict] = []
    for row in sorted(rows, key=lambda r: r["model_public_id"]):
        # The offering is priced as the upstream model it forwards to: an
        # offering of model A remapped to upstream model B bills B's tokens.
        # upstream_model_key is that model's key in the form model_public_id
        # takes (the server's NormalizeModelKey), so the same rules resolve
        # it; it equals model_public_id unless the offering was remapped.
        priced_as = row.get("upstream_model_key") or row["model_public_id"]
        or_id, how = resolve(priced_as, catalog)
        or_model = catalog.get(or_id) if or_id else None
        lines, notes = build_lines(dict(row, model_public_id=priced_as), or_model, margin,
                                   args.web_search, args.image_tokens)
        if priced_as != row["model_public_id"]:
            notes.append(f"remapped: priced as its upstream model {priced_as}")
        current = ((row.get("pricing") or {}).get("lines")) or []
        limits = build_limits(or_model) if args.with_limits else None
        current_limits = row.get("token_limits") or None
        if args.with_limits and limits is None and or_model is not None:
            notes.append("no upstream context length")
        out.append({
            # The row's numeric id, which /manage/offerings/:offeringId takes.
            "offering_id": row.get("offering_id"),
            "limits": limits,
            "current_limits": current_limits,
            # The admin listing returns the pmdl_ public id as `id`.
            "public_id": row["id"],
            "model_public_id": row["model_public_id"],
            # The upstream id the offering forwards to, which every write is
            # conditional on (expected_upstream_model_id), and its key, which
            # the tariff was resolved from. None when the listing omits them.
            "upstream_model_id": row.get("provider_original_model_id"),
            "upstream_model_key": row.get("upstream_model_key"),
            # The owning catalog model's public id (the provider model's link).
            "catalog_public_id": row.get("model_catalog_id"),
            "openrouter_id": or_id,
            "match": how,
            "current": current,
            "lines": lines,
            "notes": notes,
            "changed": lines != current or (limits is not None and limits != current_limits),
        })
    return out


def cmd_report(args) -> int:
    entries = plan(args)
    priced = [e for e in entries if e["lines"]]
    skipped = [e for e in entries if not e["lines"]]

    print(f"{'MODEL':46} {'MATCH':9} {'IN $/1M':>11} {'OUT $/1M':>11}  {'CACHE W/R $/1M':>22}")
    print("-" * 110)
    for e in priced:
        by = {l["unit"]: l["amount_micro_usd"] for l in e["lines"]}
        cw = by.get("per_1k_cache_creation_tokens")
        cr = by.get("per_1k_cache_read_tokens")
        cache = f"{usd_per_m(cw) if cw is not None else '-':>10} / {usd_per_m(cr) if cr is not None else '-':>9}"
        print(f"{e['model_public_id']:46} {e['match']:9} "
              f"{usd_per_m(by.get('per_1k_prompt_tokens', 0)):>11} "
              f"{usd_per_m(by.get('per_1k_completion_tokens', 0)):>11}  {cache:>22}")
        for extra in ("per_image", "per_web_search"):
            if extra in by:
                print(f"{'':46} {'':9} {extra} = ${Decimal(by[extra]) / 1000000:,.4f} per unit")
        if e.get("limits"):
            was = e.get("current_limits") or "unset"
            print(f"{'':46} {'':9} context={e['limits']['context_length']:,} "
                  f"max_out={e['limits']['max_completion_tokens']:,} (was {was})")
        for note in e["notes"]:
            print(f"{'':46} note: {note}")

    if skipped:
        print("\nSKIPPED (left untouched, no price invented):")
        for e in skipped:
            reason = "; ".join(e["notes"]) or e["match"]
            print(f"  {e['model_public_id']:46} {reason}")

    changed = [e for e in priced if e["changed"]]
    print(f"\n{len(entries)} models; {len(priced)} priced, {len(skipped)} skipped, "
          f"{len(changed)} would change. margin={args.margin} "
          f"web_search={'on' if args.web_search else 'off'}")
    return 0


def cmd_sql(args) -> int:
    if not args.with_limits:
        log("sql emits token_limits only: pass --with-limits. Prices go through `apply` "
            "(versioned sell prices, see the header).")
        return 2
    entries = [e for e in plan(args) if e.get("limits") and e["limits"] != e.get("current_limits")]
    schema = args.schema
    print("-- Generated by scripts/ops/sync-model-pricing.py - review before running.")
    print("-- token_limits only; prices are written through the catalog admin API (`apply`).")
    print("-- Each UPDATE matches the upstream id its limits were computed for, so an")
    print("-- offering remapped since this was generated is left as it is (UPDATE 0).")
    print("BEGIN;")
    for e in entries:
        if not e.get("upstream_model_id"):
            # Without the upstream id the limits were computed for, the UPDATE
            # could not be conditional on it.
            log(f"skip {e['model_public_id']} ({e['public_id']}): the listing does not name the upstream "
                "model it forwards to (provider_original_model_id)")
            continue
        lim = sql_literal(json.dumps(e["limits"], separators=(",", ":")))
        print(f"\n-- {e['model_public_id']}  <-  {e['openrouter_id']} ({e['match']})")
        print(f"UPDATE {schema}.provider_models SET token_limits = {lim}::jsonb, updated_at = now()")
        print(f" WHERE public_id = {sql_literal(e['public_id'])}"
              f" AND provider_original_model_id = {sql_literal(e['upstream_model_id'])}"
              " AND deleted_at IS NULL;")
    # Verification runs INSIDE the transaction, before COMMIT: with
    # ON_ERROR_STOP=1 a failure here aborts and nothing is written.
    print("\n-- Verify before COMMIT. Abort (\\q or ROLLBACK) if these are not what you expect.")
    print("SELECT count(*) AS live,")
    print("       count(token_limits) AS with_limits,")
    print("       count(*) FILTER (WHERE (token_limits->>'context_length')::bigint > 0) AS ctx_positive")
    print(f"  FROM {schema}.provider_models WHERE deleted_at IS NULL;")
    print("COMMIT;")
    return 0


def sql_literal(value: str) -> str:
    """A SQL string literal: single-quoted, embedded quotes doubled."""
    return "'" + str(value).replace("'", "''") + "'"


def canonical(lines: list[dict] | None) -> list[tuple[str, int]]:
    """A price's lines as sorted (unit, amount) pairs, for comparison."""
    return sorted((l["unit"], int(l["amount_micro_usd"])) for l in (lines or []))


def manage_url(args, path: str) -> str:
    return f"{args.api_base}/v1/admin/models/manage{path}"


# The prefix every write of this script carries in its reason, so the audit
# log shows which versions it wrote. It is a label only: no version is
# classified by its reason.
SCRIPT_REASON_PREFIX = "sync-model-pricing"


def classify_sell_prices(args, token: str, model_id: int, offerings: list[dict]) -> None:
    """Classifies each offering's sell price from ONE read, the model's price
    history: whether an override is open, the price in effect and the open
    override version (0 when none). It replaces o["sell"] (source
    "override", "default" or "none", and the price) with what the history
    shows and sets o["open_override_version_id"]. The model detail read
    before it is a separate snapshot: an override opened between the two
    reads is seen here as open, so it is skipped (plan_writes never replaces
    an open override)."""
    status, hist = fetch_json(manage_url(args, f"/models/{model_id}/prices"), token=token,
                              insecure=args.insecure)
    if status != 200:
        log(f"error: reading sell price history of catalog model {model_id} failed with HTTP {status}: {hist}")
        sys.exit(1)
    open_default = next((v for v in hist.get("default") or [] if v.get("open")), None)
    open_versions: dict[int, dict] = {}
    for group in hist.get("overrides") or []:
        for v in group.get("versions") or []:
            if v.get("open"):
                open_versions[group["offering_id"]] = v
    for o in offerings:
        v = open_versions.get(o["id"])
        o["open_override_version_id"] = int(v["id"]) if v else 0
        if v:
            o["sell"] = {"source": "override", "price": v.get("price")}
        elif open_default:
            o["sell"] = {"source": "default", "price": open_default.get("price")}
        else:
            o["sell"] = {"source": "none", "price": None}


def locate_offerings(args, token: str, entries: list[dict]) -> dict:
    """Maps each linked entry's provider-model public id to (model, offering)
    from the catalog admin API. The owning model is the provider model's own
    link (model_catalog_id in the provider-model listing, the model's public
    id), never a text match on the routing key. An unlinked entry is priced by its numeric offering_id (see
    plan_writes); one the listing gives no offering_id, or a linked entry
    whose model or offering cannot be resolved, is reported and the run exits
    1: nothing in scope is silently left unpriced."""
    found: dict = {}
    unresolved: list[str] = []
    by_catalog: dict[str, set[str]] = {}
    for e in entries:
        if not e.get("upstream_model_id") or not e.get("upstream_model_key"):
            unresolved.append(f"{e['model_public_id']} ({e['public_id']}): the listing does not name the upstream "
                              "model it forwards to (provider_original_model_id, upstream_model_key)")
            continue
        if not e.get("catalog_public_id"):
            if not e.get("offering_id"):
                unresolved.append(f"{e['model_public_id']} ({e['public_id']}): not linked to a catalog "
                                  "model and the listing gives no offering_id")
            continue
        by_catalog.setdefault(e["catalog_public_id"], set()).add(e["public_id"])
    # The model list is read once per run (the endpoint is unpaginated) and
    # indexed by exact public id; only the detail and price history are read
    # per model.
    models_by_public_id: dict[str, dict] = {}
    if by_catalog:
        status, body = fetch_json(manage_url(args, "/models"), token=token, insecure=args.insecure)
        if status != 200:
            log(f"error: listing catalog models failed with HTTP {status}: {body}")
            sys.exit(1)
        for m in body.get("data") or []:
            models_by_public_id[m["public_id"]] = m
    for catalog_id in sorted(by_catalog):
        wanted = by_catalog[catalog_id]
        model = models_by_public_id.get(catalog_id)
        if model is None:
            unresolved.extend(f"{pid}: catalog model {catalog_id} not found" for pid in sorted(wanted))
            continue
        status, detail = fetch_json(manage_url(args, f"/models/{model['id']}"), token=token,
                                    insecure=args.insecure)
        if status != 200:
            log(f"error: reading catalog model {model['id']} failed with HTTP {status}: {detail}")
            sys.exit(1)
        offerings = [o for o in detail.get("offerings") or [] if o["public_id"] in wanted]
        classify_sell_prices(args, token, detail["model"]["id"], offerings)
        for o in offerings:
            found[o["public_id"]] = (detail["model"], o)
        unresolved.extend(f"{pid}: not an offering of catalog model {catalog_id}"
                          for pid in sorted(wanted - set(found)))
    if unresolved:
        for u in unresolved:
            log(f"error: cannot resolve the offering {u}")
        log(f"error: {len(unresolved)} offerings in scope could not be resolved; nothing written.")
        sys.exit(1)
    return found


def plan_writes(entries: list[dict], located: dict, reason: str) -> tuple[list[dict], list[str]]:
    """The catalog writes that bring each offering in the run to its computed
    price (and limits), and notes for what is skipped. Every price write is
    per offering and conditional on that offering's own state as read: a
    linked offering with no open override gets one (expected_open_version_id
    0; an open override is never replaced, only noted), an unlinked one the guarded
    PUT /offerings/{offering_id}/price (expected_price, its legacy price from
    the listing). No write is a model default, which would also reprice any
    offering that starts to inherit it after this run read the model."""
    writes: list[dict] = []
    notes: list[str] = []
    for e in entries:
        if not e.get("catalog_public_id"):
            writes.extend(unlinked_writes(e, reason))
            continue
        # locate_offerings resolves every linked entry or stops the run.
        model, o = located[e["public_id"]]
        lines = e["lines"]
        # What a request is charged is the offering's legacy billing price
        # (provider_models.pricing, the listing row's pricing, e["current"]),
        # not its resolved sell price: an offering can inherit a default that
        # matches the computed rate while its own legacy lines bill another
        # one, or have no legacy price at all. Either mismatch needs a
        # write, an open override aside.
        sell_differs = canonical((o["sell"]["price"] or {}).get("lines")) != canonical(lines)
        legacy_differs = canonical(e["current"]) != canonical(lines)
        if lines and (sell_differs or legacy_differs):
            if o["sell"]["source"] == "override":
                # An open override is never replaced, whoever wrote it: no
                # provenance is inferred from its reason.
                notes.append(f"{model['public_id']} offering {o['id']} ({o['upstream_model_id']}): "
                             "skipped (open override)")
            else:
                label = f"{model['public_id']}: override for offering {o['id']} ({o['upstream_model_id']})"
                if not sell_differs:
                    label += " (its legacy billing price differs)"
                # Conditional on no override being open (version 0): one
                # opened after the read is a stale-version 409, skipped.
                writes.append({"label": label,
                               "method": "POST", "path": f"/models/{model['id']}/prices",
                               "body": {"offering_id": o["id"], "price": {"lines": lines}, "reason": reason,
                                        "expected_open_version_id": 0,
                                        "expected_upstream_model_id": e.get("upstream_model_id")},
                               "conditional": True})
        if e.get("limits") and e["limits"] != o.get("token_limits"):
            writes.append({"label": f"{model['public_id']}: token limits of offering {o['id']}",
                           "method": "PATCH", "path": f"/offerings/{o['id']}",
                           "body": {"token_limits": e["limits"], "reason": reason,
                                    "expected_upstream_model_id": e.get("upstream_model_id")},
                           "conditional": True})
    return writes, notes


def unlinked_writes(e: dict, reason: str) -> list[dict]:
    """The writes for an offering with no model: its price through the guarded
    PUT /offerings/{offering_id}/price, conditional on the legacy price the
    listing showed (expected_price), and its token limits."""
    oid = e["offering_id"]
    out: list[dict] = []
    if e["lines"] and canonical(e["current"]) != canonical(e["lines"]):
        out.append({"label": f"{e['model_public_id']}: price of offering {oid} (no model)",
                    "method": "PUT", "path": f"/offerings/{oid}/price",
                    "body": {"expected_price": {"lines": e["current"] or []},
                             "expected_upstream_model_id": e.get("upstream_model_id"),
                             "price": {"lines": e["lines"]}, "reason": reason},
                    "conditional": True})
    if e.get("limits") and e["limits"] != e.get("current_limits"):
        out.append({"label": f"{e['model_public_id']}: token limits of offering {oid} (no model)",
                    "method": "PATCH", "path": f"/offerings/{oid}",
                    "body": {"token_limits": e["limits"], "reason": reason,
                             "expected_upstream_model_id": e.get("upstream_model_id")},
                    "conditional": True})
    return out


def cmd_apply(args) -> int:
    entries = [e for e in plan(args) if e["lines"] or e.get("limits")]
    if not entries:
        log("nothing to do: no model has a computed price.")
        return 0
    token = read_token(args)
    reason = args.reason or f"OpenRouter rates, margin={args.margin}"
    # Every version this script writes carries its name in the audit log.
    if reason != SCRIPT_REASON_PREFIX and not reason.startswith(SCRIPT_REASON_PREFIX + ":"):
        reason = f"{SCRIPT_REASON_PREFIX}: {reason}"
    located = locate_offerings(args, token, entries)
    writes, notes = plan_writes(entries, located, reason)
    for note in notes:
        log(f"  note {note}")
    if not writes:
        log("nothing to do: every offering already sells at its computed price.")
        return 0
    if not args.confirm:
        for w in writes:
            log(f"  would {w['method']:5} {w['label']}")
        log(f"refusing to write: {len(writes)} catalog writes on {args.api_base}.")
        log("Re-run with --confirm once this list is what you want.")
        return 2
    return apply_writes(args, token, writes)


# STALE_SELL_VERSION_CODE is the error code the catalog admin API answers a
# sell price write with when its expected_open_version_id is no longer the
# target's open version (catalogadmin AppendSellPriceIfOpen). Only that 409
# means "changed concurrently"; every other 409 is a refusal of the write
# itself, such as the routed-billability guard.
STALE_SELL_VERSION_CODE = "5d0f8a3e-7c41-4b9e-a2d6-91e3f0b4c8a7"
# STALE_UPSTREAM_CODE is the 409 of a write whose expected_upstream_model_id is
# no longer the upstream id the offering forwards to: it was remapped after
# the listing was read (catalogadmin.ErrStaleUpstreamCode).
STALE_UPSTREAM_CODE = "e1c7a4f2-9b38-4d65-8a0e-3f52d6b9c871"


def is_stale_version_conflict(status: int, body: dict) -> bool:
    """The write lost a race with another write (409 with the stale-version
    or the stale-upstream code), not refused for what it would do."""
    return (status == 409 and isinstance(body, dict)
            and body.get("code") in (STALE_SELL_VERSION_CODE, STALE_UPSTREAM_CODE))


def error_message(body: dict) -> str:
    """The API's own words for a refusal, with its error code."""
    if not isinstance(body, dict):
        return str(body)
    text = body.get("message") or body.get("error") or body.get("raw") or json.dumps(body)
    return f"{text} (code {body['code']})" if body.get("code") else str(text)


def apply_writes(args, token: str, writes: list[dict]) -> int:
    """Make the writes in order. A conditional write that lost the race with
    another sell price write is skipped; any other failure, a 409 refusal
    included, is reported with the API's message and stops the run with 1."""
    ok = 0
    skipped = 0
    for w in writes:
        status, body = fetch_json(manage_url(args, w["path"]), token=token, method=w["method"],
                                  payload=w["body"], insecure=args.insecure)
        if 200 <= status < 300:
            ok += 1
            log(f"  ok   {w['label']}")
        elif w.get("conditional") and is_stale_version_conflict(status, body):
            # The sell price changed after this run read it (an administrator
            # saved one): leave it, and do not touch the rest of the run.
            skipped += 1
            log(f"  skip {w['label']}: changed concurrently (the sell price or the upstream model is no "
                "longer the one read); left as is, rerun to reprice it")
        else:
            log(f"  FAIL {w['label']}: HTTP {status}: {error_message(body)}")
            log(f"stopped after {ok} successful writes; rerun to resume (what matches is skipped).")
            return 1
    log(f"made {ok} catalog writes on {args.api_base}"
        + (f"; skipped {skipped} changed concurrently" if skipped else ""))
    return 0


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("command", choices=("report", "sql", "apply"), nargs="?", default="report")
    ap.add_argument("--api-base", default=os.environ.get("TOKAMAK_ADMIN_BASE", DEFAULT_API_BASE))
    ap.add_argument("--token-file", help="file holding the admin bearer token")
    ap.add_argument("--models-file", help="use a saved provider-models listing instead of the API")
    ap.add_argument("--openrouter-file", help="use a saved OpenRouter catalog instead of fetching")
    ap.add_argument("--schema", default="tokamak_core", help="schema for `sql` output")
    ap.add_argument("--margin", default="1.0", help="multiplier over provider cost (default 1.0)")
    ap.add_argument("--with-limits", action="store_true",
                    help="also write token_limits (context_length, max_completion_tokens)")
    ap.add_argument("--image-tokens", type=int, default=0, metavar="N",
                    help="tokens per generated image, to derive a flat per_image line")
    ap.add_argument("--web-search", action="store_true",
                    help="also emit per_web_search (changes gate behaviour - read the header)")
    ap.add_argument("--only", help="comma-separated model_public_ids to limit the run to")
    ap.add_argument("--confirm", action="store_true", help="required by `apply` to write")
    ap.add_argument("--reason", help="recorded on every version written (default names the script and margin)")
    ap.add_argument("--insecure", action="store_true", help="skip TLS verification")
    args = ap.parse_args()

    return {"report": cmd_report, "sql": cmd_sql, "apply": cmd_apply}[args.command](args)


if __name__ == "__main__":
    sys.exit(main())
