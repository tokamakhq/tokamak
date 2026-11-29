import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";

import type { CaptureExport, SelfCaptureSummary } from "@/services/capture-service";
import { ExportsTable } from "./capture-exports-page";
import { filterByScope, scopeOf, selfExportBlocker } from "./capture-model";

// Members' own exports: the reasons "Export my data" is unavailable, and the
// administrator's list telling an organization export from a member's own.

const summary = (over: Partial<SelfCaptureSummary> = {}): SelfCaptureSummary => ({
  enabled: true,
  mode: "full",
  member_export: true,
  can_export: true,
  retention_days: 90,
  redact: true,
  from: "2026-09-12T00:00:00Z",
  to: "2026-10-12T00:00:00Z",
  counts: { sessions: 3, records: 12, content_records: 12, active_exports: 0 },
  ...over,
});

const exp = (over: Partial<CaptureExport>): CaptureExport => ({
  id: "cex_1",
  format: "atif",
  state: "done",
  sessions: 1,
  steps: 4,
  skipped: 0,
  bytes: 2048,
  error: null,
  request: { from: "2026-09-12T00:00:00Z", to: "2026-10-12T00:00:00Z", tags: [], user_ids: [], format: "atif", filters: { resolved_only: false, max_turns: 0, max_tokens: 0, drop_limit_exits: false, one_per_task: false, strip_ephemeral_system: false }, media: "ref", annotations: false },
  object_prefix: "exports/cex_1/",
  created_at: "2026-10-12T10:00:00Z",
  started_at: null,
  finished_at: "2026-10-12T10:01:00Z",
  ...over,
});

describe("selfExportBlocker", () => {
  it("allows a full-mode organization that switched member exports on", () => {
    expect(selfExportBlocker(summary())).toBeNull();
  });

  it("names each reason the button is disabled", () => {
    expect(selfExportBlocker(null)).toMatch(/Checking/);
    expect(selfExportBlocker(summary({ enabled: false }))).toMatch(/not recording/);
    expect(selfExportBlocker(summary({ mode: "off" }))).toMatch(/not recording/);
    expect(selfExportBlocker(summary({ member_export: false }))).toMatch(/administrators have not turned on member exports/);
    expect(selfExportBlocker(summary({ mode: "metadata_only" }))).toMatch(/metadata only/);
    expect(selfExportBlocker(summary({ counts: { sessions: 1, records: 1, content_records: 1, active_exports: 1 } }))).toMatch(/still running/);
  });
});

describe("administrator's exports list", () => {
  const rows = [
    exp({ id: "cex_org", scope: "org", created_by_email: "owner@acme.test" }),
    exp({ id: "cex_self", scope: "self", created_by_email: "mai@acme.test" }),
    exp({ id: "cex_old" }),
  ];

  it("reads a missing scope as an organization export and filters by scope", () => {
    expect(scopeOf(rows[2])).toBe("org");
    expect(filterByScope(rows, "all").map((e) => e.id)).toEqual(["cex_org", "cex_self", "cex_old"]);
    expect(filterByScope(rows, "org").map((e) => e.id)).toEqual(["cex_org", "cex_old"]);
    expect(filterByScope(rows, "self").map((e) => e.id)).toEqual(["cex_self"]);
  });

  it("shows scope and requester to administrators only", () => {
    const load = async () => ({ ...rows[0], files: [] });
    const admin = renderToStaticMarkup(<ExportsTable rows={rows} showRequester loadFiles={load} />);
    expect(admin).toContain("Requested by");
    expect(admin).toContain("Member&#x27;s own");
    expect(admin).toContain("mai@acme.test");
    const member = renderToStaticMarkup(<ExportsTable rows={[rows[1]]} loadFiles={load} />);
    expect(member).not.toContain("Requested by");
    expect(member).not.toContain("mai@acme.test");
  });
});
