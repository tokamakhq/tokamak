import type { DateWindow, Granularity, RangePreset, SeriesPoint } from "../types";

// Windows, buckets and the zero-fill that makes a time-series honest: a gap in
// the rollups is a bucket with nothing in it, and a chart that skips it lies
// about the shape of the traffic.

export const RANGE_PRESETS: { value: RangePreset; label: string; days: number }[] = [
  { value: "today", label: "Today", days: 1 },
  { value: "week", label: "This week", days: 7 },
  { value: "24h", label: "24 hours", days: 1 },
  { value: "7d", label: "7 days", days: 7 },
  { value: "30d", label: "30 days", days: 30 },
  { value: "90d", label: "90 days", days: 90 },
];

const DAY_MS = 24 * 60 * 60 * 1000;
export const MAX_CUSTOM_DAYS = 366;

// The reliability endpoints read the raw fact table with percentile sorts, so
// the server bounds their window (tokenusage.MaxReliabilitySpan). The client
// checks the same bound and skips the request past it, showing the aggregate
// tiles and an explanation instead of an error.
export const MAX_RELIABILITY_DAYS = 92;

function utcDate(d: Date): string {
  return d.toISOString().slice(0, 10);
}

/**
 * The window a preset means right now. The 24-hour preset is a rolling
 * datetime window; day presets are whole calendar days (UTC) ending today,
 * counting today — "7 days" is seven days, not eight.
 */
export function windowForPreset(preset: RangePreset, now: Date = new Date()): DateWindow {
  if (preset === "24h") {
    // Floored to the minute: the window is part of every query key, so a
    // millisecond-fresh `now` on each render would re-key — and refetch —
    // every panel on every render.
    const end = Math.floor(now.getTime() / 60_000) * 60_000;
    return {
      start: new Date(end - DAY_MS).toISOString(),
      end: new Date(end).toISOString(),
    };
  }
  const today = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate()));
  if (preset === "today") {
    return { start: utcDate(today), end: utcDate(today) };
  }
  if (preset === "week") {
    // ISO week: Monday through today, UTC. Sunday is day 0 and belongs to the
    // week that began six days earlier.
    const sinceMonday = (today.getUTCDay() + 6) % 7;
    return { start: utcDate(new Date(today.getTime() - sinceMonday * DAY_MS)), end: utcDate(today) };
  }
  const days = RANGE_PRESETS.find((p) => p.value === preset)?.days ?? 7;
  const start = new Date(today.getTime() - (days - 1) * DAY_MS);
  return { start: utcDate(start), end: utcDate(today) };
}

/**
 * Validates a custom `YYYY-MM-DD` pair; null when unusable. Reversed and
 * over-long windows are refused, and so is a window ending after today (UTC):
 * usage is historical, and a future bound would silently read as "through
 * now" while claiming otherwise.
 */
export function customWindow(start?: string, end?: string, now: Date = new Date()): DateWindow | null {
  if (!start || !end) return null;
  // Activity drilldowns preserve a precise UTC bucket instead of silently
  // falling back to seven days. The date picker still supplies whole dates.
  const instant = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,3})?Z$/;
  if (instant.test(start) && instant.test(end)) {
    const s = Date.parse(start);
    const e = Date.parse(end);
    // A drilldown that reaches past now would silently read as "through now".
    return Number.isFinite(s) && Number.isFinite(e) && e > s && e <= now.getTime() && e - s <= MAX_CUSTOM_DAYS * DAY_MS ? { start, end } : null;
  }
  if (!/^\d{4}-\d{2}-\d{2}$/.test(start) || !/^\d{4}-\d{2}-\d{2}$/.test(end)) return null;
  const s = Date.parse(`${start}T00:00:00Z`);
  const e = Date.parse(`${end}T00:00:00Z`);
  if (Number.isNaN(s) || Number.isNaN(e) || e < s) return null;
  if ((e - s) / DAY_MS + 1 > MAX_CUSTOM_DAYS) return null;
  const today = Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate());
  if (e > today) return null;
  return { start, end };
}

/** Resolves view state into the window the API is asked for. */
export function resolveWindow(
  range: RangePreset,
  start: string | undefined,
  end: string | undefined,
  now: Date = new Date(),
): DateWindow {
  if (range === "custom") {
    return customWindow(start, end, now) ?? windowForPreset("7d", now);
  }
  return windowForPreset(range, now);
}

/** Absolute bounds of a window: date-only bounds span whole UTC days. */
export function windowBounds(window: DateWindow): { start: Date; end: Date } {
  const dateOnly = /^\d{4}-\d{2}-\d{2}$/;
  const start = dateOnly.test(window.start)
    ? new Date(`${window.start}T00:00:00Z`)
    : new Date(window.start);
  const end = dateOnly.test(window.end)
    ? new Date(new Date(`${window.end}T00:00:00Z`).getTime() + DAY_MS)
    : new Date(window.end);
  return { start, end };
}

/** Whole days a window covers (fractional for datetime windows). */
export function windowDays(window: DateWindow): number {
  const { start, end } = windowBounds(window);
  return (end.getTime() - start.getTime()) / DAY_MS;
}

/** Whether a window is short enough for the reliability endpoints. */
export function reliabilityAvailable(window: DateWindow): boolean {
  return windowDays(window) <= MAX_RELIABILITY_DAYS;
}

/** Mirrors the server's default: ≤2 days → 5min, ≤14 days → hour, else day. */
export function defaultGranularity(window: DateWindow): Granularity {
  const days = windowDays(window);
  if (days <= 2) return "5min";
  if (days <= 14) return "hour";
  return "day";
}

/**
 * Granularities worth offering for a window. Five-minute buckets stay
 * legible up to a week (~2k points); hours up to 90 days; days always.
 */
export function granularitiesFor(window: DateWindow): Granularity[] {
  const days = windowDays(window);
  const out: Granularity[] = [];
  if (days <= 7) out.push("5min");
  if (days <= 92) out.push("hour");
  out.push("day");
  return out;
}

export function effectiveGranularity(window: DateWindow, requested?: Granularity): Granularity {
  const allowed = granularitiesFor(window);
  if (requested && allowed.includes(requested)) return requested;
  const preferred = defaultGranularity(window);
  return allowed.includes(preferred) ? preferred : allowed[allowed.length - 1];
}

export const GRANULARITY_LABELS: Record<Granularity, string> = {
  "5min": "5 min",
  hour: "Hour",
  day: "Day",
};

const STEP_MS: Record<Granularity, number> = {
  "5min": 5 * 60 * 1000,
  hour: 60 * 60 * 1000,
  day: DAY_MS,
};

/** Floors a time to its bucket start (UTC days for the day granularity). */
export function bucketStart(t: Date, g: Granularity): Date {
  if (g === "day") {
    return new Date(Date.UTC(t.getUTCFullYear(), t.getUTCMonth(), t.getUTCDate()));
  }
  const step = STEP_MS[g];
  return new Date(Math.floor(t.getTime() / step) * step);
}

/**
 * Every bucket the window overlaps, in order — from the bucket containing the
 * start up to but excluding a bucket starting exactly at the end, which is the
 * server's half-open rule (a bucket that begins at the window end belongs to
 * the next window). A day bucket ending at 23:59:59 is still included because
 * its midnight start is strictly before that end. Bounded by a cap so a
 * misconfigured window cannot allocate without end.
 */
export function bucketSequence(window: DateWindow, g: Granularity): Date[] {
  const { start, end } = windowBounds(window);
  const step = STEP_MS[g];
  const out: Date[] = [];
  const cap = 10_000;
  for (let t = bucketStart(start, g).getTime(); t < end.getTime() && out.length < cap; t += step) {
    out.push(new Date(t));
  }
  return out;
}

export interface FilledPoint {
  time: number;
  iso: string;
  requests: number;
  promptTokens: number;
  completionTokens: number;
  totalTokens: number;
  cost: number;
}

/** Merges API points onto the full bucket sequence, zero-filling the gaps. */
export function fillSeries(points: SeriesPoint[], window: DateWindow, g: Granularity): FilledPoint[] {
  const byBucket = new Map<number, SeriesPoint>();
  for (const p of points) {
    const t = bucketStart(new Date(p.bucket_time), g).getTime();
    const existing = byBucket.get(t);
    if (existing) {
      // Two API rows can land in one client bucket (a day series across a
      // zone boundary); sum rather than overwrite.
      byBucket.set(t, {
        ...existing,
        request_count: existing.request_count + p.request_count,
        total_prompt_tokens: existing.total_prompt_tokens + p.total_prompt_tokens,
        total_completion_tokens: existing.total_completion_tokens + p.total_completion_tokens,
        total_tokens: existing.total_tokens + p.total_tokens,
        estimated_cost_usd: num(existing.estimated_cost_usd) + num(p.estimated_cost_usd),
      });
    } else {
      byBucket.set(t, p);
    }
  }
  return bucketSequence(window, g).map((d) => {
    const p = byBucket.get(d.getTime());
    return {
      time: d.getTime(),
      iso: d.toISOString(),
      requests: p?.request_count ?? 0,
      promptTokens: p?.total_prompt_tokens ?? 0,
      completionTokens: p?.total_completion_tokens ?? 0,
      totalTokens: p?.total_tokens ?? 0,
      cost: p ? num(p.estimated_cost_usd) : 0,
    };
  });
}

function num(v: string | number): number {
  const n = typeof v === "number" ? v : Number.parseFloat(v);
  return Number.isFinite(n) ? n : 0;
}

/** Axis/tooltip label for a bucket, sized to the window. */
export function formatBucketLabel(time: number, g: Granularity, window: DateWindow): string {
  const d = new Date(time);
  if (g === "day") {
    return d.toLocaleDateString("en-US", { month: "short", day: "numeric", timeZone: "UTC" });
  }
  const sameDay = windowDays(window) <= 1;
  if (sameDay) {
    return d.toLocaleTimeString("en-US", { hour: "2-digit", minute: "2-digit", hour12: false });
  }
  return d.toLocaleString("en-US", {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
}

/** Human description of a window for headers: "Aug 18 – Aug 24, 2026". */
export function describeWindow(window: DateWindow): string {
  const { start, end: exclusiveEnd } = windowBounds(window);
  const end = /^\d{4}-\d{2}-\d{2}$/.test(window.end) ? new Date(exclusiveEnd.getTime() - 1) : exclusiveEnd;
  const fmt = (d: Date, withYear: boolean) =>
    d.toLocaleDateString("en-US", {
      month: "short",
      day: "numeric",
      ...(withYear ? { year: "numeric" } : {}),
      timeZone: "UTC",
    });
  return `${fmt(start, false)} – ${fmt(end, true)}`;
}
