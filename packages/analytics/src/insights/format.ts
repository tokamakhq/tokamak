import { formatInt } from "../lib/format";

/** "16.7 h" for long spans, "42 min" under an hour, "12 s" under a minute. */
export function formatActive(seconds: number | null | undefined): string {
  if (seconds == null || !Number.isFinite(seconds) || seconds <= 0) return "0 min";
  if (seconds < 60) return `${Math.round(seconds)} s`;
  if (seconds < 3600) return `${Math.round(seconds / 60)} min`;
  const hours = seconds / 3600;
  return `${hours >= 100 ? Math.round(hours) : hours.toFixed(1)} h`;
}

/** "+957 −77" for a lines-changed cell. */
export function formatLines(added: number, removed: number): string {
  return `+${formatInt(added)} −${formatInt(removed)}`;
}

/** Share as a whole percentage, "—" when the whole is zero. */
export function formatShare(part: number, whole: number): string {
  if (!whole) return "—";
  return `${Math.round((part / whole) * 100)}%`;
}

/** Cache hit rate from the client's reported tokens: cache reads over all input-side tokens. */
export function cacheHitRate(t: { input: number; cache_read: number; cache_creation: number } | undefined): number | null {
  if (!t) return null;
  const denominator = t.input + t.cache_read + t.cache_creation;
  return denominator > 0 ? t.cache_read / denominator : null;
}

/** Sums 24-hour cells of a member×hour heat map into one hour-of-day profile. */
export function hourProfile(rows: { cells: { hour: number; active_minutes: number }[] }[] | undefined): number[] {
  const out = new Array<number>(24).fill(0);
  for (const row of rows ?? []) for (const c of row.cells) if (c.hour >= 0 && c.hour < 24) out[c.hour] += c.active_minutes;
  return out;
}

/** The share of active minutes falling in [from, to) local hours, wrapping past midnight. */
export function hourShare(profile: number[], from: number, to: number): number | null {
  const total = profile.reduce((a, b) => a + b, 0);
  if (!total) return null;
  let part = 0;
  for (let h = from; h !== to; h = (h + 1) % 24) part += profile[h] ?? 0;
  return part / total;
}
