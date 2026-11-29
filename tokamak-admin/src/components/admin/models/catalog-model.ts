// Pure logic behind the Models area: exact price display and entry,
// the go-live checklist preview, lifecycle transitions and offering order.
//
// Money is never a float here. A price line's amount is an integer of
// micro-USD: per 1K for the per_1k_* units, per occurrence for the flat ones.
// The pages show per-1K units as USD per 1M (amount / 1000) and flat units as
// USD per occurrence (amount / 1,000,000), so both conversions are a decimal
// shift done on digit strings.

type Unit = PriceLine["unit"];

interface UnitInfo {
  label: string;
  // Decimal places between micro-USD and the displayed USD figure.
  scale: 3 | 6;
  // Text after the amount, e.g. " / 1M".
  basis: string;
}

const UNITS: Record<Unit, UnitInfo> = {
  per_1k_prompt_tokens: { label: "Input", scale: 3, basis: " / 1M" },
  per_1k_completion_tokens: { label: "Output", scale: 3, basis: " / 1M" },
  per_1k_cache_creation_tokens: { label: "Cache write", scale: 3, basis: " / 1M" },
  per_1k_cache_creation_1h_tokens: { label: "Cache write (1h)", scale: 3, basis: " / 1M" },
  per_1k_cache_read_tokens: { label: "Cache read", scale: 3, basis: " / 1M" },
  per_1k_audio_input_tokens: { label: "Audio input", scale: 3, basis: " / 1M" },
  per_1k_audio_output_tokens: { label: "Audio output", scale: 3, basis: " / 1M" },
  per_1k_audio_cache_read_tokens: { label: "Audio cache read", scale: 3, basis: " / 1M" },
  per_1k_image_input_tokens: { label: "Image input", scale: 3, basis: " / 1M" },
  per_1k_image_cache_read_tokens: { label: "Image cache read", scale: 3, basis: " / 1M" },
  per_1k_audio_input_seconds: { label: "Audio input seconds", scale: 3, basis: " / 1M s" },
  per_request: { label: "Per request", scale: 6, basis: "" },
  per_image: { label: "Per image", scale: 6, basis: "" },
  per_web_search: { label: "Per web search", scale: 6, basis: "" },
  per_internal_reasoning: { label: "Internal reasoning", scale: 6, basis: "" },
};

/** Every unit the editor offers, in display order. */
export const PRICE_UNITS: readonly Unit[] = Object.keys(UNITS) as Unit[];

export function unitLabel(unit: Unit): string {
  return UNITS[unit]?.label ?? unit;
}

/** The text after an amount input, e.g. "USD / 1M tokens". */
export function unitBasis(unit: Unit): string {
  const info = UNITS[unit];
  if (!info) return "USD";
  if (info.scale === 6) return "USD each";
  return unit === "per_1k_audio_input_seconds" ? "USD / 1M seconds" : "USD / 1M tokens";
}

function scaleOf(unit: Unit): 3 | 6 {
  return UNITS[unit]?.scale ?? 3;
}

/** micro-USD → the displayed USD figure, exact, with at least two decimals. */
export function microToDisplay(unit: Unit, amount: number): string {
  const scale = scaleOf(unit);
  const digits = String(Math.trunc(Math.abs(amount))).padStart(scale + 1, "0");
  const whole = digits.slice(0, -scale);
  const fraction = digits.slice(-scale).replace(/0+$/, "").padEnd(2, "0");
  return `${amount < 0 ? "-" : ""}${whole}.${fraction}`;
}

/**
 * The displayed USD figure → micro-USD, or null when the text is not a
 * non-negative decimal the unit can hold exactly.
 */
export function displayToMicro(unit: Unit, text: string): number | null {
  const scale = scaleOf(unit);
  const match = /^(\d*)(?:\.(\d*))?$/.exec(text.trim());
  if (!match) return null;
  const whole = match[1] ?? "";
  const fraction = match[2] ?? "";
  if (whole === "" && fraction === "") return null;
  if (fraction.length > scale) return null;
  const value = Number(`${whole || "0"}${fraction.padEnd(scale, "0")}`);
  return Number.isSafeInteger(value) ? value : null;
}

function amountText(unit: Unit, amount: number): string {
  return `$${microToDisplay(unit, amount)}${UNITS[unit]?.basis ?? ""}`;
}

export function formatUnitPrice(l: PriceLine): string {
  return `${unitLabel(l.unit)} ${amountText(l.unit, l.amount_micro_usd)}`;
}

export function priceLines(p: CatalogPricing | null | undefined): PriceLine[] {
  return p?.lines ?? [];
}

/** One line of text for a price, or "Not priced". */
export function summarisePrice(p: CatalogPricing | null | undefined): string {
  const lines = priceLines(p);
  if (lines.length === 0) return "Not priced";
  return lines.map(formatUnitPrice).join(" · ");
}

/** Each unit's amount, taking the maximum of a repeated unit as the rater does. */
function unitAmounts(p: CatalogPricing | null | undefined): Map<Unit, number> {
  const out = new Map<Unit, number>();
  for (const l of priceLines(p)) {
    const prior = out.get(l.unit);
    if (prior === undefined || l.amount_micro_usd > prior) out.set(l.unit, l.amount_micro_usd);
  }
  return out;
}

export function pricesEqual(a: CatalogPricing | null | undefined, b: CatalogPricing | null | undefined): boolean {
  const x = unitAmounts(a);
  const y = unitAmounts(b);
  if (x.size !== y.size) return false;
  for (const [unit, amount] of x) {
    if (y.get(unit) !== amount) return false;
  }
  return true;
}

// ---------------------------------------------------------------------------
// Price editor drafts
// ---------------------------------------------------------------------------

export interface PriceDraftRow {
  unit: Unit;
  // The displayed USD figure as typed.
  amount: string;
}

export function priceDraftFromPricing(p: CatalogPricing | null | undefined): PriceDraftRow[] {
  return priceLines(p).map((l) => ({ unit: l.unit, amount: microToDisplay(l.unit, l.amount_micro_usd) }));
}

/** The token units a new price starts with. */
export function emptyPriceDraft(): PriceDraftRow[] {
  return [
    { unit: "per_1k_prompt_tokens", amount: "" },
    { unit: "per_1k_completion_tokens", amount: "" },
  ];
}

export function pricingFromDraft(rows: PriceDraftRow[]): { pricing: CatalogPricing; errors: string[] } {
  const errors: string[] = [];
  const lines: PriceLine[] = [];
  const seen = new Set<Unit>();
  if (rows.length === 0) errors.push("A price needs at least one line.");
  for (const row of rows) {
    if (seen.has(row.unit)) {
      errors.push(`${unitLabel(row.unit)} is listed twice.`);
      continue;
    }
    seen.add(row.unit);
    const amount = displayToMicro(row.unit, row.amount);
    if (amount === null) {
      errors.push(
        `${unitLabel(row.unit)}: enter a non-negative amount with at most ${scaleOf(row.unit)} decimal places.`,
      );
      continue;
    }
    lines.push({ unit: row.unit, amount_micro_usd: amount, currency: "USD" });
  }
  return { pricing: { lines }, errors };
}

// ---------------------------------------------------------------------------
// Go-live checklist
// ---------------------------------------------------------------------------

export interface GoLiveInput {
  hasDefaultSell: boolean;
  offerings: CatalogOffering[];
}

export interface GoLiveState {
  ready: boolean;
  blocks: string[];
  warnings: string[];
}

/**
 * A preview of the server's go-live check, from what the page already shows.
 * The server runs the same rules (plus the alias check) on the change itself
 * and its answer is the one that counts.
 */
export function goLiveState(input: GoLiveInput): GoLiveState {
  const blocks: string[] = [];
  const warnings: string[] = [];
  if (!input.hasDefaultSell) blocks.push("The model has no default sell price.");
  const eligible = input.offerings.filter((o) => o.eligible);
  if (eligible.length === 0) {
    blocks.push("No offering is eligible: an offering must be active, not paused and on an active provider.");
  }
  for (const o of eligible) {
    const name = `Offering ${o.id} (${o.upstream_model_id})`;
    if (o.sell.source === "none" || priceLines(o.sell.price).length === 0) {
      blocks.push(`${name} has no sell price.`);
      continue;
    }
    if (o.cost.source === "none") continue;
    const sell = unitAmounts(o.sell.price);
    const cost = unitAmounts(o.cost.price);
    for (const [unit, costAmount] of cost) {
      const sellAmount = sell.get(unit);
      if (sellAmount === undefined) {
        blocks.push(`${name} costs ${unitLabel(unit)}, which its sell price does not price.`);
      } else if (sellAmount < costAmount) {
        warnings.push(
          `${name} sells ${unitLabel(unit)} at ${amountText(unit, sellAmount)}, below its cost of ${amountText(unit, costAmount)}.`,
        );
      }
    }
  }
  return { ready: blocks.length === 0, blocks, warnings };
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

export function canTransition(from: CatalogLifecycle, to: CatalogLifecycle): boolean {
  return (
    (from === "draft" && to === "live") ||
    (from === "live" && to === "retired") ||
    (from === "retired" && to === "live")
  );
}

export interface LifecycleAction {
  to: CatalogLifecycle;
  label: string;
  description: string;
}

export function lifecycleActions(from: CatalogLifecycle): LifecycleAction[] {
  switch (from) {
    case "draft":
      return [
        {
          to: "live",
          label: "Go live",
          description: "Mark the model live: it is listed and served, and its public id is fixed from then on.",
        },
      ];
    case "live":
      return [
        {
          to: "retired",
          label: "Retire",
          description: "Stop listing and serving the model. Its prices and offerings are kept.",
        },
      ];
    case "retired":
      return [
        {
          to: "live",
          label: "Return to live",
          description: "List and serve the model again. The go-live checklist runs again first.",
        },
      ];
  }
}

// ---------------------------------------------------------------------------
// Offering order
// ---------------------------------------------------------------------------

/** Swaps the offering at index with its neighbour; out of bounds is a no-op. */
export function moveOffering(ids: number[], index: number, direction: -1 | 1): number[] {
  const target = index + direction;
  if (index < 0 || index >= ids.length || target < 0 || target >= ids.length) return ids;
  const next = [...ids];
  [next[index], next[target]] = [next[target], next[index]];
  return next;
}

export function isPermutation(ids: number[], offerings: CatalogOffering[]): boolean {
  if (ids.length !== offerings.length) return false;
  const wanted = new Set(offerings.map((o) => o.id));
  const seen = new Set<number>();
  for (const id of ids) {
    if (!wanted.has(id) || seen.has(id)) return false;
    seen.add(id);
  }
  return true;
}

/** The offering that serves first in an order: the first eligible one. */
export function firstServing(ids: number[], offerings: CatalogOffering[]): CatalogOffering | null {
  const byId = new Map(offerings.map((o) => [o.id, o]));
  for (const id of ids) {
    const o = byId.get(id);
    if (o?.eligible) return o;
  }
  return null;
}

export interface OrderDifference {
  before: CatalogOffering | null;
  after: CatalogOffering | null;
  orderChanged: boolean;
  firstChanged: boolean;
  // The first offering's sell price differs, so callers pay a different price.
  priceChanged: boolean;
}

/** What a reorder changes, with offerings in their current route order. */
export function orderDifference(offerings: CatalogOffering[], nextIds: number[]): OrderDifference {
  const current = offerings.map((o) => o.id);
  const before = firstServing(current, offerings);
  const after = firstServing(nextIds, offerings);
  return {
    before,
    after,
    orderChanged: current.length !== nextIds.length || current.some((id, i) => id !== nextIds[i]),
    firstChanged: (before?.id ?? null) !== (after?.id ?? null),
    priceChanged: !pricesEqual(before?.sell.price ?? null, after?.sell.price ?? null),
  };
}

// ---------------------------------------------------------------------------
// Money strings
// ---------------------------------------------------------------------------

export function previewHeadline(
  differenceUsd: string,
  unrated: readonly Unit[] | null | undefined,
): string {
  const partial = unrated && unrated.length > 0 ? ` (partial — excludes ${unrated.map(unitLabel).join(", ")})` : "";
  return `Last 30 days at the proposed price${partial}: ${signedUsd(differenceUsd)}`;
}

// Warning for a price preview that could not rate some priced units, or null
// when every unit was rated.
export function unratedUnitsNote(units: readonly Unit[] | null | undefined): string | null {
  if (!units || units.length === 0) return null;
  return `Not included: ${units.map(unitLabel).join(", ")} — the stored usage cannot price these.`;
}

// The requests a price preview left out of its totals besides the ambiguous
// ones, one note per kind, in a fixed order: voice turns (their tokens are not
// split by class), rows the rater refused, rows without reported usage (which
// settlement charges nothing) and rows whose billing dialect is unknown.
// Empty when none was left out.
export function previewExclusionNotes(preview: {
  voice_rows?: number | null;
  unrateable_rows?: number | null;
  unreported_rows?: number | null;
  unknown_dialect_rows?: number | null;
}): string[] {
  const notes: string[] = [];
  const voice = preview.voice_rows ?? 0;
  if (voice > 0) {
    notes.push(
      `${voice.toLocaleString()} voice ${voice === 1 ? "request" : "requests"} excluded: Realtime and speech token counts are not stored by class, so they cannot be re-rated.`,
    );
  }
  const unrateable = preview.unrateable_rows ?? 0;
  if (unrateable > 0) {
    notes.push(
      `${unrateable.toLocaleString()} ${unrateable === 1 ? "request" : "requests"} excluded: ${unrateable === 1 ? "its" : "their"} stored token counts cannot be re-rated.`,
    );
  }
  const unreported = preview.unreported_rows ?? 0;
  if (unreported > 0) {
    notes.push(
      `${unreported.toLocaleString()} ${unreported === 1 ? "request" : "requests"} excluded: the provider reported no usage, so settlement charged nothing for ${unreported === 1 ? "it" : "them"}.`,
    );
  }
  const unknown = preview.unknown_dialect_rows ?? 0;
  if (unknown > 0) {
    notes.push(
      `${unknown.toLocaleString()} ${unknown === 1 ? "request" : "requests"} excluded: ${unknown === 1 ? "its" : "their"} recorded source does not say which counts settlement charged.`,
    );
  }
  return notes;
}

// Whether a price preview re-rated any request. With none, its totals are
// zero because nothing was rated, not because nothing would be charged.
export function previewRatedAny(preview: { requests: number }): boolean {
  return preview.requests > 0;
}

/** A USD decimal string with its sign, every digit kept: "+$1.80", "−$0.25", "$0". */
export function signedUsd(value: string): string {
  const v = value.trim();
  const negative = v.startsWith("-");
  const digits = v.replace(/^[+-]/, "");
  if (/^[0.]*$/.test(digits)) return `$${digits || "0"}`;
  return `${negative ? "−" : "+"}$${digits}`;
}

// ---------------------------------------------------------------------------
// Model attributes form
// ---------------------------------------------------------------------------

export const CAPABILITIES = [
  ["supports_images", "Vision"],
  ["supports_audio", "Audio"],
  ["supports_video", "Video"],
  ["supports_reasoning", "Reasoning"],
  ["supports_tools", "Tools"],
  ["supports_embeddings", "Embeddings"],
  ["supports_instruct", "Instruct"],
  ["supports_browser", "Browser"],
] as const;

type Capability = (typeof CAPABILITIES)[number][0];

export type AttributesDraft = {
  public_id: string;
  display_name: string;
  family: string;
  description: string;
  context_length: string;
  max_completion_tokens: string;
  requires_feature_flag: string;
} & Record<Capability, boolean>;

export type AttributesValue = CatalogModelAttributes & { public_id?: string };

export function emptyAttributesDraft(): AttributesDraft {
  return {
    public_id: "",
    display_name: "",
    family: "",
    description: "",
    context_length: "",
    max_completion_tokens: "",
    requires_feature_flag: "",
    supports_images: false,
    supports_audio: false,
    supports_video: false,
    supports_reasoning: false,
    supports_tools: false,
    supports_embeddings: false,
    supports_instruct: false,
    supports_browser: false,
  };
}

export function attributesDraftFromModel(m: CatalogModel): AttributesDraft {
  const draft: AttributesDraft = {
    ...emptyAttributesDraft(),
    public_id: m.public_id,
    display_name: m.display_name,
    family: m.family,
    description: m.description ?? "",
    context_length: m.context_length == null ? "" : String(m.context_length),
    max_completion_tokens: m.max_completion_tokens == null ? "" : String(m.max_completion_tokens),
    requires_feature_flag: m.requires_feature_flag ?? "",
  };
  for (const [key] of CAPABILITIES) draft[key] = m[key];
  return draft;
}

function wholeNumber(text: string): number | null | undefined {
  const t = text.trim();
  if (t === "") return undefined;
  return /^\d+$/.test(t) && Number.isSafeInteger(Number(t)) ? Number(t) : null;
}

/**
 * Validates a draft. Without `original` it is a create: every field is sent.
 * With it, a field is sent only when the operator's raw input differs from
 * the raw value the editor opened with: one check for every field, made
 * before any trimming, so whitespace or an old value nobody touched is never
 * sent, and only the fields being sent are validated.
 */
export function attributesFromDraft(
  draft: AttributesDraft,
  original?: CatalogModel,
): { value: AttributesValue; errors: string[] } {
  const opened = original ? attributesDraftFromModel(original) : undefined;
  const sent = (key: keyof AttributesDraft) => !opened || draft[key] !== opened[key];
  const errors: string[] = [];
  const value: AttributesValue = {};

  if (sent("public_id")) {
    const publicId = draft.public_id.trim();
    if (publicId === "") errors.push("Enter a public id.");
    else if (/\s/.test(publicId)) errors.push("The public id cannot contain spaces.");
    else if (publicId.length > 64) errors.push("The public id is at most 64 characters.");
    value.public_id = publicId;
  }
  // A create omits a blank field. An edit sends a changed field as typed
  // (whitespace in a description can matter) and a cleared one as "".
  for (const key of ["display_name", "family", "description"] as const) {
    if (!sent(key)) continue;
    const blank = draft[key].trim() === "";
    value[key] = opened ? (blank ? "" : draft[key]) : blank ? undefined : draft[key].trim();
  }
  const numbers = [
    ["context_length", "Context length must be a whole number."],
    ["max_completion_tokens", "Max output tokens must be a whole number."],
  ] as const;
  for (const [key, message] of numbers) {
    if (!sent(key)) continue;
    const n = wholeNumber(draft[key]);
    if (n === null) errors.push(message);
    else if (n !== undefined) value[key] = n;
  }
  if (sent("requires_feature_flag")) {
    const flag = draft.requires_feature_flag.trim();
    value.requires_feature_flag = opened ? flag : flag || undefined;
  }
  for (const [key] of CAPABILITIES) {
    if (sent(key)) value[key] = draft[key];
  }
  return { value, errors };
}

/**
 * The fields of a PATCH (from attributesFromDraft against `opened`, the model
 * as the editor opened it) that `live` has changed since: another
 * administrator saved them meanwhile, so sending them would overwrite that
 * save.
 */
export function attributesConflicts(value: AttributesValue, opened: CatalogModel, live: CatalogModel): string[] {
  const was = attributesDraftFromModel(opened);
  const now = attributesDraftFromModel(live);
  return (Object.keys(value) as (keyof AttributesDraft)[]).filter((key) => was[key] !== now[key]);
}

/** An error's message for the operator, or the fallback. */
export function errorText(err: unknown, fallback = "The request failed"): string {
  return err instanceof Error && err.message ? err.message : fallback;
}

/**
 * The cost versions an inbox row shows, sent with a cost decision so the
 * server can refuse it when either has changed since. A version the row
 * does not show is null.
 */
export function seenCostVersions(row: CatalogDiscoveredModel): SeenCostVersions {
  return {
    seen_synced_cost_id: row.newest_synced_cost?.id ?? null,
    seen_effective_cost_id: row.effective_cost?.id ?? null,
  };
}

/** Whether a failed request was the server's 409 conflict. */
export function isConflictError(err: unknown): err is Error {
  return err instanceof Error && (err as Error & { status?: number }).status === 409;
}

/**
 * The error code of the 409 a sell-price write gets when the target's open
 * version is no longer the expected_open_version_id it sent: another
 * administrator saved a price after this editor was opened. Other
 * 409s of the same write (a price that would leave routing unbillable) are
 * not stale-version refusals and keep their own message.
 */
export const STALE_SELL_VERSION_CODE = "5d0f8a3e-7c41-4b9e-a2d6-91e3f0b4c8a7";

/**
 * The error codes of the price repository's 409 (ErrPriceVersionConflict):
 * a concurrent writer of the same key inserted or closed a sell version
 * first, so the version this write would close is no longer the open one.
 * Writes to a key's versions are serialized and close the open version by
 * id, so this is the same "the price changed meanwhile, reload" case as
 * STALE_SELL_VERSION_CODE, reached past the optimistic check.
 */
export const PRICE_VERSION_CONFLICT_CODES: readonly string[] = [
  "b5233f11-55d8-4384-b14c-95fde5165a0a", // inserting the sell version
  "05a32215-c7d6-4779-bd9e-7cc835296a71", // closing the open version
  "2349ba10-6013-43b0-9813-25970005928f", // the open version was closed concurrently
];

/**
 * The catalog admin's 409 when an offering-specific write pinned the upstream
 * id the offering forwarded to (expected_upstream_model_id) and the offering
 * was remapped to another one meanwhile (ErrStaleUpstreamCode): the draft was
 * made for a different upstream model, so it is the same "reload" case.
 */
export const STALE_UPSTREAM_CODE = "e1c7a4f2-9b38-4d65-8a0e-3f52d6b9c871";

/** Whether a failed sell-price write was refused as written over a newer version. */
export function isStaleSellVersionError(err: unknown): boolean {
  if (!isConflictError(err)) return false;
  const code = (err as Error & { code?: string }).code ?? "";
  return (
    code === STALE_SELL_VERSION_CODE || code === STALE_UPSTREAM_CODE || PRICE_VERSION_CONFLICT_CODES.includes(code)
  );
}

/**
 * The open sell version an override editor opens on: the offering's own
 * override, or 0 when it has none (it sells at the default, or not at all).
 * A default version is never the override target's open version.
 */
export function overrideOpenVersionId(offering: Pick<CatalogOffering, "sell">): number {
  return offering.sell.source === "override" ? (offering.sell.version_id ?? 0) : 0;
}

/**
 * What a sell-price editor opens on: the price its draft starts from and the
 * id of that same version (0: none open). It is taken once, when the editor
 * opens, so a history refresh that lands while it is open moves neither: the
 * save stays conditional on the version the draft was built from.
 */
export interface SellPriceTarget {
  current: CatalogPricing | null;
  openVersionId: number;
  // An override's offering: the upstream id it forwarded to when the editor
  // opened. The save sends it as expected_upstream_model_id, so a draft made
  // for one upstream model is refused once the offering is remapped.
  upstreamModelId?: string;
}

/** The target of the model-default editor, from the loaded sell-price history. */
export function defaultPriceTarget(history: Pick<CatalogSellPriceHistory, "default">): SellPriceTarget {
  const open = history.default.find((v) => v.open) ?? null;
  return { current: open?.price ?? null, openVersionId: open?.id ?? 0 };
}

/** The target of an offering's override editor. */
export function overridePriceTarget(offering: Pick<CatalogOffering, "sell" | "upstream_model_id">): SellPriceTarget {
  return {
    current: offering.sell.price,
    openVersionId: overrideOpenVersionId(offering),
    upstreamModelId: offering.upstream_model_id,
  };
}

/**
 * What a stale sell-price editor's reload found for its own scope, read
 * directly rather than through the page's store: the model default's open
 * version from the sell-price history, or the offering's own override and
 * upstream id from the model. "gone": the model was not found (404) or no
 * longer has the edited offering.
 */
export type SellPriceReload =
  | { kind: "found"; target: SellPriceTarget; offering?: CatalogOffering }
  | { kind: "gone" };

/** Reads a sell-price editor's current target; rejects on any other failure. */
export async function readSellPriceTarget(
  service: {
    getModel: (modelId: number) => Promise<CatalogModelDetail>;
    listSellPrices: (modelId: number) => Promise<CatalogSellPriceHistory>;
  },
  modelId: number,
  offeringId?: number,
): Promise<SellPriceReload> {
  try {
    if (offeringId === undefined) {
      return { kind: "found", target: defaultPriceTarget(await service.listSellPrices(modelId)) };
    }
    const found = (await service.getModel(modelId)).offerings.find((o) => o.id === offeringId);
    return found ? { kind: "found", target: overridePriceTarget(found), offering: found } : { kind: "gone" };
  } catch (err) {
    if ((err as { status?: number } | null)?.status === 404) return { kind: "gone" };
    throw err;
  }
}

/** What the remove-override dialog says when its close was refused as stale. */
export const STALE_OVERRIDE_NOTE =
  "Another administrator changed this override after you opened this dialog, so nothing was removed. The page now shows the current override: cancel, check it, then remove it again if you still mean to.";

/**
 * Removes an offering's override only if it is still the one the dialog was
 * opened on: expected_open_version_id is that override's id, so a newer
 * override published meanwhile is not closed. A stale refusal is
 * rethrown as STALE_OVERRIDE_NOTE, marked stale.
 */
export async function closeOverrideIfOpen(
  service: {
    closeSellOverride: (
      offeringId: number,
      data: { expected_open_version_id: number; reason: string },
    ) => Promise<CatalogOffering>;
  },
  offering: Pick<CatalogOffering, "id" | "sell">,
  reason: string,
): Promise<CatalogOffering> {
  try {
    return await service.closeSellOverride(offering.id, {
      expected_open_version_id: overrideOpenVersionId(offering),
      reason,
    });
  } catch (err) {
    if (isStaleSellVersionError(err)) throw Object.assign(new Error(STALE_OVERRIDE_NOTE), { stale: true });
    throw err;
  }
}

/** Whether a failed write was refused because the offering was remapped meanwhile. */
export function isStaleUpstreamError(err: unknown): boolean {
  return isConflictError(err) && (err as Error & { code?: string }).code === STALE_UPSTREAM_CODE;
}

/** What an offering confirmation says when the offering was remapped after it opened. */
export const STALE_OFFERING_NOTE =
  "This offering was remapped to another upstream model after you opened this dialog, so nothing changed. Cancel, check the offering as it is now, then confirm again if you still mean to.";

/**
 * Pauses, resumes, activates or deactivates an offering only while it still
 * forwards to the upstream id it had when the confirmation opened
 * (expected_upstream_model_id): a confirmation made for one upstream model is
 * refused once the offering was remapped. That refusal is rethrown as
 * STALE_OFFERING_NOTE, marked stale.
 */
export async function updateOfferingIfUpstream(
  service: {
    updateOffering: (offeringId: number, data: UpdateCatalogOfferingRequest) => Promise<CatalogOffering>;
  },
  offering: { id: number; upstreamModelId: string },
  change: { active?: boolean; paused?: boolean },
  reason: string,
): Promise<CatalogOffering> {
  try {
    return await service.updateOffering(offering.id, {
      ...change,
      expected_upstream_model_id: offering.upstreamModelId,
      reason,
    });
  } catch (err) {
    if (isStaleUpstreamError(err)) throw Object.assign(new Error(STALE_OFFERING_NOTE), { stale: true });
    throw err;
  }
}

/** Whether closeOverrideIfOpen or updateOfferingIfUpstream failed as stale. */
export function isStaleOverrideClose(err: unknown): boolean {
  return err instanceof Error && (err as Error & { stale?: boolean }).stale === true;
}

/**
 * What saving a sell-price draft came to. A stale outcome with upstream set
 * was refused because the offering was remapped (STALE_UPSTREAM_CODE), not
 * because a newer price was saved.
 */
export type SellPriceSaveOutcome =
  | { kind: "saved" }
  | { kind: "stale"; upstream?: true }
  | { kind: "error"; message: string };

function staleOutcome(err: unknown): SellPriceSaveOutcome {
  return isStaleUpstreamError(err) ? { kind: "stale", upstream: true } : { kind: "stale" };
}

/** What a price editor says when its offering was remapped after it opened. */
export const STALE_UPSTREAM_PRICE_NOTE =
  "This offering was remapped to another upstream model after you opened this editor, so nothing was saved. Reload, check the offering as it is now, then enter and preview the price again.";

/**
 * Writes a sell-price draft only over the version the editor opened on:
 * expected_open_version_id is that version's id (0: none was open), so a
 * draft based on an older tariff is refused instead of silently superseding
 * one another administrator published meanwhile.
 */
export async function saveSellPrice(
  service: {
    appendSellPrice: (
      modelId: number,
      data: {
        offering_id?: number;
        price: CatalogPricing;
        reason: string;
        expected_open_version_id: number;
        expected_upstream_model_id?: string;
      },
    ) => Promise<unknown>;
  },
  modelId: number,
  draft: {
    offering_id?: number;
    price: CatalogPricing;
    reason: string;
    openVersionId: number;
    // With offering_id only: the upstream id pinned when the editor opened.
    upstreamModelId?: string;
  },
): Promise<SellPriceSaveOutcome> {
  const { openVersionId, upstreamModelId, ...rest } = draft;
  const pinned = rest.offering_id !== undefined && upstreamModelId !== undefined;
  try {
    await service.appendSellPrice(modelId, {
      ...rest,
      expected_open_version_id: openVersionId,
      ...(pinned ? { expected_upstream_model_id: upstreamModelId } : {}),
    });
    return { kind: "saved" };
  } catch (err) {
    if (isStaleSellVersionError(err)) return staleOutcome(err);
    return { kind: "error", message: errorText(err) };
  }
}

/**
 * Writes the price of an offering with no model only over the price the
 * editor opened on: expected_price is that price, so one another
 * administrator saved meanwhile is refused as stale instead of overwritten.
 * Such an offering has no sell versions; inference still routes it and
 * charges this price.
 */
export async function saveUnlinkedOfferingPrice(
  service: {
    setUnlinkedOfferingPrice: (
      offeringId: number,
      data: {
        expected_price: CatalogPricing;
        expected_upstream_model_id: string;
        price: CatalogPricing;
        reason: string;
      },
    ) => Promise<unknown>;
  },
  offeringId: number,
  // upstreamModelId: the upstream id the offering forwarded to when the
  // editor opened; a remap meanwhile is refused as stale too.
  draft: { opened: CatalogPricing; upstreamModelId: string; price: CatalogPricing; reason: string },
): Promise<SellPriceSaveOutcome> {
  try {
    await service.setUnlinkedOfferingPrice(offeringId, {
      expected_price: draft.opened,
      expected_upstream_model_id: draft.upstreamModelId,
      price: draft.price,
      reason: draft.reason,
    });
    return { kind: "saved" };
  } catch (err) {
    if (isStaleSellVersionError(err)) return staleOutcome(err);
    return { kind: "error", message: errorText(err) };
  }
}

/**
 * Whether the row is an offering no model is linked to, priced on the Model Pricing page: it has
 * no sell versions (a routing name too long for a model id stays unlinked),
 * yet inference routes it and charges its price.
 */
export function isUnlinkedOffering(m: Pick<ProviderModel, "model_catalog_id" | "offering_id">): m is ProviderModel & {
  offering_id: number;
} {
  return !m.model_catalog_id && typeof m.offering_id === "number" && m.offering_id > 0;
}

/** What the editor says when its save was refused as stale. */
export const STALE_SELL_PRICE_NOTE =
  "Another administrator saved a new sell price after you opened this editor, so nothing was saved. Reload the current price, then preview your change again before saving it.";

/**
 * Lets only the newest request of a kind write its result. begin() starts a
 * request and supersedes the one before; invalidate() supersedes the pending
 * one without starting another (the input it was made for has changed).
 */
export interface LatestRequest {
  begin(): number;
  invalidate(): void;
  isCurrent(token: number): boolean;
}

export function createLatestRequest(): LatestRequest {
  let generation = 0;
  return {
    begin: () => ++generation,
    invalidate: () => {
      generation += 1;
    },
    isCurrent: (token) => token === generation,
  };
}

/** The provider's name when the page knows it, else its numeric id. */
export function providerLabel(providerId: number, names: Readonly<Record<number, string>>): string {
  return names[providerId] ?? `Provider ${providerId}`;
}

/**
 * Separate cost edits (a manual cost, going back to the synced one, accepting a
 * synced cost change) open once prices come from offerings
 * (PRICE_SOURCE=offerings). Until then the server refuses them with 409, so
 * the pages show them disabled. The setting is not exposed to the console yet.
 */
export const COST_EDITS_ENABLED = false;

export const COST_EDITS_DISABLED_REASON =
  "Costs can be edited on their own only once prices come from offerings. Until then an offering's cost follows its sell price.";
