/**
 * Shared utilities for the personal usage surfaces (My usage, API keys).
 *
 * The rich analytics page (@tokamak/analytics) carries its own formatting and
 * window logic; what stays here is what the limits meters and the personal
 * charts still read. The hex CHART_COLORS palette and the leaderboard merge
 * helpers left with the platform pages they served.
 */

export type DateRangePreset = "15m" | "1h" | "4h" | "12h" | "24h" | "7d" | "14d" | "30d" | "90d" | "all";

const ALL_TIME_START_DATE = "2020-01-01";
export function getDateRange(preset: DateRangePreset): {
  startDate: string;
  endDate: string;
} {
  const endDate = new Date();

  if (preset === "all") {
    return {
      startDate: ALL_TIME_START_DATE,
      endDate: endDate.toISOString().split("T")[0],
    };
  }

  const startDate = new Date();

  switch (preset) {
    case "15m": startDate.setMinutes(startDate.getMinutes() - 15); break;
    case "1h": startDate.setHours(startDate.getHours() - 1); break;
    case "4h": startDate.setHours(startDate.getHours() - 4); break;
    case "12h": startDate.setHours(startDate.getHours() - 12); break;
    case "24h": startDate.setHours(startDate.getHours() - 24); break;
    case "7d": startDate.setDate(startDate.getDate() - 7); break;
    case "14d": startDate.setDate(startDate.getDate() - 14); break;
    case "30d": startDate.setDate(startDate.getDate() - 30); break;
    case "90d": startDate.setDate(startDate.getDate() - 90); break;
  }

  const isRealtime = ["15m", "1h", "4h", "12h", "24h"].includes(preset);

  return {
    startDate: isRealtime ? startDate.toISOString() : startDate.toISOString().split("T")[0],
    endDate: isRealtime ? endDate.toISOString() : endDate.toISOString().split("T")[0],
  };
}

export function formatNumber(num: number): string {
  if (num >= 1_000_000_000) return (num / 1_000_000_000).toFixed(1) + "B";
  if (num >= 1_000_000) return (num / 1_000_000).toFixed(1) + "M";
  if (num >= 1_000) return (num / 1_000).toFixed(1) + "K";
  return num.toLocaleString();
}

export function formatCurrency(value: number): string {
  if (isNaN(value) || value === 0) return "$0.00";
  if (value < 0.01) return `$${value.toFixed(4)}`;
  return `$${value.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`;
}

export function formatTokens(n: number): string {
  if (n >= 1_000_000) return (n / 1_000_000).toFixed(2) + "M";
  if (n >= 1_000) return (n / 1_000).toFixed(1) + "K";
  return n.toLocaleString();
}

/**
 * Parse a cost value that may arrive as a number, decimal-as-string ("0.000234"),
 * null, or undefined. Used by every analytics surface that reads
 * `estimated_cost_usd` off a token-usage payload. Centralised here so the
 * `parseFloat(value ?? "0")` pattern doesn't drift across 5+ call sites
 * (analytics-plan.md §E).
 */
export function parseCost(value: number | string | null | undefined): number {
  if (value == null) return 0;
  if (typeof value === "number") return Number.isFinite(value) ? value : 0;
  const parsed = parseFloat(value);
  return Number.isFinite(parsed) ? parsed : 0;
}
