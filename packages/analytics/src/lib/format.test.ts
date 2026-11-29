import { describe, expect, it } from "vitest";
import {
  computeDelta,
  formatCompact,
  formatCount,
  formatCurrency,
  formatCurrencyCompact,
  formatDelta,
  formatDuration,
  formatPercent,
  formatRelative,
  parseNumber,
  shortId,
  shortModelName,
} from "./format";

describe("parseNumber", () => {
  it("reads the API's decimal strings and tolerates garbage", () => {
    expect(parseNumber("0.000123")).toBeCloseTo(0.000123);
    expect(parseNumber(12)).toBe(12);
    expect(parseNumber(null)).toBe(0);
    expect(parseNumber("nope")).toBe(0);
  });
});

describe("formatCompact", () => {
  it("scales with a short suffix and no trailing zeros", () => {
    expect(formatCompact(0)).toBe("0");
    expect(formatCompact(999)).toBe("999");
    expect(formatCompact(1200)).toBe("1.2K");
    expect(formatCompact(10_000)).toBe("10K");
    expect(formatCompact(3_400_000)).toBe("3.4M");
    expect(formatCompact(2_000_000_000)).toBe("2B");
    expect(formatCompact(1.5)).toBe("1.5");
  });
});

describe("formatCurrency", () => {
  it("shows sub-cent spend rather than rounding it to nothing", () => {
    expect(formatCurrency(0)).toBe("$0.00");
    expect(formatCurrency("0.000001234567")).toBe("<$0.0001");
    expect(formatCurrency("-0.000001234567")).toBe(">-$0.0001");
    expect(formatCurrency("0.0001")).toBe("$0.0001");
    expect(formatCurrency("0.0042")).toBe("$0.0042");
    expect(formatCurrency(0.42)).toBe("$0.420");
    expect(formatCurrency(12.345)).toBe("$12.35");
    expect(formatCurrency(1234.5)).toBe("$1,234.50");
    expect(formatCurrency(-3)).toBe("-$3.00");
  });
  it("has a compact axis form", () => {
    expect(formatCurrencyCompact(0)).toBe("$0");
    expect(formatCurrencyCompact("0.000001234567")).toBe("<$0.0001");
    expect(formatCurrencyCompact("-0.000001234567")).toBe(">-$0.0001");
    expect(formatCurrencyCompact(1500)).toBe("$1.5K");
    expect(formatCurrencyCompact(0.5)).toBe("$0.50");
    expect(formatCurrencyCompact(7)).toBe("$7");
  });
});

describe("formatPercent / formatDuration", () => {
  it("formats rates and latencies with sensible units", () => {
    expect(formatPercent(0.1234)).toBe("12.3%");
    expect(formatPercent(null)).toBe("—");
    expect(formatDuration(820)).toBe("820 ms");
    expect(formatDuration(1240)).toBe("1.24 s");
    expect(formatDuration(90_000)).toBe("1.5 min");
    expect(formatDuration(null)).toBe("—");
  });
});

describe("deltas", () => {
  it("tells new traffic from growth, and flat from noise", () => {
    expect(computeDelta(10, 0)).toEqual({ ratio: null, direction: "new" });
    expect(computeDelta(0, 0)).toEqual({ ratio: null, direction: "flat" });
    expect(computeDelta(125, 100)).toEqual({ ratio: 0.25, direction: "up" });
    expect(computeDelta(75, 100)).toEqual({ ratio: -0.25, direction: "down" });
    expect(computeDelta(100.01, 100).direction).toBe("flat");
  });
  it("renders with a sign and a sane precision", () => {
    expect(formatDelta(computeDelta(125, 100))).toBe("+25.0%");
    expect(formatDelta(computeDelta(50, 100))).toBe("−50.0%");
    expect(formatDelta(computeDelta(300, 100))).toBe("+200%");
    expect(formatDelta(computeDelta(5, 0))).toBe("new");
    expect(formatDelta(computeDelta(100, 100))).toBe("±0%");
    expect(formatDelta(computeDelta(0, 0))).toBe("—");
  });
});

describe("labels", () => {
  it("shortens models and ids for tight cells", () => {
    expect(shortModelName("anthropic/claude-sonnet-4-5-20250929", 12)).toBe("claude-sonn…");
    expect(shortModelName("gpt-4o")).toBe("gpt-4o");
    expect(shortId("a3f1c5d2-8b4e-4f6a-9c7d-1e2f3a4b5c6d")).toBe("a3f1c5d2…5c6d");
    expect(shortId("short")).toBe("short");
  });
  it("describes recency relative to now", () => {
    const now = new Date("2026-09-02T12:00:00Z");
    expect(formatRelative("2026-09-02T11:59:40Z", now)).toBe("just now");
    expect(formatRelative("2026-09-02T11:15:00Z", now)).toBe("45m ago");
    expect(formatRelative("2026-09-02T03:00:00Z", now)).toBe("9h ago");
    expect(formatRelative("2026-08-30T03:00:00Z", now)).toBe("3d ago");
    expect(formatRelative("garbage", now)).toBe("—");
  });
});

describe("formatCount", () => {
  it("agrees the noun with the number", () => {
    expect(formatCount(1, "request")).toBe("1 request");
    expect(formatCount(0, "request")).toBe("0 requests");
    expect(formatCount(1234, "request")).toBe("1,234 requests");
    expect(formatCount(1, "key", "keys")).toBe("1 key");
  });
});
