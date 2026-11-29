import { useEffect, useState } from "react";
import { DatabaseZap } from "lucide-react";
import { Button, PageHeader, StatCard } from "@tokamak/ui";
import { EmptyState, ErrorBanner, Panel, formatCompact } from "@tokamak/analytics";

import { useLoaded } from "@/components/people/people-data";
import { CAPTURE_MODE_LABEL, selfCaptureService } from "@/services/capture-service";
import { ORG_FEATURE_DATA_CAPTURE, orgFeatureOn, useOrgFeatures, useOrgFeaturesStore } from "@/stores/org-features-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { anyActive, rangeWindow, selfExportBlocker } from "./capture-model";
import { ExportDialog } from "./capture-export-dialog";
import { ExportsTable } from "./capture-exports-page";
import { Pill } from "./capture-ui";

// Account → Captured data (/account/captured-data): what the active
// organization recorded from the signed-in member's own requests, and the
// member's own exports when its administrators allow them
// (member_self_export). Every member sees it while `data_capture` is on; no
// permission is needed because /v1/me/captures only ever answers about the
// caller. The route keys this page on user:organization, so a switch drops
// every answer for the previous organization.

const POLL_MS = 4000;

export function MyCapturedDataPage() {
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const org = resolveActiveOrganization(organizations, activeOrganizationId);
  const orgId = org?.id;
  const features = useOrgFeatures(orgId);
  const loadFeatures = useOrgFeaturesStore((s) => s.load);
  useEffect(() => {
    if (orgId) void loadFeatures(orgId);
  }, [orgId, loadFeatures]);
  const on = orgFeatureOn(features.features, ORG_FEATURE_DATA_CAPTURE);
  const orgName = org?.name ?? "This organization";

  return (
    <div className="space-y-6">
      <PageHeader
        as="h1"
        title="Captured data"
        description={`What ${orgName} recorded from your own requests, and exports of them.`}
      />
      {features.error ? (
        <ErrorBanner message="Could not check whether data capture is on for this organization." onRetry={features.reload} />
      ) : features.features === undefined ? (
        <p role="status" className="text-sm text-muted-foreground">Checking data capture…</p>
      ) : !on ? (
        <EmptyState title="This organization does not record requests" description="Data capture is off here, so there is nothing of yours to export." />
      ) : orgId ? (
        <SelfBody orgName={orgName} />
      ) : null}
    </div>
  );
}

function SelfBody({ orgName }: { orgName: string }) {
  const summary = useLoaded(() => selfCaptureService.summary(), []);
  const exportsList = useLoaded(() => selfCaptureService.listExports(), []);
  const [dialog, setDialog] = useState(false);
  const active = anyActive(exportsList.data);
  const reloadExports = exportsList.reload;
  const reloadSummary = summary.reload;
  useEffect(() => {
    if (!active) return;
    const t = setInterval(reloadExports, POLL_MS);
    return () => {
      clearInterval(t);
      reloadSummary();
    };
  }, [active, reloadExports, reloadSummary]);

  if (summary.error) return <ErrorBanner message={`Could not load your captured data: ${summary.error}`} onRetry={summary.reload} />;
  if (!summary.data) return <p role="status" className="text-sm text-muted-foreground">Loading your captured data…</p>;
  const s = summary.data;
  const blocker = selfExportBlocker(s);
  const counts = s.counts;
  return (
    <>
      <Panel
        title={
          <span className="flex items-center gap-2">
            <DatabaseZap className="size-4 text-warning" aria-hidden />
            {orgName} records your requests
          </span>
        }
        bodyClassName="space-y-4"
      >
        <div className="flex flex-wrap items-center gap-2 text-sm">
          <Pill tone={s.mode === "full" ? "destructive" : "muted"}>{`Recording · ${CAPTURE_MODE_LABEL[s.mode].toLowerCase()}`}</Pill>
          <span className="text-muted-foreground">
            Kept {s.retention_days} days{s.redact ? " · secrets redacted before storage" : ""}
          </span>
        </div>
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
          <StatCard label="Your sessions · 30 days" value={formatCompact(counts?.sessions ?? 0)} hint="sessions you sent at least one request in" />
          <StatCard label="Your requests · 30 days" value={formatCompact(counts?.records ?? 0)} hint="recorded requests and responses" />
          <StatCard label="With content" value={formatCompact(counts?.content_records ?? 0)} hint="exportable; metadata-only requests are left out" />
        </div>
        <div className="flex flex-wrap items-center gap-3">
          <Button size="sm" disabled={blocker !== null} onClick={() => setDialog(true)}>Export my data…</Button>
          {blocker ? <p data-testid="self-export-blocker" className="text-sm text-muted-foreground">{blocker}</p> : (
            <p className="text-sm text-muted-foreground">Only your own requests. Exports land in {orgName}&apos;s storage, where its administrators can see them.</p>
          )}
        </div>
      </Panel>

      <section className="space-y-3" aria-labelledby="my-exports">
        <h2 id="my-exports" className="text-base font-semibold">My exports</h2>
        {exportsList.error ? <ErrorBanner message={`Could not load your exports: ${exportsList.error}`} onRetry={exportsList.reload} /> : null}
        {!exportsList.data ? (
          exportsList.loading ? <p role="status" className="text-sm text-muted-foreground">Loading your exports…</p> : null
        ) : exportsList.data.length === 0 ? (
          <EmptyState title="No exports yet" description="Your exports appear here with their files once they finish." />
        ) : (
          <ExportsTable rows={exportsList.data} loadFiles={selfCaptureService.getExport} />
        )}
      </section>

      <ExportDialog
        open={dialog}
        onOpenChange={setDialog}
        scope="self"
        defaults={{ ...rangeWindow("30d"), tags: [], userIds: [] }}
        onCreated={() => {
          exportsList.reload();
          summary.reload();
        }}
      />
    </>
  );
}
