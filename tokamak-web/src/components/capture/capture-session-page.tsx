import { useState } from "react";
import { Link } from "@tanstack/react-router";
import { ArrowLeft } from "lucide-react";
import { Button, StatCard } from "@tokamak/ui";
import { ErrorBanner, Panel, formatCompact, formatCurrency, formatInt } from "@tokamak/analytics";

import { cn } from "@/lib/utils";
import { useLoaded } from "@/components/people/people-data";
import { captureService, type CaptureRow, type SessionDetail, type SessionRow } from "@/services/capture-service";
import { CaptureGate } from "./capture-gate";
import { clockTime, formatMs, personLabel, shortDateTime, stopLabel, statusTone } from "./capture-model";
import { CaptureRecordDrawer } from "./capture-record-drawer";
import { ExportDialog } from "./capture-export-dialog";
import { LabelsForm } from "./capture-labels-form";
import { Pill, TagChips } from "./capture-ui";

// One captured session (/insights/captures/sessions/<session key>): who ran
// it, what it cost, the client's own telemetry (tool decisions, delivered
// lines and commits), a trajectory of its requests in time order — each opens
// in the record drawer (?record=<execution id>) — and the labels form.

export function SessionOutcome({ session }: { session: Pick<SessionRow, "resolved" | "reward"> }) {
  return (
    <span className="flex flex-wrap gap-1">
      {session.resolved === true ? <Pill tone="success">resolved</Pill> : session.resolved === false ? <Pill tone="destructive">unresolved</Pill> : null}
      {session.reward != null ? <Pill>reward {session.reward}</Pill> : null}
      {session.resolved == null && session.reward == null ? <span className="text-xs text-muted-foreground">—</span> : null}
    </span>
  );
}

export function CaptureSessionPage({ sessionKey, record, onRecord }: { sessionKey: string; record: string | undefined; onRecord: (id: string | undefined) => void }) {
  return (
    <div className="min-w-0 space-y-6">
      <CaptureGate>{(access) => <SessionBody key={`${access.orgId}:${sessionKey}`} sessionKey={sessionKey} record={record} onRecord={onRecord} />}</CaptureGate>
    </div>
  );
}

function SessionBody({ sessionKey, record, onRecord }: { sessionKey: string; record: string | undefined; onRecord: (id: string | undefined) => void }) {
  const detail = useLoaded(() => captureService.getSession(sessionKey), [sessionKey]);
  // A save answers the updated row; it replaces the loaded one without a refetch.
  const [labelled, setLabelled] = useState<SessionRow | null>(null);
  const [exporting, setExporting] = useState(false);
  const d = detail.data;
  const back = <Link to="/insights/captures" className="inline-flex items-center gap-1 text-sm text-primary hover:underline"><ArrowLeft className="size-3.5" aria-hidden />Captured data</Link>;
  if (detail.error) return <>{back}<ErrorBanner message={`Could not load this session: ${detail.error}`} onRetry={detail.reload} /></>;
  if (!d) return <>{back}<p role="status" className="text-sm text-muted-foreground">Loading session…</p></>;
  const s = labelled ?? d.session;
  return (
    <>
      {back}
      <SessionHeader session={s} detail={d} onExport={() => setExporting(true)} />
      <SessionTiles detail={d} />
      <div className="grid gap-4 lg:grid-cols-[minmax(0,1fr)_22rem]">
        <Trajectory records={d.records} onOpen={onRecord} />
        <LabelsForm session={s} onSaved={setLabelled} />
      </div>
      <CaptureRecordDrawer executionId={record ?? null} onClose={() => onRecord(undefined)} />
      <ExportDialog
        open={exporting}
        onOpenChange={setExporting}
        title="Export this session's range"
        defaults={{ from: s.first_at, to: s.last_at, tags: s.tags, userIds: s.user_id ? [s.user_id] : [], sessionKeys: [s.session_key] }}
      />
    </>
  );
}

function SessionHeader({ session: s, detail, onExport }: { session: SessionRow; detail: SessionDetail; onExport: () => void }) {
  const minutes = Math.max(0, Math.round((Date.parse(s.last_at) - Date.parse(s.first_at)) / 60_000));
  const repo = detail.telemetry?.repository;
  return (
    <header className="flex flex-wrap items-start justify-between gap-4">
      <div className="min-w-0 space-y-1.5">
        <h1 className="flex flex-wrap items-center gap-2 text-xl font-semibold">
          {s.title || "Untitled session"}
          <SessionOutcome session={s} />
        </h1>
        <p className="text-sm text-muted-foreground">
          {[personLabel(s), s.client_name, repo, `${shortDateTime(s.first_at)} → ${clockTime(s.last_at)} (${minutes} min)`, `${formatInt(s.record_count)} requests`, s.models.join(", ")].filter(Boolean).join(" · ")}
        </p>
        <span className="flex flex-wrap gap-1">
          <TagChips tags={s.tags} />
          <TagChips tags={s.labels} tone="info" />
        </span>
        {s.note ? <p className="text-sm">{s.note}{s.label_source ? <span className="text-muted-foreground"> · {s.label_source}</span> : null}</p> : null}
      </div>
      <Button size="sm" onClick={onExport}>Export this session…</Button>
    </header>
  );
}

function SessionTiles({ detail }: { detail: SessionDetail }) {
  const s = detail.session;
  const t = detail.telemetry;
  const cacheRead = detail.records.reduce((n, r) => n + r.cache_read_tokens, 0);
  const tokens = s.prompt_tokens + s.completion_tokens;
  return (
    <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <StatCard label="Tokens" value={formatCompact(tokens)} hint={s.prompt_tokens ? `${Math.round((cacheRead / s.prompt_tokens) * 100)}% cache read` : undefined} />
      <StatCard label="Cost" value={s.cost_usd == null ? "—" : formatCurrency(s.cost_usd)} hint="metered" />
      <StatCard label="Tool decisions" value={t ? formatInt(t.tool_decisions) : "—"} hint={t ? `${formatInt(t.tool_results)} tool results (telemetry)` : "no client telemetry"} />
      <StatCard
        label="Delivered"
        value={t ? `+${formatInt(t.lines_added)} −${formatInt(t.lines_removed)}` : "—"}
        hint={t ? `lines · ${formatInt(t.commits)} commits · ${formatInt(t.pull_requests)} PRs` : "no client telemetry"}
      />
    </div>
  );
}

const DOT: Record<string, string> = {
  success: "border-success bg-success/20",
  warning: "border-warning bg-warning/20",
  destructive: "border-destructive bg-destructive/20",
  info: "border-info bg-info/20",
  muted: "border-primary bg-primary/20",
};

/** One line per request: its time, what ended it and the searchable preview. */
function stepTone(r: CaptureRow): string {
  const status = statusTone(r.status);
  if (status !== "success") return status;
  return r.finish_reason === "tool_use" || r.finish_reason === "tool_calls" ? "success" : "muted";
}

function Trajectory({ records, onOpen }: { records: CaptureRow[]; onOpen: (id: string) => void }) {
  return (
    <Panel title="Trajectory" description="One step per request, oldest first. Open a step for its messages." bodyClassName="p-0">
      {records.length === 0 ? (
        <p className="p-4 text-sm text-muted-foreground">No records in this session.</p>
      ) : (
        <ol className="relative py-2">
          {records.map((r, i) => (
            <li key={r.execution_id}>
              <button type="button" onClick={() => onOpen(r.execution_id)} className="flex w-full cursor-pointer items-start gap-3 px-4 py-2 text-left hover:bg-accent/40">
                <span className={cn("mt-1 size-3 shrink-0 rounded-full border-2", DOT[stepTone(r)])} aria-hidden />
                <span className={cn("min-w-0 flex-1 pb-2", i < records.length - 1 && "border-b border-border")}>
                  <span className="text-sm">
                    <b className="font-mono tabular-nums">{clockTime(r.created_at)}</b>{" "}
                    <span className="text-muted-foreground">#{i + 1} · {r.model_requested || "—"} · {stopLabel(r)} · {formatMs(r.duration_ms)}</span>
                  </span>
                  {r.preview ? <span className="mt-0.5 block truncate text-sm">“{r.preview.split("\n").at(-1)?.slice(0, 160)}”</span> : null}
                  {r.content_omitted ? <span className="mt-0.5 block text-xs text-muted-foreground">content not recorded</span> : null}
                </span>
              </button>
            </li>
          ))}
        </ol>
      )}
    </Panel>
  );
}
