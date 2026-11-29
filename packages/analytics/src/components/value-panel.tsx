import { ExternalLink, Target } from "lucide-react";
import {
  Badge,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@tokamak/ui";
import type { ValueGroupRow, ValueOutcome, ValueReport } from "../types";
import { cn } from "../lib/cn";
import {
  formatCurrency,
  formatDate,
  formatInt,
  formatPercent,
  parseNumber,
} from "../lib/format";
import { KpiGrid, KpiTile, deltaOf } from "./kpi-tiles";
import { EmptyState, ErrorBanner, Panel, TableSkeleton } from "./states";

// The Value tab: the window's metered spend read against the outcomes the
// customer's tooling reported — what the tokens BOUGHT. Spend per outcome and
// spend per KLOC divide the whole bill (the same figure as the summary tile);
// the by-kind rows divide each kind's attributed cost, so kinds compare.

export interface ValuePanelProps {
  report: ValueReport | undefined;
  loading?: boolean;
  error?: Error | null;
  onRetry?: () => void;
  /** Where "how do I report an outcome" points. */
  docsHref?: string;
  /** The host decides whether this audience can investigate executions. */
  onInspectExecution?: (id: string) => void;
  className?: string;
}

/** Human labels for the documented kinds; anything else is shown as typed. */
export const KIND_LABELS: Record<string, string> = {
  pr_merged: "PR merged",
  commit: "Commit",
  task_completed: "Task completed",
  ticket_closed: "Ticket closed",
  review_completed: "Review completed",
  deploy: "Deploy",
  custom: "Custom",
};

export function kindLabel(kind: string): string {
  return KIND_LABELS[kind] ?? kind.replace(/_/g, " ");
}

/** A ratio from the wire: null stays "—", never "$0.00". */
function money(v: string | number | null | undefined): string {
  return v == null ? "—" : formatCurrency(v);
}

function rate(v: string | number | null | undefined): string {
  return v == null ? "—" : formatPercent(parseNumber(v));
}

function linesOf(o: ValueOutcome): number {
  return (o.metrics?.loc_added ?? 0) + (o.metrics?.loc_deleted ?? 0);
}

function delta(
  a: string | number | null | undefined,
  b: string | number | null | undefined,
) {
  return a != null && b != null
    ? deltaOf(parseNumber(a), parseNumber(b))
    : undefined;
}

const EXAMPLE = `curl -X POST $TOKAMAK_URL/v1/outcomes \\
  -H "Authorization: Bearer $TOKAMAK_API_KEY" \\
  -d '{"kind":"pr_merged","external_id":"github:org/repo#42",
       "metrics":{"loc_added":120,"loc_deleted":8},
       "execution_ids":["<execution_id from the response>"]}'`;

export function ValuePanel({
  report,
  loading,
  error,
  onRetry,
  docsHref,
  onInspectExecution,
  className,
}: ValuePanelProps) {
  if (error && !report) {
    return (
      <ErrorBanner
        message={error.message}
        onRetry={onRetry}
        className={className}
      />
    );
  }
  const o = report?.outcomes;
  const p = report?.previous_outcomes;
  const spend = parseNumber(report?.spend.estimated_cost_usd);
  const empty = !loading && report && o && o.count === 0;

  return (
    <div className={cn("space-y-4", className)} data-testid="value-panel">
      <KpiGrid>
        <KpiTile
          label="Outcomes"
          value={o ? formatInt(o.count) : "—"}
          hint={
            o ? `${formatInt(o.attributed)} with attributed spend` : undefined
          }
          delta={o && p ? deltaOf(o.count, p.count) : undefined}
          polarity="higher-is-good"
          loading={loading}
          data-testid="value-kpi-outcomes"
        />
        <KpiTile
          label="Spend per outcome"
          value={money(o?.spend_per_outcome)}
          hint={report ? `of ${formatCurrency(spend)} spent` : undefined}
          delta={delta(o?.spend_per_outcome, p?.spend_per_outcome)}
          polarity="lower-is-good"
          loading={loading}
          data-testid="value-kpi-per-outcome"
        />
        <KpiTile
          label="Spend per KLOC"
          value={money(o?.spend_per_kloc)}
          hint={
            o
              ? o.lines_changed > 0
                ? `${formatInt(o.lines_changed)} lines changed`
                : "no loc_added / loc_deleted reported"
              : undefined
          }
          delta={delta(o?.spend_per_kloc, p?.spend_per_kloc)}
          polarity="lower-is-good"
          loading={loading}
          data-testid="value-kpi-per-kloc"
        />
        <KpiTile
          label="Attributed share"
          value={rate(o?.attributed_share)}
          hint={
            o
              ? `${formatCurrency(o.attributed_cost_usd)} explained by an outcome`
              : undefined
          }
          delta={delta(o?.attributed_share, p?.attributed_share)}
          polarity="higher-is-good"
          loading={loading}
          data-testid="value-kpi-share"
        />
      </KpiGrid>

      {empty ? (
        <Panel title="Value">
          <EmptyState
            icon={<Target className="size-5" aria-hidden />}
            title="No outcomes reported in this window"
            description="Report what your AI spend produced — merged pull requests, closed tickets, completed tasks — and this tab answers spend per outcome and cost per thousand lines changed."
          />
          <div className="mx-auto mt-2 max-w-2xl space-y-2">
            <pre className="overflow-x-auto rounded-md border border-border bg-muted/50 p-3 text-xs leading-relaxed text-foreground">
              {EXAMPLE}
            </pre>
            {docsHref && (
              <p className="text-center text-xs text-muted-foreground">
                The{" "}
                <a
                  href={docsHref}
                  target="_blank"
                  rel="noreferrer"
                  className="underline underline-offset-2 hover:text-foreground"
                >
                  reference
                </a>{" "}
                has a GitHub Action that reports every merged PR with its diff
                size.
              </p>
            )}
          </div>
        </Panel>
      ) : (
        <>
          <div
            className={cn(
              "grid gap-4",
              (report?.by_workload_class.length ?? 0) > 0 && "xl:grid-cols-2",
            )}
          >
            <GroupTable
              title="By kind"
              description="Each kind's attributed spend over its own outcomes, so kinds compare with each other."
              rows={report?.by_kind}
              loading={loading}
              labelOf={kindLabel}
              testId="value-by-kind"
            />
            {(report?.by_workload_class.length ?? 0) > 0 && (
              <GroupTable
                title="By workload class"
                description="The same figures across the workload classes reporters tagged."
                rows={report?.by_workload_class}
                loading={loading}
                labelOf={(k) => k}
                testId="value-by-class"
              />
            )}
          </div>
          <RecentTable
            rows={report?.recent}
            onInspectExecution={onInspectExecution}
            loading={loading}
            error={error}
            onRetry={onRetry}
          />
        </>
      )}
    </div>
  );
}

function GroupTable({
  title,
  description,
  rows,
  loading,
  labelOf,
  testId,
}: {
  title: string;
  description: string;
  rows: ValueGroupRow[] | undefined;
  loading?: boolean;
  labelOf: (key: string) => string;
  testId: string;
}) {
  return (
    <Panel title={title} description={description} bodyClassName="p-0">
      {loading && !rows ? (
        <TableSkeleton rows={4} className="p-3" />
      ) : (
        <Table data-testid={testId}>
          <TableHeader>
            <TableRow className="text-xs uppercase tracking-wide text-muted-foreground">
              <TableHead>Kind</TableHead>
              <TableHead className="text-right">Outcomes</TableHead>
              <TableHead className="text-right">Attributed</TableHead>
              <TableHead className="text-right">Per outcome</TableHead>
              <TableHead className="text-right">Lines</TableHead>
              <TableHead className="text-right">Per KLOC</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {(rows ?? []).map((r) => (
              <TableRow key={r.key}>
                <TableCell>{labelOf(r.key)}</TableCell>
                <TableCell className="text-right tabular-nums">
                  {formatInt(r.count)}
                </TableCell>
                <TableCell className="text-right tabular-nums">
                  {formatCurrency(r.attributed_cost_usd)}
                </TableCell>
                <TableCell className="text-right tabular-nums">
                  {money(r.cost_per_outcome)}
                </TableCell>
                <TableCell className="text-right tabular-nums">
                  {r.lines_changed > 0 ? formatInt(r.lines_changed) : "—"}
                </TableCell>
                <TableCell className="text-right tabular-nums">
                  {money(r.cost_per_kloc)}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
    </Panel>
  );
}

function RecentTable({
  rows,
  loading,
  error,
  onRetry,
  onInspectExecution,
}: {
  rows: ValueOutcome[] | undefined;
  loading?: boolean;
  error?: Error | null;
  onRetry?: () => void;
  onInspectExecution?: (id: string) => void;
}) {
  return (
    <Panel
      title="Recent outcomes"
      description="The newest reports in the window, with what each one cost."
      bodyClassName="p-0"
    >
      {error && (
        <ErrorBanner message={error.message} onRetry={onRetry} className="m-3" />
      )}
      {loading && !rows ? (
        <TableSkeleton rows={6} className="p-3" />
      ) : (
        <Table data-testid="value-recent">
          <TableHeader>
            <TableRow className="text-xs uppercase tracking-wide text-muted-foreground">
              <TableHead>When</TableHead>
              <TableHead>Kind</TableHead>
              <TableHead>Outcome</TableHead>
              <TableHead className="text-right">Lines</TableHead>
              <TableHead className="text-right">Requests</TableHead>
              <TableHead className="text-right">Attributed</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {(rows ?? []).map((o) => {
              const lines = linesOf(o);
              return (
                <TableRow key={o.id}>
                  <TableCell className="whitespace-nowrap text-xs text-muted-foreground">
                    {formatDate(o.occurred_at)}
                  </TableCell>
                  <TableCell>
                    <Badge variant="outline">{kindLabel(o.kind)}</Badge>
                    {o.workload_class && (
                      <span className="ml-1.5 text-xs text-muted-foreground">
                        {o.workload_class}
                      </span>
                    )}
                  </TableCell>
                  <TableCell className="max-w-[28rem]">
                    <div className="truncate">
                      {o.url ? (
                        <a
                          href={o.url}
                          target="_blank"
                          rel="noreferrer"
                          className="inline-flex max-w-full items-center gap-1 underline-offset-2 hover:underline"
                        >
                          <span className="truncate">
                            {o.title || o.external_id || kindLabel(o.kind)}
                          </span>
                          <ExternalLink
                            className="size-3 shrink-0 text-muted-foreground"
                            aria-hidden
                          />
                        </a>
                      ) : (
                        <span>
                          {o.title || o.external_id || kindLabel(o.kind)}
                        </span>
                      )}
                    </div>
                    {(o.repo || o.source) && (
                      <div className="truncate text-xs text-muted-foreground">
                        {[o.repo, o.source].filter(Boolean).join(" · ")}
                      </div>
                    )}
                    {o.execution_ids && o.execution_ids.length > 0 && (
                      <details className="mt-2 text-xs">
                        <summary className="cursor-pointer">{o.execution_ids.length} reported execution(s)</summary>
                        <p className="my-2 text-muted-foreground">Linked by the reporting application; not proof of a complete workflow.</p>
                        <ul className="space-y-2">{o.execution_ids.map((id) => <li key={id}>{onInspectExecution ? <button type="button" className="break-all text-left underline underline-offset-4" onClick={() => onInspectExecution(id)} aria-label={`Inspect execution ${id}`}>{id}</button> : <span className="break-all">{id}</span>}</li>)}</ul>
                      </details>
                    )}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    {lines > 0 ? formatInt(lines) : "—"}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    {o.attribution === "none"
                      ? "—"
                      : formatInt(o.attributed_requests)}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    {o.attribution === "none" ? (
                      <span
                        className="text-muted-foreground"
                        title="Reported without execution ids or a window"
                      >
                        unattributed
                      </span>
                    ) : (
                      formatCurrency(o.attributed_cost_usd)
                    )}
                  </TableCell>
                </TableRow>
              );
            })}
            {rows && rows.length === 0 && (
              <TableRow>
                <TableCell
                  colSpan={6}
                  className="text-center text-muted-foreground"
                >
                  Nothing in this window.
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      )}
    </Panel>
  );
}
