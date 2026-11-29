import { Badge, Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@tokamak/ui";
import type { RouteFilter, RoutingCorrectionRow, RoutingReport } from "../types";
import { groupColor } from "../lib/colors";
import { formatDateTime, formatInt, formatPercent } from "../lib/format";
import { taskLabel } from "../lib/routing";
import { BarList } from "../insights/bars";
import { EmptyState, Panel } from "./states";

/**
 * Follow-up turns: how often one corrected the answer before it, charged to
 * the route that gave that answer, and how often a long conversation was kept
 * on its model for the prompt cache. A high correction rate after a cheap tier
 * is the clearest sign the router sends that tier work it cannot do.
 */
export function RoutingSessions({ report, onOpenRequests }: { report: RoutingReport; onOpenRequests?: (route: RouteFilter) => void }) {
  const s = report.totals.sessions;
  if (!s || (s.follow_ups === 0 && s.sticky === 0)) return null;
  const tiers = report.by_previous_tier ?? [];
  const models = report.by_previous_model ?? [];
  const recent = report.recent_corrections;
  return (
    <div className="space-y-4" data-testid="routing-sessions">
      <div className="grid gap-4 lg:grid-cols-3">
        <Panel
          className="lg:col-span-2"
          title="Corrections by the tier that answered before"
          description="A follow-up the classifier judged a complaint, correction or retry counts against the route that gave the answer before it. A high rate on a cheap tier means it is sent work it cannot do."
          data-testid="routing-corrections-by-tier"
        >
          <CorrectionTable rows={tiers} first="Previous tier" />
          {models.length > 0 && (
            <div className="mt-4">
              <div className="mb-2 text-xs font-medium text-muted-foreground">Correction rate after each model</div>
              <BarList
                columns={2}
                rows={models.map((m) => ({
                  key: m.model ?? "",
                  label: <span className="font-mono text-xs" title={m.model}>{m.model}</span>,
                  value: m.correction_rate ?? 0,
                  figures: [`${formatInt(m.corrections)} of ${formatInt(m.follow_ups)}`, formatPercent(m.correction_rate, 0)],
                }))}
                max={1}
              />
            </div>
          )}
        </Panel>
        <Panel title="Follow-up turns" description="Each turn counted once, however many tool calls it made, under policies with a follow-up setting on.">
          <dl className="grid grid-cols-2 gap-x-6 gap-y-3 text-sm" data-testid="routing-session-stats">
            <Stat label="Follow-ups" value={formatInt(s.follow_ups)} />
            <Stat label="Corrections" value={`${formatInt(s.corrections)} · ${formatPercent(s.correction_rate, 1)}`} />
            <Stat
              label="Previous turn known"
              value={formatPercent(s.follow_ups > 0 ? s.remembered / s.follow_ups : null, 0)}
              hint="Remembered per replica; a correction can only be charged to a known route."
            />
            <Stat label="Escalated on correction" value={formatInt(s.escalated)} hint="Corrections started above the tier they corrected." />
            <Stat
              label="Kept on their model"
              value={`${formatInt(s.sticky)} · ${formatPercent(s.sticky_share, 1)}`}
              hint="Long conversations kept on the previous turn's model for its prompt cache, rather than moved to the same or a cheaper tier."
            />
          </dl>
        </Panel>
      </div>

      {recent != null && (
        <Panel
          title="Latest corrections"
          description="The follow-ups that said the previous answer was wrong, with the route that gave it and the one that served the correction."
          actions={
            onOpenRequests && s.escalated > 0 ? (
              <button
                type="button"
                className="text-xs font-medium underline-offset-2 hover:underline"
                onClick={() => onOpenRequests({ reason: "correction_escalated" })}
              >
                Show escalated corrections
              </button>
            ) : undefined
          }
          data-testid="routing-recent-corrections"
        >
          {recent.length === 0 ? (
            <EmptyState title="No follow-up corrected an answer in this window" />
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  {["When", "Previous answer", "Correction served by", "Kind", "p"].map((h) => (
                    <TableHead key={h}>{h}</TableHead>
                  ))}
                </TableRow>
              </TableHeader>
              <TableBody>
                {recent.map((e, i) => (
                  <TableRow key={e.request_id ?? `${e.at}-${i}`}>
                    <TableCell className="whitespace-nowrap text-muted-foreground">{formatDateTime(e.at)}</TableCell>
                    <TableCell>
                      {e.previous_model ? (
                        <RouteCell model={e.previous_model} tier={e.previous_tier} />
                      ) : (
                        <span className="text-muted-foreground">Not remembered</span>
                      )}
                    </TableCell>
                    <TableCell>
                      <span className="inline-flex flex-wrap items-center gap-2">
                        <RouteCell model={e.model} tier={e.tier} />
                        {e.escalated && <Badge variant="secondary">escalated</Badge>}
                      </span>
                    </TableCell>
                    <TableCell>{e.task ? taskLabel(e.task) : "—"}</TableCell>
                    <TableCell className="tabular-nums">{e.probability == null ? "—" : e.probability.toFixed(2)}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </Panel>
      )}
    </div>
  );
}

function CorrectionTable({ rows, first }: { rows: RoutingCorrectionRow[]; first: string }) {
  if (rows.length === 0) {
    return <EmptyState title="No follow-up had a remembered previous turn" description="Corrections are charged to the route before them once the router has seen a session's earlier turn." />;
  }
  return (
    <Table>
      <TableHeader>
        <TableRow>
          {[first, "Follow-ups", "Corrections", "Rate"].map((h) => (
            <TableHead key={h}>{h}</TableHead>
          ))}
        </TableRow>
      </TableHeader>
      <TableBody>
        {rows.map((r) => (
          <TableRow key={`${r.tier}|${r.rank}`} data-testid={`correction-row-${r.tier}`}>
            <TableCell>
              <span className="inline-flex items-center gap-2">
                <span className="inline-block size-2.5 rounded-sm" style={{ background: r.rank == null ? "var(--muted-foreground)" : groupColor(r.rank) }} aria-hidden />
                <span className="font-medium">{r.tier}</span>
              </span>
            </TableCell>
            <TableCell className="tabular-nums">{formatInt(r.follow_ups)}</TableCell>
            <TableCell className="tabular-nums">{formatInt(r.corrections)}</TableCell>
            <TableCell className="w-48">
              <span className="flex items-center gap-2">
                <span className="h-1.5 flex-1 overflow-hidden rounded-full bg-muted">
                  <span className="block h-full rounded-full bg-primary" style={{ width: `${Math.round((r.correction_rate ?? 0) * 100)}%` }} />
                </span>
                <span className="w-10 text-right tabular-nums">{formatPercent(r.correction_rate, 0)}</span>
              </span>
            </TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}

function RouteCell({ model, tier }: { model: string; tier?: string }) {
  return (
    <span className="inline-flex flex-col">
      <span className="font-mono text-xs">{model}</span>
      {tier && <span className="text-xs text-muted-foreground">{tier}</span>}
    </span>
  );
}

function Stat({ label, value, hint }: { label: string; value: string; hint?: string }) {
  return (
    <div className="min-w-0" title={hint}>
      <dt className="text-[11px] uppercase tracking-wide text-muted-foreground">{label}</dt>
      <dd className="truncate tabular-nums">{value}</dd>
    </div>
  );
}
