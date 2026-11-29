import { describe, expect, it } from "vitest";
import {
  defaultFormValues,
  formatPeriod,
  modelSetLabel,
  periodFields,
  toPayload,
  formatInZone,
  lastDayOf,
  zonedDay,
  zonedMidnight,
} from "./shared";
import { policyFormSchema } from "./policy-form-schema";
import { patternMatches, patternsFor } from "./model-patterns";
import { periodRatio } from "./budget-math";

describe("budget periods", () => {
  it("describes each kind with its zone", () => {
    const base = { window_seconds: 86400, time_zone: "Asia/Ho_Chi_Minh" };
    expect(formatPeriod({ ...base, window_kind: "rolling", rolling_days: 7 })).toBe("rolling 7 days (Asia/Ho_Chi_Minh)");
    expect(formatPeriod({ ...base, window_kind: "calendar_week" })).toBe("calendar week, Monday start (Asia/Ho_Chi_Minh)");
    expect(formatPeriod({ ...base, window_kind: "calendar_quarter", time_zone: undefined })).toBe("calendar quarter (UTC)");
    expect(formatPeriod({ ...base, window_kind: "fixed" })).toBe("24 hours");
    // A range ending (exclusively) at 1 Jan 00:00 in Ho Chi Minh City ends on 31 Dec there.
    expect(formatPeriod({ ...base, window_kind: "date_range", starts_at: "2026-09-30T17:00:00Z", ends_at: "2026-12-31T17:00:00Z" })).toBe("1 Oct 2026 – 31 Dec 2026");
  });

  it("turns a local day into that zone's midnight, across DST", () => {
    expect(zonedMidnight("2026-10-01", "Asia/Ho_Chi_Minh")).toBe("2026-09-30T17:00:00.000Z");
    expect(zonedMidnight("2026-11-01", "America/New_York")).toBe("2026-11-01T04:00:00.000Z");
    expect(zonedMidnight("2026-11-02", "America/New_York")).toBe("2026-11-02T05:00:00.000Z");
    expect(zonedMidnight("not a day", "UTC")).toBeNull();
    expect(zonedDay("2026-09-30T17:00:00Z", "Asia/Ho_Chi_Minh")).toBe("2026-10-01");
  });

  it("shows a boundary in the budget's zone", () => {
    expect(formatInZone("2026-09-28T17:00:00Z", "Asia/Ho_Chi_Minh")).toMatch(/^29 Sept?, 00:00/);
    expect(formatInZone(undefined, "UTC")).toBe("—");
  });

  it("sends only the fields of the chosen kind", () => {
    // Last day 31 Dec: the half-open range ends at the midnight after it.
    const form = { ...defaultFormValues, window_kind: "date_range" as const, starts_on: "2026-10-01", ends_on: "2026-12-31", time_zone: "UTC", rolling_days: "7" };
    expect(periodFields(form)).toEqual({ rolling_days: null, starts_at: "2026-10-01T00:00:00.000Z", ends_at: "2027-01-01T00:00:00.000Z" });
    expect(periodFields({ ...form, time_zone: "Asia/Ho_Chi_Minh" }).ends_at).toBe("2026-12-31T17:00:00.000Z");
    expect(zonedDay(new Date(new Date("2027-01-01T00:00:00Z").getTime() - 1).toISOString(), "UTC")).toBe("2026-12-31");
    const rolling = toPayload({ ...form, window_kind: "rolling" });
    expect(rolling.rolling_days).toBe(7);
    expect(rolling.starts_at).toBeNull();
  });

  it("validates rolling length and range order", () => {
    const base = { ...defaultFormValues, scope_kind: "organization" as const, scope_id: "1", limit_usd: "10" };
    expect(policyFormSchema.safeParse({ ...base, window_kind: "rolling", rolling_days: "91" }).success).toBe(false);
    expect(policyFormSchema.safeParse({ ...base, window_kind: "rolling", rolling_days: "7" }).success).toBe(true);
    expect(policyFormSchema.safeParse({ ...base, window_kind: "date_range", starts_on: "2026-10-02", ends_on: "2026-10-01" }).success).toBe(false);
    expect(policyFormSchema.safeParse({ ...base, window_kind: "date_range", starts_on: "2026-10-01", ends_on: "2026-10-01" }).success).toBe(true);
  });

  it("checks the duration only for a fixed-duration budget", () => {
    const base = { ...defaultFormValues, scope_kind: "organization" as const, scope_id: "1", limit_usd: "10" };
    // "Custom duration" empties window_seconds; switching to a calendar period
    // unmounts that input, so its rule must not block the save.
    expect(policyFormSchema.safeParse({ ...base, window_kind: "calendar_month", window_seconds: "" }).success).toBe(true);
    const fixed = policyFormSchema.safeParse({ ...base, window_kind: "fixed", window_seconds: "" });
    expect(fixed.success).toBe(false);
    expect(fixed.error?.issues[0]?.path).toEqual(["window_seconds"]);
    expect(policyFormSchema.safeParse({ ...base, window_kind: "fixed", window_seconds: "3600" }).success).toBe(true);
  });

  it("reads a date range's last day, and nothing from an unparsable end", () => {
    expect(lastDayOf("2026-10-01T17:00:00Z", "Asia/Ho_Chi_Minh")).toBe("2026-10-01");
    expect(lastDayOf("not a date", "UTC")).toBe("");
    expect(lastDayOf(null, "UTC")).toBe("");
  });
});

describe("model sets", () => {
  it("offers model-line and vendor patterns, skipping version tails", () => {
    expect(patternsFor("anthropic/claude-opus-5-5")).toEqual(["anthropic/claude-opus-*", "anthropic/claude-*", "anthropic/*"]);
    // "6" is a version segment, so a gpt-6-* line is not offered.
    expect(patternsFor("openai/gpt-6-sol")).toEqual(["openai/gpt-*", "openai/*"]);
    expect(patternsFor("no-vendor")).toEqual([]);
    expect(patternMatches("anthropic/claude-opus-*", "anthropic/claude-opus-4-8")).toBe(true);
    expect(patternMatches("anthropic/claude-opus-*", "anthropic/claude-sonnet-5")).toBe(false);
  });

  it("labels a budget by its set, else all models", () => {
    const p = { id: 1, scope_kind: "team", allocation: "shared", window_seconds: 1, enabled: true, enforcement_mode: "block" } as UsageLimitPolicy;
    expect(modelSetLabel(p)).toBe("All models");
    expect(modelSetLabel({ ...p, model_patterns: ["anthropic/*"], model_ids: ["openai/gpt-6-sol"] })).toBe("anthropic/*, openai/gpt-6-sol");
  });
});

describe("period ratio", () => {
  it("is the furthest-along dimension including reservations", () => {
    const p = { limit_usd: "10", limit_requests: 4 } as UsageLimitPolicy;
    expect(periodRatio(p, { used: { cost_usd: "2", requests: 1, total_tokens: 0 }, reserved: { cost_usd: "1", requests: 2, total_tokens: 0 } })).toBe(0.75);
    expect(periodRatio(p, undefined)).toBe(0);
  });
});
