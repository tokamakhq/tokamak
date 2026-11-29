/**
 * Shared utilities for analytics/usage tabs.
 * Centralizes types, formatting, and date range logic
 * used across Overview, Cost, Models, and Users tabs.
 */

export type DateRangePreset = "15m" | "1h" | "4h" | "12h" | "24h" | "7d" | "14d" | "30d" | "90d" | "all";

export type TimeGranularity = "minutes" | "hours" | "days";

export interface DateRangePresetOption {
  value: DateRangePreset;
  label: string;
  group: "realtime" | "days";
}

export const DATE_PRESETS: DateRangePresetOption[] = [
  { value: "15m", label: "Last 15 mins", group: "realtime" },
  { value: "1h", label: "Last hour", group: "realtime" },
  { value: "4h", label: "Last 4 hours", group: "realtime" },
  { value: "12h", label: "Last 12 hours", group: "realtime" },
  { value: "24h", label: "Last 24 hours", group: "realtime" },
  { value: "7d", label: "7 days", group: "days" },
  { value: "14d", label: "14 days", group: "days" },
  { value: "30d", label: "30 days", group: "days" },
  { value: "90d", label: "90 days", group: "days" },
  { value: "all", label: "All Time", group: "days" },
];

const ALL_TIME_START_DATE = "2020-01-01";

export const CHART_COLORS = [
  "#3b82f6", // blue
  "#22c55e", // green
  "#f59e0b", // amber
  "#ef4444", // red
  "#8b5cf6", // violet
  "#ec4899", // pink
  "#06b6d4", // cyan
  "#f97316", // orange
] as const;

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

export function getGranularity(preset: DateRangePreset): TimeGranularity {
  if (preset === "15m") return "minutes";
  if (["1h", "4h", "12h", "24h"].includes(preset)) return "hours";
  return "days";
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

/**
 * Tokens per request. Shared formula so the BE field (avg_tokens_per_request)
 * and any FE-only computation use the same definition. Returns 0 for empty
 * inputs rather than NaN.
 */
export function avgTokensPerRequest(totalTokens: number, requestCount: number): number {
  if (!requestCount || requestCount <= 0) return 0;
  return totalTokens / requestCount;
}

/**
 * Merge leaderboard entries that share the same email.
 * Users may have multiple user_ids that resolve to the same email.
 */
export function mergeLeaderboardByEmail(entries: LeaderboardEntry[]): LeaderboardEntry[] {
  const map = new Map<string, LeaderboardEntry>();
  for (const e of entries) {
    const key = e.email || e.user_id;
    const existing = map.get(key);
    if (existing) {
      existing.total_tokens += e.total_tokens;
      existing.total_prompt_tokens += e.total_prompt_tokens;
      existing.total_completion_tokens += e.total_completion_tokens;
      existing.request_count += e.request_count;
      existing.daily_avg_tokens += e.daily_avg_tokens;
      const avgPerReq = avgTokensPerRequest(existing.total_tokens, existing.request_count);
      existing.avg_tokens_per_request = avgPerReq;
      existing.performance = avgPerReq;
      if (e.daily_usage) {
        const usageMap = new Map<string, number>();
        for (const d of [...(existing.daily_usage ?? []), ...e.daily_usage]) {
          usageMap.set(d.date, (usageMap.get(d.date) ?? 0) + d.total_tokens);
        }
        existing.daily_usage = Array.from(usageMap.entries())
          .sort(([a], [b]) => a.localeCompare(b))
          .map(([date, total_tokens]) => ({ date, total_tokens }));
      }
      const existingCost = parseFloat(existing.estimated_cost_usd ?? "0");
      const newCost = parseFloat(e.estimated_cost_usd ?? "0");
      existing.estimated_cost_usd = (existingCost + newCost).toFixed(4);
    } else {
      map.set(key, { ...e });
    }
  }
  return Array.from(map.values());
}

/**
 * Merge user usage entries that share the same email.
 */
export function mergeUsersByEmail(users: UserUsageDetail[]): UserUsageDetail[] {
  const map = new Map<string, UserUsageDetail>();
  for (const u of users) {
    const key = u.email || u.user_id;
    const existing = map.get(key);
    if (existing) {
      existing.total_tokens += u.total_tokens;
      existing.total_prompt_tokens += u.total_prompt_tokens;
      existing.total_completion_tokens += u.total_completion_tokens;
      existing.request_count += u.request_count;
      const existingCost = parseFloat(existing.estimated_cost_usd ?? "0");
      const newCost = parseFloat(u.estimated_cost_usd ?? "0");
      existing.estimated_cost_usd = (existingCost + newCost).toFixed(4);
    } else {
      map.set(key, { ...u });
    }
  }
  return Array.from(map.values());
}
