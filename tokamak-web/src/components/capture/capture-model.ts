import type { CaptureExport, CaptureRow, ExportScope, SelfCaptureSummary } from "@/services/capture-service";

// Pure helpers the data-capture surfaces share: time windows, byte and
// duration formatting, status tone and the row markers a table shows. No
// React here, so the pages and the tests read one definition.

export type CaptureRange = "24h" | "7d" | "30d";
export const CAPTURE_RANGES: { value: CaptureRange; label: string }[] = [
  { value: "24h", label: "Last 24 hours" },
  { value: "7d", label: "Last 7 days" },
  { value: "30d", label: "Last 30 days" },
];

const RANGE_MS: Record<CaptureRange, number> = { "24h": 86_400_000, "7d": 7 * 86_400_000, "30d": 30 * 86_400_000 };

export function parseRange(raw: string | undefined): CaptureRange {
  return raw === "7d" || raw === "30d" ? raw : "24h";
}

/**
 * RFC3339 bounds for a preset, rounded down to the minute so a re-render
 * inside the same minute asks the same question (and the list does not
 * refetch on every keystroke elsewhere on the page).
 */
export function rangeWindow(range: CaptureRange, now: number = Date.now()): { from: string; to: string } {
  const end = Math.floor(now / 60_000) * 60_000 + 60_000;
  return { from: new Date(end - RANGE_MS[range]).toISOString(), to: new Date(end).toISOString() };
}

export function formatBytes(n: number | null | undefined): string {
  if (!n || !Number.isFinite(n) || n <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  const i = Math.min(units.length - 1, Math.floor(Math.log(n) / Math.log(1024)));
  return `${(n / 1024 ** i).toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
}

/** 8400 → "8.4 s", 450 → "450 ms", 125000 → "2m 5s". */
export function formatMs(ms: number | null | undefined): string {
  if (ms == null || !Number.isFinite(ms)) return "—";
  if (ms < 1000) return `${Math.round(ms)} ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)} s`;
  const m = Math.floor(ms / 60_000);
  const s = Math.round((ms % 60_000) / 1000);
  return `${m}m ${s}s`;
}

/** Local wall-clock time, "10:41:07". */
export function clockTime(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "—";
  return d.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit", second: "2-digit" });
}

/** "Sep 29, 10:41" for anything older than a clock can say. */
export function shortDateTime(iso: string | null | undefined): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "—";
  return d.toLocaleString("en-US", { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", hour12: false });
}

export type Tone = "success" | "warning" | "destructive" | "info" | "muted";

/** 2xx green, 499 (client went away) and 4xx amber, 5xx red. */
export function statusTone(status: number): Tone {
  if (status >= 200 && status < 300) return "success";
  if (status >= 500) return "destructive";
  if (status >= 400) return "warning";
  return "muted";
}

/** What ended the request: the finish reason on success, the error class otherwise. */
export function stopLabel(row: Pick<CaptureRow, "status" | "finish_reason" | "error_class">): string {
  if (row.status >= 200 && row.status < 300) return row.finish_reason || "—";
  return row.error_class || row.finish_reason || "—";
}

/** The honest-record markers: a cut stream, a clipped body, content left out. */
export function rowMarkers(row: Pick<CaptureRow, "partial" | "truncated" | "content_omitted">): string[] {
  const out: string[] = [];
  if (row.partial) out.push("partial");
  if (row.truncated) out.push("truncated");
  if (row.content_omitted) out.push("omitted");
  return out;
}

export function personLabel(row: { user_name?: string; user_email?: string; user_id?: string }): string {
  return row.user_email || row.user_name || (row.user_id ? `user ${row.user_id}` : "Unknown");
}

export function initials(label: string): string {
  const parts = label.replace(/@.*/, "").split(/[\s._-]+/).filter(Boolean);
  return ((parts[0]?.[0] ?? "?") + (parts[1]?.[0] ?? "")).toUpperCase();
}

const DIALECT_LABEL: Record<string, string> = {
  anthropic_messages: "Anthropic messages",
  openai_chat: "OpenAI chat",
  openai_responses: "OpenAI responses",
  systemone: "SystemOne",
  image_generation: "Image generation",
};

export function dialectLabel(dialect: string | undefined): string {
  return dialect ? DIALECT_LABEL[dialect] ?? dialect : "unknown dialect";
}

/** Normalises a tag the way the server keys them: trimmed, lower-case, no inner spaces. */
export function normalizeTag(raw: string): string {
  return raw.trim().toLowerCase().replace(/\s+/g, "-");
}

export function parseTagList(raw: string | undefined): string[] {
  return (raw ?? "").split(",").map((t) => t.trim()).filter(Boolean);
}

// ---- exports: scope and members' own --------------------------------------

export type ScopeFilter = "all" | ExportScope;

/** An export's scope; servers before member exports send none, which is "org". */
export function scopeOf(exp: CaptureExport): ExportScope {
  return exp.scope === "self" ? "self" : "org";
}

export function filterByScope(rows: CaptureExport[], filter: ScopeFilter): CaptureExport[] {
  return filter === "all" ? rows : rows.filter((e) => scopeOf(e) === filter);
}

/** True while any export still needs polling. */
export function anyActive(rows: CaptureExport[] | null | undefined): boolean {
  return (rows ?? []).some((e) => e.state === "queued" || e.state === "running");
}

/** Why "Export my data" is unavailable, or null when it is available. */
export function selfExportBlocker(summary: SelfCaptureSummary | null | undefined): string | null {
  if (!summary) return "Checking whether you can export…";
  if (!summary.enabled || summary.mode === "off") return "This organization is not recording requests.";
  if (!summary.member_export) return "Your organization's administrators have not turned on member exports.";
  if (summary.mode !== "full") return "This organization records metadata only, so there is no content to export.";
  if (summary.counts && summary.counts.active_exports > 0) return "Your export is still running. Start another once it finishes.";
  return null;
}
