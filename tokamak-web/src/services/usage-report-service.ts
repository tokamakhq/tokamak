import { ApiError, fetchWithAuth } from "@/lib/api-client";

// Monthly usage reports for the active organization (Organization › Settings ›
// Reports). Every route sits on the org-admin surface (`/v1/admin/active-org/
// usage-reports*`, `…/usage-report-settings`; org.admin, management key class).
// Each call names the organization the caller expects. Where the gateway
// asserts the organization it answered for (X-Tokamak-Organization-Id), a
// response for any other organization is refused rather than shown under the
// wrong account; the page also discards a response that lands after an
// organization switch. Contract: tokamak-services/docs/reference/usage-reports.md.

declare const TOKAMAK_API_BASE_URL: string;

const ADMIN = `${TOKAMAK_API_BASE_URL}v1/admin/active-org`;
const REPORTS = `${ADMIN}/usage-reports`;
const SETTINGS = `${ADMIN}/usage-report-settings`;
const ACTING_ORGANIZATION_HEADER = "X-Tokamak-Organization-Id";

export type UsageReportState = "queued" | "running" | "done" | "failed";

export interface UsageReport {
  id: string;
  /** YYYY-MM */
  month: string;
  /** "September 2026" */
  label: string;
  state: UsageReportState;
  /** Generated before the month had settled: month to date. */
  partial: boolean;
  trigger: "manual" | "schedule";
  error?: string;
  created_by?: number;
  created_at: string;
  finished_at?: string;
  notified_at?: string;
}

export interface UsageReportSettings {
  monthly_auto: boolean;
  email_admins: boolean;
  updated_at?: string;
}

export interface UsageReportsOverview {
  feature_enabled: boolean;
  email_configured: boolean;
  settings: UsageReportSettings;
  reports: UsageReport[];
}

export type UsageReportFormat = "html" | "zip";

/** The response was asserted for another organization than the one asked about. */
export class ReportScopeMismatchError extends Error {
  constructor(expected: number, asserted: string) {
    super(`The server answered for organization ${asserted}, not ${expected}. Reload the page.`);
    this.name = "ReportScopeMismatchError";
  }
}

/**
 * Refuses a response asserted for another organization. A missing header is
 * tolerated (an older core); a present one must name the expected id.
 */
export function assertReportScope(res: Pick<Response, "headers">, expectedOrgId: number): void {
  const raw = res.headers?.get?.(ACTING_ORGANIZATION_HEADER);
  if (typeof raw !== "string") return;
  const trimmed = raw.trim();
  if (!/^\d+$/.test(trimmed) || Number(trimmed) !== expectedOrgId) {
    throw new ReportScopeMismatchError(expectedOrgId, trimmed);
  }
}

async function failure(res: Response): Promise<ApiError> {
  let message = `Request failed (${res.status})`;
  let code = "";
  try {
    const body = (await res.json()) as { error?: string; message?: string; code?: string };
    message = body.error || body.message || message;
    code = body.code ?? "";
  } catch {
    // keep the status message
  }
  return new ApiError(res.status, message, code);
}

async function call<T>(orgId: number, url: string, init?: { method: string; body?: unknown }): Promise<T> {
  const res = await fetchWithAuth(url, init ? { method: init.method, ...(init.body !== undefined ? { body: JSON.stringify(init.body) } : {}) } : {});
  assertReportScope(res, orgId);
  if (!res.ok) throw await failure(res);
  return (await res.json()) as T;
}

/** "tokamak-usage-acme-2026-09.zip" from Content-Disposition, else a fallback. */
export function downloadName(disposition: string | null, fallback: string): string {
  const m = disposition ? /filename="?([^";]+)"?/i.exec(disposition) : null;
  return m?.[1] ?? fallback;
}

export const usageReportService = {
  overview: async (orgId: number): Promise<UsageReportsOverview> => {
    const out = await call<UsageReportsOverview>(orgId, REPORTS);
    return { ...out, reports: out.reports ?? [] };
  },
  create: (orgId: number, month: string, regenerate = false) =>
    call<UsageReport>(orgId, REPORTS, { method: "POST", body: { month, regenerate } }),
  saveSettings: (orgId: number, patch: Partial<Pick<UsageReportSettings, "monthly_auto" | "email_admins">>) =>
    call<UsageReportSettings>(orgId, SETTINGS, { method: "PUT", body: patch }),
  /** The report as a file: the HTML document (prints to PDF) or the CSV bundle. */
  download: async (orgId: number, report: UsageReport, format: UsageReportFormat): Promise<{ blob: Blob; filename: string }> => {
    const res = await fetchWithAuth(`${REPORTS}/${encodeURIComponent(report.id)}/report.${format}`);
    assertReportScope(res, orgId);
    if (!res.ok) throw await failure(res);
    const blob = await res.blob();
    return { blob, filename: downloadName(res.headers.get("Content-Disposition"), `tokamak-usage-${report.month}.${format}`) };
  },
};

/** Closed months the picker offers, newest first, plus the current month so far. */
export function reportMonths(now: Date, count = 12): { value: string; label: string; partial: boolean }[] {
  const out: { value: string; label: string; partial: boolean }[] = [];
  for (let i = 0; i <= count; i++) {
    const d = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth() - i, 1));
    const value = `${d.getUTCFullYear()}-${String(d.getUTCMonth() + 1).padStart(2, "0")}`;
    const name = d.toLocaleString("en-US", { month: "long", year: "numeric", timeZone: "UTC" });
    out.push({ value, label: i === 0 ? `${name} (so far)` : name, partial: i === 0 });
  }
  return out;
}

/** The newest live full-month report for the month (queued, running or done), if any. */
export function completeReportFor(reports: UsageReport[], month: string): UsageReport | undefined {
  return reports.find((r) => r.month === month && !r.partial && r.state !== "failed");
}
