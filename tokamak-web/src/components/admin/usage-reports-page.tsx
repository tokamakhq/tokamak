import { useEffect, useMemo, useState } from "react";
import { Download, ExternalLink } from "lucide-react";
import {
  Button,
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Switch,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  toast,
} from "@tokamak/ui";
import { EmptyState, ErrorBanner, Panel } from "@tokamak/analytics";

import { errorMessage } from "@/components/capture/capture-access";
import { shortDateTime, type Tone } from "@/components/capture/capture-model";
import { Pill } from "@/components/capture/capture-ui";
import { useLoaded } from "@/components/people/people-data";
import { OrganizationSettingsTabs } from "@/components/workspace/organization-settings-tabs";
import {
  completeReportFor,
  reportMonths,
  usageReportService,
  type UsageReport,
  type UsageReportFormat,
  type UsageReportSettings,
  type UsageReportState,
  type UsageReportsOverview,
} from "@/services/usage-report-service";
import { useReportsAccess } from "./usage-reports-access";

// Organization settings → Reports (/admin/organization/reports), for the
// organization's owners and administrators (org.admin). An admin picks a
// month and generates its usage report; the list keeps every report, polls
// while one is being generated, and downloads each as an HTML document (which
// prints to PDF from the browser) or a zip of CSV files. The platform operator
// switches the `usage_reports` feature on in the console. Contract:
// GET/POST /v1/admin/active-org/usage-reports, …/:reportId/report.{html,zip},
// GET/PUT /v1/admin/active-org/usage-report-settings.

const POLL_MS = 4000;

const STATE_TONE: Record<UsageReportState, Tone> = { queued: "muted", running: "info", done: "success", failed: "destructive" };
const STATE_LABEL: Record<UsageReportState, string> = { queued: "Queued", running: "Generating", done: "Ready", failed: "Failed" };

export function UsageReportsPage() {
  const access = useReportsAccess();
  const orgId = access.orgId;
  const overview = useLoaded(() => usageReportService.overview(orgId as number), [orgId], Boolean(orgId) && access.isAdmin);
  // A settings write answers the new settings; patched in place, keyed by the
  // load it patched so a reload (or an organization switch) supersedes it.
  const [patch, setPatch] = useState<{ base: UsageReportsOverview; settings: UsageReportSettings } | null>(null);
  const ov = overview.data ? { ...overview.data, settings: patch && patch.base === overview.data ? patch.settings : overview.data.settings } : null;

  const active = (ov?.reports ?? []).some((r) => r.state === "queued" || r.state === "running");
  const reload = overview.reload;
  useEffect(() => {
    if (!active) return;
    const t = setInterval(reload, POLL_MS);
    return () => clearInterval(t);
  }, [active, reload]);

  return (
    <div className="space-y-6">
      <PageHeader
        as="h1"
        title="Monthly reports"
        description={`A month of ${access.orgName ?? "this organization"}'s usage in one document: cost, teams, models, members, reliability and coding sessions. Download it as a printable page or as CSV files.`}
      />
      <OrganizationSettingsTabs active="reports" />
      {access.rbacError ? <ErrorBanner message="Could not load your permissions." onRetry={access.retryRbac} /> : null}
      {!access.ready ? (
        <p role="status" className="text-sm text-muted-foreground">Checking access…</p>
      ) : !access.isAdmin ? (
        <EmptyState title="Reports are for administrators" description="This organization's owners and administrators generate and download its monthly usage reports." />
      ) : overview.error ? (
        <ErrorBanner message={`Could not load reports: ${overview.error}`} onRetry={overview.reload} />
      ) : !ov || !orgId ? (
        <p role="status" className="text-sm text-muted-foreground">Loading reports…</p>
      ) : !ov.feature_enabled ? (
        <EmptyState
          title="Enabled by the platform operator"
          description="Monthly usage reports are off for this organization. A platform administrator can switch them on in the console; nothing is generated meanwhile."
        />
      ) : (
        <>
          <GeneratePanel orgId={orgId} reports={ov.reports} onQueued={overview.reload} />
          <ReportsTable orgId={orgId} reports={ov.reports} />
          <SettingsPanel
            orgId={orgId}
            settings={ov.settings}
            emailConfigured={ov.email_configured}
            onSaved={(settings) => overview.data && setPatch({ base: overview.data, settings })}
          />
        </>
      )}
    </div>
  );
}

function GeneratePanel({ orgId, reports, onQueued }: { orgId: number; reports: UsageReport[]; onQueued: () => void }) {
  const months = useMemo(() => reportMonths(new Date()), []);
  const [month, setMonth] = useState(months[1]?.value ?? months[0].value);
  const [busy, setBusy] = useState(false);
  const chosen = months.find((m) => m.value === month);
  const existing = chosen && !chosen.partial ? completeReportFor(reports, month) : undefined;
  const pending = existing && (existing.state === "queued" || existing.state === "running");

  const generate = async () => {
    setBusy(true);
    try {
      const r = await usageReportService.create(orgId, month, Boolean(existing));
      toast.success(`${r.label} report queued`, { description: r.partial ? "Month to date: figures will change until the month ends." : "It is ready in a few seconds." });
      onQueued();
    } catch (e) {
      toast.error(errorMessage(e, "Could not queue the report."));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Panel
      title="Generate a report"
      description="Months are calendar months in UTC. The current month is generated as month to date."
    >
      <div className="flex flex-wrap items-center gap-3">
        <Select value={month} onValueChange={setMonth}>
          <SelectTrigger className="w-56" aria-label="Report month"><SelectValue /></SelectTrigger>
          <SelectContent>
            {months.map((m) => <SelectItem key={m.value} value={m.value}>{m.label}</SelectItem>)}
          </SelectContent>
        </Select>
        <Button onClick={() => void generate()} disabled={busy || Boolean(pending)}>
          {busy ? "Queuing…" : existing ? "Regenerate" : "Generate report"}
        </Button>
        {existing && !pending ? (
          <span className="text-xs text-muted-foreground">A report for this month exists. Regenerating adds a new one with current figures; the earlier one stays in the list.</span>
        ) : null}
        {pending ? <span className="text-xs text-muted-foreground">This month's report is being generated.</span> : null}
      </div>
    </Panel>
  );
}

function kindLabel(r: UsageReport): string {
  if (r.partial) return "Month to date";
  return r.trigger === "schedule" ? "Full month · scheduled" : "Full month";
}

function ReportsTable({ orgId, reports }: { orgId: number; reports: UsageReport[] }) {
  if (reports.length === 0) {
    return <EmptyState title="No reports yet" description="Generate one above. Last month's report is also generated on the 1st when monthly generation is on." />;
  }
  return (
    <div className="overflow-hidden rounded-xl border border-border bg-card">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>Month</TableHead>
            <TableHead>Kind</TableHead>
            <TableHead>Status</TableHead>
            <TableHead>Generated</TableHead>
            <TableHead className="text-right">Download</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {reports.map((r) => (
            <TableRow key={r.id}>
              <TableCell className="font-medium">{r.label}</TableCell>
              <TableCell className="text-sm text-muted-foreground">{kindLabel(r)}</TableCell>
              <TableCell>
                <Pill tone={STATE_TONE[r.state] ?? "muted"}>{STATE_LABEL[r.state] ?? r.state}</Pill>
                {r.error ? <span className="mt-1 block max-w-72 truncate text-xs text-destructive" title={r.error}>{r.error}</span> : null}
              </TableCell>
              <TableCell className="text-xs">{shortDateTime(r.finished_at ?? r.created_at)}</TableCell>
              <TableCell className="text-right">
                {r.state === "done" ? <ReportActions orgId={orgId} report={r} /> : null}
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  );
}

function saveBlob(blob: Blob, filename: string) {
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

function ReportActions({ orgId, report }: { orgId: number; report: UsageReport }) {
  const [busy, setBusy] = useState<UsageReportFormat | "open" | null>(null);
  const run = async (kind: UsageReportFormat | "open") => {
    // Open the tab inside the click so a popup blocker allows it; it is
    // pointed at the document once the download arrives.
    const tab = kind === "open" ? window.open("", "_blank") : null;
    setBusy(kind);
    try {
      const { blob, filename } = await usageReportService.download(orgId, report, kind === "zip" ? "zip" : "html");
      if (kind === "open" && tab) {
        const url = URL.createObjectURL(new Blob([blob], { type: "text/html" }));
        tab.location.href = url;
        setTimeout(() => URL.revokeObjectURL(url), 60_000);
      } else {
        saveBlob(blob, filename);
      }
    } catch (e) {
      tab?.close();
      toast.error(errorMessage(e, "Could not download the report."));
    } finally {
      setBusy(null);
    }
  };
  return (
    <span className="inline-flex flex-wrap justify-end gap-1.5">
      <Button variant="outline" size="xs" onClick={() => void run("open")} disabled={busy !== null} title="Open the report in a new tab; print it from there to save a PDF">
        <ExternalLink className="size-3" aria-hidden />Open
      </Button>
      <Button variant="outline" size="xs" onClick={() => void run("html")} disabled={busy !== null}>
        <Download className="size-3" aria-hidden />HTML
      </Button>
      <Button variant="outline" size="xs" onClick={() => void run("zip")} disabled={busy !== null}>
        <Download className="size-3" aria-hidden />CSV
      </Button>
    </span>
  );
}

function SettingsPanel({ orgId, settings, emailConfigured, onSaved }: {
  orgId: number;
  settings: UsageReportSettings;
  emailConfigured: boolean;
  onSaved: (s: UsageReportSettings) => void;
}) {
  const [saving, setSaving] = useState(false);
  const save = async (patch: Partial<Pick<UsageReportSettings, "monthly_auto" | "email_admins">>) => {
    setSaving(true);
    try {
      onSaved(await usageReportService.saveSettings(orgId, patch));
    } catch (e) {
      toast.error(errorMessage(e, "Could not save the setting."));
    } finally {
      setSaving(false);
    }
  };
  return (
    <Panel title="Every month" bodyClassName="space-y-4">
      <SettingRow
        title="Generate last month's report on the 1st"
        body="The report for the month that just ended is generated automatically early on the 1st (UTC), once its figures have settled."
        checked={settings.monthly_auto}
        disabled={saving}
        onChange={(v) => void save({ monthly_auto: v })}
      />
      <SettingRow
        title="Email owners and admins when it is ready"
        body={emailConfigured
          ? "A short email with a link to this page. The figures stay here, behind sign-in."
          : "Email is not configured on this deployment, so nothing is sent; the report is still generated."}
        checked={settings.email_admins}
        disabled={saving || !settings.monthly_auto}
        onChange={(v) => void save({ email_admins: v })}
      />
    </Panel>
  );
}

function SettingRow({ title, body, checked, disabled, onChange }: { title: string; body: string; checked: boolean; disabled: boolean; onChange: (v: boolean) => void }) {
  return (
    <div className="flex items-start justify-between gap-6">
      <div className="min-w-0">
        <p className="text-sm font-medium">{title}</p>
        <p className="text-xs text-muted-foreground">{body}</p>
      </div>
      <Switch checked={checked} disabled={disabled} onCheckedChange={onChange} aria-label={title} />
    </div>
  );
}
