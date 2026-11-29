import { describe, expect, it } from "vitest";
import {
  bucketSequence,
  customWindow,
  defaultGranularity,
  effectiveGranularity,
  fillSeries,
  formatBucketLabel,
  granularitiesFor,
  resolveWindow,
  windowDays,
  windowForPreset,
} from "./ranges";

const now = new Date("2026-09-02T10:30:00Z");

describe("windowForPreset", () => {
  it("makes day presets whole UTC days ending today, counting today", () => {
    expect(windowForPreset("7d", now)).toEqual({ start: "2026-08-27", end: "2026-09-02" });
    expect(windowForPreset("30d", now)).toEqual({ start: "2026-08-04", end: "2026-09-02" });
    expect(windowForPreset("90d", now)).toEqual({ start: "2026-06-05", end: "2026-09-02" });
  });
  it("makes the 24-hour preset a rolling datetime window, floored to the minute", () => {
    expect(windowForPreset("24h", now)).toEqual({
      start: "2026-09-01T10:30:00.000Z",
      end: "2026-09-02T10:30:00.000Z",
    });
    // Seconds and milliseconds never reach the window (they would re-key every query).
    expect(windowForPreset("24h", new Date("2026-09-02T10:30:41.873Z"))).toEqual(windowForPreset("24h", now));
  });
});

describe("customWindow", () => {
  it("preserves valid precise UTC buckets and rejects inverted or mixed bounds", () => {
    const start = "2026-09-08T01:00:00.000Z";
    const end = "2026-09-08T01:59:59.999Z";
    // A bucket is preserved when it lies in the past relative to now; a window
    // that reaches past now is refused like any other future end.
    expect(resolveWindow("custom", start, end, new Date("2026-09-08T02:00:00.000Z"))).toEqual({ start, end });
    expect(customWindow(end, start)).toBeNull();
    expect(customWindow(start, start)).toBeNull();
    expect(customWindow(start, "2026-09-08")).toBeNull();
    expect(customWindow(start, "2028-09-08T01:00:00.000Z")).toBeNull();
  });
  it("accepts an ordered pair of dates within the API's year", () => {
    expect(customWindow("2026-08-01", "2026-08-31")).toEqual({ start: "2026-08-01", end: "2026-08-31" });
    expect(customWindow("2026-08-01", "2026-08-01")).toEqual({ start: "2026-08-01", end: "2026-08-01" });
  });
  it("refuses inverted, malformed, missing or over-long ranges", () => {
    expect(customWindow("2026-08-31", "2026-08-01")).toBeNull();
    expect(customWindow("08/01/2026", "2026-08-31")).toBeNull();
    expect(customWindow(undefined, "2026-08-31")).toBeNull();
    expect(customWindow("2025-01-01", "2026-06-01")).toBeNull();
  });
  it("falls back to a week when the custom range is unusable", () => {
    expect(resolveWindow("custom", "bad", "worse", now)).toEqual(windowForPreset("7d", now));
    expect(resolveWindow("custom", "2026-08-01", "2026-08-03", now)).toEqual({ start: "2026-08-01", end: "2026-08-03" });
  });
});

describe("granularity", () => {
  it("mirrors the server's defaults and offers only legible buckets", () => {
    const day = windowForPreset("24h", now);
    const week = windowForPreset("7d", now);
    const month = windowForPreset("30d", now);
    const quarter = windowForPreset("90d", now);
    expect(defaultGranularity(day)).toBe("5min");
    expect(defaultGranularity(week)).toBe("hour");
    expect(defaultGranularity(month)).toBe("day");
    expect(granularitiesFor(day)).toEqual(["5min", "hour", "day"]);
    expect(granularitiesFor(week)).toEqual(["5min", "hour", "day"]);
    expect(granularitiesFor(month)).toEqual(["hour", "day"]);
    expect(granularitiesFor(quarter)).toEqual(["hour", "day"]);
    expect(windowDays(week)).toBeCloseTo(7, 1);
  });
  it("drops a requested granularity the window cannot render", () => {
    const quarter = windowForPreset("90d", now);
    expect(effectiveGranularity(quarter, "5min")).toBe("day");
    expect(effectiveGranularity(quarter, "hour")).toBe("hour");
    expect(effectiveGranularity(windowForPreset("7d", now), undefined)).toBe("hour");
  });
});

describe("buckets and zero-fill", () => {
  it("enumerates every bucket in the window", () => {
    const week = windowForPreset("7d", now);
    expect(bucketSequence(week, "day")).toHaveLength(7);
    expect(bucketSequence(week, "hour")).toHaveLength(7 * 24);
    const day = { start: "2026-09-01T10:30:00.000Z", end: "2026-09-02T10:30:00.000Z" };
    // 24h of 5-minute buckets: the bucket starting exactly at the end is
    // excluded, mirroring the server's half-open window.
    expect(bucketSequence(day, "5min")).toHaveLength(288);
  });
  it("fills gaps with zeros and sums rows that share a bucket", () => {
    const window = { start: "2026-08-24", end: "2026-08-26" };
    const filled = fillSeries(
      [
        { bucket_time: "2026-08-24T00:00:00Z", request_count: 2, total_prompt_tokens: 10, total_completion_tokens: 5, total_tokens: 15, estimated_cost_usd: "0.1" },
        { bucket_time: "2026-08-24T00:00:00Z", request_count: 1, total_prompt_tokens: 1, total_completion_tokens: 1, total_tokens: 2, estimated_cost_usd: "0.05" },
        { bucket_time: "2026-08-26T00:00:00Z", request_count: 4, total_prompt_tokens: 0, total_completion_tokens: 0, total_tokens: 40, estimated_cost_usd: 0.4 },
      ],
      window,
      "day",
    );
    expect(filled.map((p) => p.requests)).toEqual([3, 0, 4]);
    expect(filled[0].totalTokens).toBe(17);
    expect(filled[0].cost).toBeCloseTo(0.15);
    expect(filled[1].iso).toBe("2026-08-25T00:00:00.000Z");
  });
  it("labels buckets to fit the window", () => {
    const week = { start: "2026-08-24", end: "2026-08-30" };
    expect(formatBucketLabel(Date.UTC(2026, 7, 24), "day", week)).toBe("Aug 24");
    const day = { start: "2026-09-01T10:30:00.000Z", end: "2026-09-02T10:30:00.000Z" };
    expect(formatBucketLabel(Date.UTC(2026, 8, 1, 11, 5), "5min", day)).toMatch(/\d{2}:\d{2}/);
    expect(formatBucketLabel(Date.UTC(2026, 7, 25, 3, 0), "hour", week)).toMatch(/Aug 2\d/);
  });
});
