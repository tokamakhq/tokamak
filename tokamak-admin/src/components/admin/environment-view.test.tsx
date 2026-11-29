import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import { EnvironmentPod, environmentChecklist } from "./environment-view";
import type { ObservedReport } from "@/services/environment-service";

const observed: ObservedReport = {
  stale: false, observed_at: "2026-10-12T00:00:00Z",
  report: {
    service: "auth", environment: "prod", profile: "prod", image_version: "test",
    pod: "auth-1", started_at: "2026-10-12T00:00:00Z", catalog_version: "1", digest: "1",
    rows: [{ name: "TOKAMAK_AUTH_ENCRYPTION_SECRET", sensitive: true, source: "deployment",
      state: "optional-unset", value: "should-never-render", item: "tokamak-runtime-auth" }],
  },
};

describe("environment visibility", () => {
  it("never renders sensitive values, even when the payload includes one", () => {
    const html = renderToStaticMarkup(<EnvironmentPod observed={observed} search="" showAll />);
    expect(html).not.toContain("should-never-render");
    expect(html).toContain("Secret value hidden");
  });
  it("distinguishes stale observations and excludes them from checklists", () => {
    const stale = { ...observed, stale: true };
    expect(renderToStaticMarkup(<EnvironmentPod observed={stale} search="" showAll />)).toContain("Stale");
    expect(environmentChecklist([stale])).toBe("");
    const checklist = environmentChecklist([observed, observed]);
    expect(checklist.split("\n")).toHaveLength(1);
    expect(checklist).toContain("optional; check feature requirements");
    expect(checklist).not.toContain("should-never-render");
  });
});
