import type {
  ByokPrice,
  ByokUsage,
  CredentialStatus,
  ModelAccess,
  ModelMapping,
  ModelPriceRow,
  Precedence,
  ProposedModel,
  ProviderKind,
} from "@/services/byok-service";

export type ProvidersTab = "keys" | "prices" | "activity" | "routing";
export const PROVIDERS_TABS: readonly ProvidersTab[] = ["keys", "prices", "activity", "routing"];
export const BYOK_DOCS_HREF = "/docs/getting-started/bring-your-own-key";

// Pure rules behind the Providers (BYOK) screens: provider copy, exact
// per-line price arithmetic, the add-key wizard's model selection and the
// labels every screen shares. No React here, so each rule is tested as
// shipped.

export interface KindMeta {
  label: string;
  letter: string;
  color: string;
  endpoint: string;
  host: string;
  api: string;
  ready?: string;
}

const KIND_META: Record<string, KindMeta> = {
  anthropic: { label: "Anthropic", letter: "A", color: "#d97757", endpoint: "https://api.anthropic.com/v1", host: "api.anthropic.com", api: "Messages API", ready: "Claude Code ready" },
  openai: { label: "OpenAI", letter: "O", color: "#10a37f", endpoint: "https://api.openai.com/v1", host: "api.openai.com", api: "Responses + Chat", ready: "Codex ready" },
  google: { label: "Google AI Studio", letter: "G", color: "#4285f4", endpoint: "https://generativelanguage.googleapis.com", host: "generativelanguage.googleapis.com", api: "OpenAI-compatible" },
};

/** Kinds a customer can add today; Google is shown as "Coming soon". */
export const ADDABLE_KINDS = ["anthropic", "openai"] as const;

export function kindMeta(kind: ProviderKind): KindMeta {
  return KIND_META[kind] ?? { label: kind, letter: kind.slice(0, 1).toUpperCase() || "?", color: "#6b7280", endpoint: "", host: "", api: "" };
}

/** A kind is offered when allowed_kinds lists it, as the server decides; before settings load, every kind is. */
export function kindAllowed(kind: string, allowedKinds: readonly string[] | undefined): boolean {
  return !allowedKinds || allowedKinds.includes(kind);
}

// ---------------------------------------------------------------------------
// Exact decimal arithmetic for per-1M prices
// ---------------------------------------------------------------------------

// Prices are decimal strings; float math would turn a 20% discount on $0.20
// into 0.16000000000000003. Values are scaled to 1e-9 as BigInt instead.
const SCALE_DIGITS = 9;
const SCALE = 10n ** BigInt(SCALE_DIGITS);
const DECIMAL = /^\d+(\.\d+)?$/;

// The server stores a price as whole micro-USD per 1K tokens: $0.001 per 1M.
// The editor shows and accepts only what will be stored.
export const STORED_PRICE_DIGITS = 3;
const STORED_STEP = 10n ** BigInt(SCALE_DIGITS - STORED_PRICE_DIGITS);

/** A non-negative decimal with at most three fractional digits, the stored precision. */
export function isPriceText(text: string): boolean {
  const t = text.trim();
  return DECIMAL.test(t) && (t.split(".")[1]?.length ?? 0) <= STORED_PRICE_DIGITS;
}

function toScaled(text: string): bigint | null {
  const t = text.trim();
  if (!isPriceText(t)) return null;
  const [whole, frac = ""] = t.split(".");
  return BigInt(whole) * SCALE + BigInt(frac.padEnd(SCALE_DIGITS, "0"));
}

function fromScaled(value: bigint): string {
  const whole = value / SCALE;
  const frac = (value % SCALE).toString().padStart(SCALE_DIGITS, "0").replace(/0+$/, "");
  return frac ? `${whole}.${frac.length < 2 ? frac.padEnd(2, "0") : frac}` : `${whole}`;
}

/** `value` less `bps` basis points, rounded half-up to the stored $0.001, as the server does. */
export function applyDiscount(value: string, bps: number): string {
  const scaled = toScaled(value);
  if (scaled === null) return value;
  const keep = BigInt(10_000 - Math.round(bps));
  const unit = 10_000n * STORED_STEP;
  return fromScaled(((scaled * keep + unit / 2n) / unit) * STORED_STEP);
}

export const PRICE_LINES: { key: keyof ByokPrice; label: string }[] = [
  { key: "input_per_m", label: "Input" },
  { key: "output_per_m", label: "Output" },
  { key: "cache_write_per_m", label: "Cache write" },
  { key: "cache_read_per_m", label: "Cache read" },
];

export function discountPrice(list: ByokPrice, bps: number): ByokPrice {
  return {
    input_per_m: applyDiscount(list.input_per_m, bps),
    output_per_m: applyDiscount(list.output_per_m, bps),
    cache_write_per_m: applyDiscount(list.cache_write_per_m, bps),
    cache_read_per_m: applyDiscount(list.cache_read_per_m, bps),
  };
}

/** "20" → 2000, "12.5" → 1250. Null unless 0 < pct < 100 with ≤ 2 decimals. */
export function pctToBps(text: string): number | null {
  const t = text.trim();
  if (!/^\d{1,2}(\.\d{1,2})?$/.test(t)) return null;
  const bps = Math.round(Number(t) * 100);
  return bps > 0 && bps < 10_000 ? bps : null;
}

/** 2000 → "20", 1250 → "12.5". */
export function bpsToPct(bps: number): string {
  const pct = bps / 100;
  return Number.isInteger(pct) ? String(pct) : String(Number(pct.toFixed(2)));
}

/** Per-1M price as the mocks read it: "$4", "$3.20", "$0.075"; "—" when absent. */
export function formatPerM(value: string | null | undefined): string {
  if (value == null || value === "") return "—";
  const n = Number(value);
  if (!Number.isFinite(n)) return "—";
  if (Number.isInteger(n)) return `$${n.toLocaleString("en-US")}`;
  const digits = Math.min(6, Math.max(2, (String(value).split(".")[1] ?? "").replace(/0+$/, "").length));
  return `$${n.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: digits })}`;
}

export function formatInOut(price: ByokPrice | null | undefined): string {
  return price ? `${formatPerM(price.input_per_m)} / ${formatPerM(price.output_per_m)}` : "—";
}

export function formatCache(price: ByokPrice | null | undefined): string {
  return price ? `cache ${formatPerM(price.cache_write_per_m)} / ${formatPerM(price.cache_read_per_m)}` : "";
}

export type PriceDraftSource = "list" | "discount" | "custom";

export interface PriceDraft {
  source: PriceDraftSource;
  discountPct: string;
  custom: ByokPrice;
}

/** The price a draft would store, or null while the draft is not valid. */
export function draftPrice(draft: PriceDraft, list: ByokPrice | null): ByokPrice | null {
  if (draft.source === "list") return list;
  if (draft.source === "discount") {
    const bps = pctToBps(draft.discountPct);
    return list && bps !== null ? discountPrice(list, bps) : null;
  }
  return PRICE_LINES.every(({ key }) => isPriceText(draft.custom[key])) ? draft.custom : null;
}

/** Where the editor opens: the row's current source, discount and rates. */
export function initialDraft(row: Pick<ModelPriceRow, "source" | "discount_bps" | "price" | "list">): PriceDraft {
  const base = row.price ?? row.list;
  return {
    source: row.list ? row.source : "custom",
    discountPct: row.discount_bps ? bpsToPct(row.discount_bps) : "20",
    custom: base ? { ...base } : { input_per_m: "", output_per_m: "", cache_write_per_m: "", cache_read_per_m: "" },
  };
}

export function sourceLabel(row: Pick<ModelPriceRow, "source" | "discount_bps">): string {
  if (row.source === "discount") return row.discount_bps ? `−${bpsToPct(row.discount_bps)}% contract` : "Discount";
  if (row.source === "custom") return "Custom";
  return "List price";
}

/** Relative gap between internal cost and list value: −0.2 for 20% under list. */
export function internalVsList(internal: string, list: string): number | null {
  const i = Number(internal);
  const l = Number(list);
  if (!Number.isFinite(i) || !Number.isFinite(l) || l === 0) return null;
  return i / l - 1;
}

export function formatSignedPct(ratio: number | null): string {
  if (ratio === null) return "—";
  const pct = (ratio * 100).toFixed(1);
  return ratio < 0 ? `−${pct.slice(1)}%` : ratio > 0 ? `+${pct}%` : "0.0%";
}

// ---------------------------------------------------------------------------
// Add-key wizard: which template models are selected
// ---------------------------------------------------------------------------

/** A model the provider refused (403) cannot be enabled for this key. */
export function selectable(model: Pick<ProposedModel, "access">): boolean {
  return model.access !== "denied";
}

export type SelectionPreset = "recommended" | "all" | "none";

/** Recommended: the template's recommended models the key verifiably reaches. */
export function presetSelection(models: ProposedModel[], preset: SelectionPreset): Set<string> {
  if (preset === "none") return new Set();
  return new Set(
    models
      .filter((m) => selectable(m) && (preset === "all" || (m.recommended && m.access === "verified")))
      .map((m) => m.model_public_id),
  );
}

/** Which preset the current selection equals, if any (drives the segmented control). */
export function matchingPreset(models: ProposedModel[], selected: ReadonlySet<string>): SelectionPreset | "" {
  for (const preset of ["recommended", "all", "none"] as const) {
    const want = presetSelection(models, preset);
    if (want.size === selected.size && [...want].every((id) => selected.has(id))) return preset;
  }
  return "";
}

/**
 * The create body's mappings: every template model, enabled where selected,
 * so the key's model list keeps the unselected ones as switches to turn on
 * later ("7 / 9 models"). A denied model is never sent enabled.
 */
export function mappingsFor(models: ProposedModel[], selected: ReadonlySet<string>): ModelMapping[] {
  return models.map((m) => ({
    model_public_id: m.model_public_id,
    upstream_model_id: m.upstream_model_id,
    enabled: selectable(m) && selected.has(m.model_public_id),
  }));
}

/** Next priority for a new key: after the last existing one. */
export function nextSortOrder(existing: { sort_order: number }[]): number {
  return existing.reduce((max, c) => Math.max(max, c.sort_order), 0) + 1;
}

// ---------------------------------------------------------------------------
// Shared labels
// ---------------------------------------------------------------------------

export type Tone = "green" | "red" | "amber" | "blue" | "primary" | "gray" | "purple";

export function statusPill(status: CredentialStatus): { label: string; tone: Tone } {
  if (status === "active") return { label: "Active", tone: "green" };
  if (status === "invalid") return { label: "Invalid · auto-disabled", tone: "red" };
  return { label: "Disabled", tone: "gray" };
}

export function accessPill(access: ModelAccess): { label: string; tone: Tone } {
  switch (access) {
    case "verified":
      return { label: "Verified", tone: "green" };
    case "denied":
      return { label: "No access · 403", tone: "red" };
    case "unlisted":
      return { label: "Not listed for this key", tone: "gray" };
    default:
      return { label: "Unverified", tone: "gray" };
  }
}

export function eventPill(kind: string): { label: string; tone: Tone } {
  const k = kind.toLowerCase();
  if (k.includes("auto")) return { label: "Auto-disabled", tone: "red" };
  if (k.includes("fallback")) return { label: "Fallback on", tone: "amber" };
  if (k.includes("rotat")) return { label: "Rotated", tone: "blue" };
  if (k.includes("test")) return { label: "Tested", tone: "green" };
  if (k.includes("model")) return { label: "Models updated", tone: "gray" };
  if (k.includes("enabl")) return { label: "Enabled", tone: "green" };
  if (k.includes("disabl")) return { label: "Disabled", tone: "gray" };
  if (k.includes("creat")) return { label: "Created", tone: "gray" };
  const words = kind.replace(/[_-]+/g, " ").trim();
  return { label: words ? words[0].toUpperCase() + words.slice(1) : "Event", tone: "gray" };
}

export const PRECEDENCE_OPTIONS: { value: Precedence; title: string; description: string }[] = [
  { value: "org_first", title: "Your key first", description: "Fall back to Tokamak once, charged at list price. Default." },
  { value: "org_only", title: "Your key only", description: "Never fall back. Requests fail with 503 byok_key_unavailable." },
  { value: "platform_first", title: "Tokamak first", description: "Tokamak serves every model it offers; your key serves only the ones it does not." },
];

/** "Sep 27, 09:12" in the viewer's zone. */
export function formatEventTime(iso: string | null | undefined): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const date = d.toLocaleDateString("en-US", { month: "short", day: "numeric" });
  const time = d.toLocaleTimeString("en-US", { hour: "2-digit", minute: "2-digit", hour12: false });
  return `${date}, ${time}`;
}

/** "Sep 22" in the viewer's zone. */
export function formatShortDate(iso: string | null | undefined): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleDateString("en-US", { month: "short", day: "numeric" });
}

/** The byok/usage window for an analytics range preset (the endpoint takes whole days). */
export function byokDaysForRange(range: string | undefined): number {
  switch (range) {
    case "today":
    case "24h":
      return 1;
    case "30d":
      return 30;
    case "90d":
      return 90;
    default:
      return 7;
  }
}

/** Short catalog name: "anthropic/claude-opus-5-5" → "claude-opus-5-5". */
export function modelTail(id: string): string {
  return id.includes("/") ? id.slice(id.lastIndexOf("/") + 1) : id;
}

/** Claude Code's model env lines from a template's tier defaults, in opus / sonnet / haiku order. */
export function claudeCodeEnvLines(models: { model_public_id: string; claude_tier?: string }[]): string[] {
  const lines: string[] = [];
  for (const tier of ["opus", "sonnet", "haiku"] as const) {
    const model = models.find((m) => m.claude_tier === tier);
    if (model) lines.push(`ANTHROPIC_DEFAULT_${tier.toUpperCase()}_MODEL=${model.model_public_id}`);
  }
  return lines;
}

/** How a by-source row reads: who served it, and on what price basis. */
export function sourceRowLabel(row: ByokUsage["by_source"][number]): { name: string; sub: string } {
  if (row.source === "tokamak") return { name: "Billed by Tokamak", sub: "Tokamak capacity · list price" };
  if (row.source === "org_key_fallback") return { name: "Fallback", sub: `${row.alias ? `${row.alias} failed` : "your key failed"} → Tokamak` };
  return { name: row.alias || "Your key", sub: "your key · internal price" };
}

/** Whether Tokamak serves a member's request for the model while its key is down; the server decides (falls_back). */
export function modelFallsBack(model: { falls_back?: boolean }, precedence: string): boolean {
  return model.falls_back ?? precedence !== "org_only";
}

// ---------------------------------------------------------------------------
// Custom mappings (a Tokamak model sent upstream under another id)
// ---------------------------------------------------------------------------

export interface CustomMappingRow {
  model_public_id: string;
  upstream_model_id: string;
}

/** Why a row cannot be saved, or null when it can. */
export function customMappingError(kind: ProviderKind, row: CustomMappingRow): string | null {
  const id = row.model_public_id.trim();
  const up = row.upstream_model_id.trim();
  if (!id && !up) return null;
  if (!id.startsWith(`${kind}/`) || id.length <= kind.length + 1) return `The Tokamak model starts with ${kind}/`;
  if (!up) return "Enter the id your provider expects";
  if ([...up].some((ch) => ch.charCodeAt(0) <= 32 || ch.charCodeAt(0) === 127)) return "The upstream id has no spaces";
  return null;
}

/** Custom rows over the template's: a custom row for a template model replaces it; empty rows are dropped. */
export function withCustomMappings(base: ModelMapping[], rows: CustomMappingRow[]): ModelMapping[] {
  const custom = rows
    .map((r) => ({ model_public_id: r.model_public_id.trim(), upstream_model_id: r.upstream_model_id.trim(), enabled: true }))
    .filter((r) => r.model_public_id && r.upstream_model_id);
  const ids = new Set(custom.map((r) => r.model_public_id));
  return [...base.filter((m) => !ids.has(m.model_public_id)), ...custom];
}

