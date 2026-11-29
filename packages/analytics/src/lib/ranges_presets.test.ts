import { describe, expect, it } from "vitest";
import { RANGE_PRESETS, customWindow, resolveWindow, windowForPreset } from "./ranges";

// Today and This week are explicit UTC calendar windows; a custom window is
// refused when it reaches into the future, is reversed, or is too long.
describe("calendar presets", () => {
  const tuesday = new Date("2026-09-15T10:30:00Z");
  it("offers Today and This week first", () => {
    expect(RANGE_PRESETS.slice(0, 2).map((p) => p.value)).toEqual(["today", "week"]);
  });
  it("today is the current UTC day", () => {
    expect(windowForPreset("today", tuesday)).toEqual({ start: "2026-09-15", end: "2026-09-15" });
  });
  it("this week runs from Monday through today, UTC", () => {
    expect(windowForPreset("week", tuesday)).toEqual({ start: "2026-09-14", end: "2026-09-15" });
    const sunday = new Date("2026-09-20T02:00:00Z");
    expect(windowForPreset("week", sunday)).toEqual({ start: "2026-09-14", end: "2026-09-20" });
    const monday = new Date("2026-09-14T23:59:00Z");
    expect(windowForPreset("week", monday)).toEqual({ start: "2026-09-14", end: "2026-09-14" });
  });
  it("refuses future, reversed, empty and over-long custom windows", () => {
    expect(customWindow("2026-09-10", "2026-09-16", tuesday)).toBeNull();
    expect(customWindow("2026-09-12", "2026-09-10", tuesday)).toBeNull();
    expect(customWindow("", "2026-09-10", tuesday)).toBeNull();
    expect(customWindow("2025-01-01", "2026-09-15", tuesday)).toBeNull();
    expect(customWindow("2026-09-01", "2026-09-15", tuesday)).toEqual({ start: "2026-09-01", end: "2026-09-15" });
    // The precise-instant form (activity drilldowns) obeys the same bound.
    expect(customWindow("2026-09-13T00:00:00Z", "2027-01-01T00:00:00Z", tuesday)).toBeNull();
    expect(customWindow("2026-09-14T00:00:00Z", "2026-09-15T06:00:00Z", tuesday)).toEqual({ start: "2026-09-14T00:00:00Z", end: "2026-09-15T06:00:00Z" });
    expect(resolveWindow("custom", "2026-09-10", "2026-09-16", tuesday)).toEqual(windowForPreset("7d", tuesday));
  });
});
