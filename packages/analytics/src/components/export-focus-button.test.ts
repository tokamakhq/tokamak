import { describe, expect, it } from "vitest";

import { focusFilename } from "./export-focus-button";

describe("focusFilename", () => {
  it("names the file by the window's days", () => {
    expect(
      focusFilename({ window: { start: "2026-09-01T00:00:00Z", end: "2026-09-30T23:59:59Z" }, filters: {} }, "csv"),
    ).toBe("tokamak-focus-2026-09-01_2026-09-30.csv");
  });
});
