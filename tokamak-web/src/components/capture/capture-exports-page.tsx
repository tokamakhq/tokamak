import { useEffect, useState } from "react";
import { Link } from "@tanstack/react-router";
import { Download } from "lucide-react";
import { Button, PageHeader, Table, TableBody, TableCell, TableHead, TableHeader, TableRow, ToggleGroup, ToggleGroupItem } from "@tokamak/ui";
import { EmptyState, ErrorBanner, formatInt } from "@tokamak/analytics";

import { useLoaded } from "@/components/people/people-data";
import { EXPORT_FORMAT_LABEL, captureService, downloadLinkKind, downloadServedFile, type CaptureExport, type CaptureExportDetail, type ExportState } from "@/services/capture-service";
import { CaptureGate } from "./capture-gate";
import { anyActive, filterByScope, formatBytes, rangeWindow, scopeOf, shortDateTime, type ScopeFilter, type Tone } from "./capture-model";
import { ExportDialog } from "./capture-export-dialog";
import { InsightsTabs, Pill, TagChips } from "./capture-ui";

// Insights → Captured data → Exports (/insights/captures/exports): the
// organization's export jobs, newest first. The list polls while any job is
// queued or running; a finished job lists its files as presigned links.
// Administrators see every export, including members' own (scope self), with
// who asked for it. The member page reuses ExportsTable for their own list.

const POLL_MS = 4000;

const STATE_TONE: Record<ExportState, Tone> = { queued: "muted", running: "info", done: "success", failed: "destructive" };

export function CaptureExportsPage() {
  return (
    <div className="min-w-0 space-y-6">
      <CaptureGate>{(access) => <ExportsBody orgId={access.orgId} />}</CaptureGate>
    </div>
  );
}

function ExportsBody({ orgId }: { orgId: number | undefined }) {
  const list = useLoaded(() => captureService.listExports(), [orgId], Boolean(orgId));
  const [dialog, setDialog] = useState(false);
  const [scope, setScope] = useState<ScopeFilter>("all");
  const active = anyActive(list.data);
  const reload = list.reload;
  useEffect(() => {
    if (!active) return;
    const t = setInterval(reload, POLL_MS);
    return () => clearInterval(t);
  }, [active, reload]);

  return (
    <>
      <PageHeader
        as="h1"
        title="Dataset exports"
        description="Training exports of captured sessions, written to your destination. One job runs at a time per organization."
        actions={<Button size="sm" onClick={() => setDialog(true)}>Export dataset…</Button>}
      />
      <InsightsTabs active="exports" captureOn />
      <ToggleGroup type="single" variant="segmented" size="sm" value={scope} onValueChange={(v) => v && setScope(v as ScopeFilter)} aria-label="Requested by">
        <ToggleGroupItem value="all">All</ToggleGroupItem>
        <ToggleGroupItem value="org">Organization</ToggleGroupItem>
        <ToggleGroupItem value="self">Members&apos; own</ToggleGroupItem>
      </ToggleGroup>
      {list.error ? <ErrorBanner message={`Could not load exports: ${list.error}`} onRetry={list.reload} /> : null}
      {!list.data ? (
        list.loading ? <p role="status" className="text-sm text-muted-foreground">Loading exports…</p> : null
      ) : list.data.length === 0 ? (
        <EmptyState title="No exports yet" description="Start one from Captured data or a session; it lands here with its files once it finishes." />
      ) : filterByScope(list.data, scope).length === 0 ? (
        <EmptyState title="No exports match" description="No export of this kind yet. Choose All to see every export." />
      ) : (
        <ExportsTable rows={filterByScope(list.data, scope)} showRequester loadFiles={captureService.getExport} />
      )}
      <p className="text-xs text-muted-foreground">
        Browse what goes in first on <Link to="/insights/captures/sessions" className="text-primary hover:underline">Captured sessions</Link>; label sessions there to filter exports by outcome.
      </p>
      <ExportDialog open={dialog} onOpenChange={setDialog} defaults={{ ...rangeWindow("30d"), tags: [], userIds: [] }} />
    </>
  );
}

/**
 * The export jobs table. showRequester adds the administrator's Scope and
 * Requested-by columns; loadFiles reads one export's presigned links from the
 * caller's own surface.
 */
export function ExportsTable({ rows, showRequester = false, loadFiles }: { rows: CaptureExport[]; showRequester?: boolean; loadFiles: (id: string) => Promise<CaptureExportDetail> }) {
  const [open, setOpen] = useState<string | null>(null);
  return (
    <div className="overflow-hidden rounded-xl border border-border bg-card">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>Export</TableHead>
            {showRequester ? <TableHead>Scope</TableHead> : null}
            {showRequester ? <TableHead>Requested by</TableHead> : null}
            <TableHead>Format</TableHead>
            <TableHead>State</TableHead>
            <TableHead>Range · tags</TableHead>
            <TableHead className="text-right">Sessions</TableHead>
            <TableHead className="text-right">Steps</TableHead>
            <TableHead className="text-right">Size</TableHead>
            <TableHead>Finished</TableHead>
            <TableHead />
          </TableRow>
        </TableHeader>
        <TableBody>
          {rows.map((e) => (
            <ExportRow key={e.id} exp={e} showRequester={showRequester} loadFiles={loadFiles} expanded={open === e.id} onToggle={() => setOpen((v) => (v === e.id ? null : e.id))} />
          ))}
        </TableBody>
      </Table>
    </div>
  );
}

function ExportRow({ exp, showRequester, loadFiles, expanded, onToggle }: { exp: CaptureExport; showRequester: boolean; loadFiles: (id: string) => Promise<CaptureExportDetail>; expanded: boolean; onToggle: () => void }) {
  return (
    <>
      <TableRow>
        <TableCell className="font-mono text-xs">
          {exp.id}
          <span className="block font-sans text-muted-foreground">{shortDateTime(exp.created_at)}</span>
        </TableCell>
        {showRequester ? (
          <TableCell><Pill tone={scopeOf(exp) === "self" ? "info" : "muted"}>{scopeOf(exp) === "self" ? "Member's own" : "Organization"}</Pill></TableCell>
        ) : null}
        {showRequester ? <TableCell className="max-w-48 truncate text-xs" title={exp.created_by_email || undefined}>{exp.created_by_email || "—"}</TableCell> : null}
        <TableCell className="text-sm">{EXPORT_FORMAT_LABEL[exp.format] ?? exp.format}</TableCell>
        <TableCell>
          <Pill tone={STATE_TONE[exp.state] ?? "muted"}>{exp.state}</Pill>
          {exp.error ? <span className="mt-1 block max-w-36 truncate text-xs text-destructive" title={exp.error}>{exp.error}</span> : null}
        </TableCell>
        <TableCell className="text-xs">
          {exp.request ? `${shortDateTime(exp.request.from)} → ${shortDateTime(exp.request.to)}` : "—"}
          {exp.request?.tags?.length ? <TagChips tags={exp.request.tags} max={3} className="mt-1" /> : null}
        </TableCell>
        <TableCell className="text-right tabular-nums">{formatInt(exp.sessions)}</TableCell>
        <TableCell className="text-right tabular-nums">
          {formatInt(exp.steps)}
          {exp.skipped ? (
            <span className="block text-xs text-destructive" title="Records the export selected but could not read back from the bucket; they are not in the dataset.">
              {formatInt(exp.skipped)} skipped
            </span>
          ) : null}
        </TableCell>
        <TableCell className="text-right tabular-nums">{exp.bytes ? formatBytes(exp.bytes) : "—"}</TableCell>
        <TableCell className="text-xs">{shortDateTime(exp.finished_at)}</TableCell>
        <TableCell className="text-right">
          {exp.state === "done" ? <Button variant="outline" size="xs" onClick={onToggle} aria-expanded={expanded}>{expanded ? "Hide files" : "Files"}</Button> : null}
        </TableCell>
      </TableRow>
      {expanded ? (
        <TableRow>
          <TableCell colSpan={showRequester ? 11 : 9} className="bg-muted/30">
            <ExportFiles id={exp.id} prefix={exp.object_prefix} load={loadFiles} />
          </TableCell>
        </TableRow>
      ) : null}
    </>
  );
}

function ExportFiles({ id, prefix, load }: { id: string; prefix: string; load: (id: string) => Promise<CaptureExportDetail> }) {
  const detail = useLoaded(() => load(id), [id]);
  if (detail.error) return <ErrorBanner message={`Could not list the files: ${detail.error}`} onRetry={detail.reload} />;
  if (!detail.data) return <p role="status" className="text-sm text-muted-foreground">Listing files…</p>;
  const files = detail.data.files;
  return (
    <div className="space-y-1.5">
      <p className="font-mono text-xs text-muted-foreground">{prefix}</p>
      {files.length === 0 ? <p className="text-sm text-muted-foreground">No files were written.</p> : null}
      <ul className="space-y-1">
        {files.map((f) => (
          <li key={f.name} className="flex items-center justify-between gap-3 text-sm">
            <span className="min-w-0 truncate font-mono text-xs">{f.name}</span>
            <span className="flex shrink-0 items-center gap-3">
              <span className="text-xs text-muted-foreground tabular-nums">{formatBytes(f.bytes)}</span>
              <ExportFileDownload url={f.url} name={f.name} />
            </span>
          </li>
        ))}
      </ul>
      {files.some((f) => downloadLinkKind(f.url) === "presigned") ? (
        <p className="text-xs text-muted-foreground">Links are presigned and expire; reopen the list for fresh ones.</p>
      ) : null}
    </div>
  );
}

/**
 * One export file's download control: a served route is fetched with the
 * token, an absolute presigned URL is a plain link, anything else gets no link.
 */
export function ExportFileDownload({ url, name }: { url: string | undefined | null; name: string }) {
  const kind = downloadLinkKind(url);
  if (kind === "served" && url) return <ServedDownload url={url} name={name} />;
  if (kind === "presigned" && url) {
    return (
      <Button asChild variant="outline" size="xs">
        <a href={url} target="_blank" rel="noreferrer noopener" download><Download className="size-3" aria-hidden />Download</a>
      </Button>
    );
  }
  return <span className="text-xs text-muted-foreground" data-testid="download-unavailable">Download unavailable</span>;
}

/**
 * A file the API serves itself (local capture storage): a plain link would
 * not carry the session token, so the click fetches it and saves the blob.
 */
function ServedDownload({ url, name }: { url: string; name: string }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const onClick = async () => {
    setBusy(true);
    setError(null);
    try {
      await downloadServedFile(url, name);
    } catch (e) {
      setError(e instanceof Error ? e.message : "Download failed");
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      {error ? <span role="alert" className="text-xs text-destructive">{error}</span> : null}
      <Button variant="outline" size="xs" onClick={() => void onClick()} disabled={busy}>
        <Download className="size-3" aria-hidden />
        {busy ? "Downloading…" : "Download"}
      </Button>
    </>
  );
}
