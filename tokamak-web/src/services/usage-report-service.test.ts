import { beforeEach, describe, expect, it, vi } from "vitest";

const { fetchRaw } = vi.hoisted(() => ({ fetchRaw: vi.fn() }));
vi.mock("@/lib/api-client", async () => {
  const actual = await vi.importActual<typeof import("@/lib/api-client")>("@/lib/api-client");
  return { ...actual, fetchWithAuth: (...args: unknown[]) => fetchRaw(...args) };
});

import {
  ReportScopeMismatchError,
  completeReportFor,
  assertReportScope,
  downloadName,
  reportMonths,
  usageReportService,
  type UsageReport,
} from "./usage-report-service";

function respond(body: unknown, init: { status?: number; org?: string; headers?: Record<string, string> } = {}): Response {
  const headers = new Headers(init.headers);
  if (init.org !== undefined) headers.set("X-Tokamak-Organization-Id", init.org);
  const payload = body instanceof Blob ? body : JSON.stringify(body);
  return new Response(payload, { status: init.status ?? 200, headers });
}

const call = (i = -1) => {
  const c = fetchRaw.mock.calls.at(i)!;
  const url = new URL(c[0] as string, "http://localhost");
  const init = (c[1] ?? {}) as { method?: string; body?: string };
  return { path: url.pathname, method: init.method ?? "GET", body: init.body ? JSON.parse(init.body) : undefined };
};

const report = (over: Partial<UsageReport> = {}): UsageReport => ({
  id: "6f1c2a7e-0d4b-4e8a-9b2c-3f5d6e7a8b9c", month: "2026-09", label: "September 2026", state: "done",
  partial: false, trigger: "manual", created_at: "2026-10-01T09:00:00Z", ...over,
});

beforeEach(() => fetchRaw.mockReset());

describe("assertReportScope", () => {
  it("accepts the expected organization and a response without the header", () => {
    expect(() => assertReportScope(respond({}, { org: "7" }), 7)).not.toThrow();
    expect(() => assertReportScope(respond({}), 7)).not.toThrow();
  });
  it("refuses another organization or an unreadable value", () => {
    expect(() => assertReportScope(respond({}, { org: "8" }), 7)).toThrow(ReportScopeMismatchError);
    expect(() => assertReportScope(respond({}, { org: "7x" }), 7)).toThrow(ReportScopeMismatchError);
  });
});

describe("usage report service", () => {
  it("lists reports and settings on the org-admin surface", async () => {
    fetchRaw.mockResolvedValue(respond({ feature_enabled: true, email_configured: false, settings: { monthly_auto: true, email_admins: false }, reports: null }, { org: "7" }));
    const ov = await usageReportService.overview(7);
    expect(call().path).toBe("/v1/admin/active-org/usage-reports");
    expect(ov.reports).toEqual([]);
    expect(ov.feature_enabled).toBe(true);
  });
  it("refuses a listing asserted for another organization", async () => {
    fetchRaw.mockResolvedValue(respond({ feature_enabled: true, reports: [] }, { org: "9" }));
    await expect(usageReportService.overview(7)).rejects.toBeInstanceOf(ReportScopeMismatchError);
  });
  it("queues a month and carries the server's refusal", async () => {
    fetchRaw.mockResolvedValue(respond(report({ state: "queued" }), { status: 202, org: "7" }));
    await usageReportService.create(7, "2026-09", true);
    expect(call()).toMatchObject({ path: "/v1/admin/active-org/usage-reports", method: "POST", body: { month: "2026-09", regenerate: true } });
    fetchRaw.mockResolvedValue(respond({ error: "a report for this month already exists", code: "report_exists" }, { status: 409, org: "7" }));
    await expect(usageReportService.create(7, "2026-09")).rejects.toMatchObject({ status: 409, code: "report_exists", message: "a report for this month already exists" });
  });
  it("downloads a report with the server's file name", async () => {
    fetchRaw.mockResolvedValue(respond(new Blob(["PK"]), { org: "7", headers: { "Content-Disposition": 'attachment; filename="tokamak-usage-acme-2026-09.zip"' } }));
    const out = await usageReportService.download(7, report(), "zip");
    expect(call().path).toBe("/v1/admin/active-org/usage-reports/6f1c2a7e-0d4b-4e8a-9b2c-3f5d6e7a8b9c/report.zip");
    expect(out.filename).toBe("tokamak-usage-acme-2026-09.zip");
    expect(await out.blob.text()).toBe("PK");
  });
  it("saves a partial settings change", async () => {
    fetchRaw.mockResolvedValue(respond({ monthly_auto: true, email_admins: true }, { org: "7" }));
    await usageReportService.saveSettings(7, { email_admins: true });
    expect(call()).toMatchObject({ path: "/v1/admin/active-org/usage-report-settings", method: "PUT", body: { email_admins: true } });
  });
});

describe("helpers", () => {
  it("names the download from Content-Disposition or falls back", () => {
    expect(downloadName('attachment; filename="a.html"', "b.html")).toBe("a.html");
    expect(downloadName(null, "b.html")).toBe("b.html");
  });
  it("offers this month so far and twelve closed months, newest first", () => {
    const months = reportMonths(new Date(Date.UTC(2026, 0, 15)));
    expect(months).toHaveLength(13);
    expect(months[0]).toEqual({ value: "2026-01", label: "January 2026 (so far)", partial: true });
    expect(months[1]).toEqual({ value: "2025-12", label: "December 2025", partial: false });
    expect(months[12].value).toBe("2025-01");
  });
  it("finds the complete report a regenerate would replace", () => {
    const reports = [report({ id: "a", partial: true }), report({ id: "b", state: "failed" }), report({ id: "c" })];
    expect(completeReportFor(reports, "2026-09")?.id).toBe("c");
    expect(completeReportFor(reports, "2026-08")).toBeUndefined();
  });
});
