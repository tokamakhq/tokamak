import { describe, expect, it } from "vitest";

import { kindLabel } from "./value-panel";

describe("kindLabel", () => {
  it("labels the documented kinds and humanises the rest", () => {
    expect(kindLabel("pr_merged")).toBe("PR merged");
    expect(kindLabel("ticket_closed")).toBe("Ticket closed");
    expect(kindLabel("design_doc_shipped")).toBe("design doc shipped");
  });
});
