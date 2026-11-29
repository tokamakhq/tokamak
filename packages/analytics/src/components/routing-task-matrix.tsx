import type { RoutingReport, RoutingTaskModelRow } from "../types";
import { formatCurrency, formatDuration, formatInt, formatPercent } from "../lib/format";
import { routePickedByLabel, taskLabel } from "../lib/routing";
import { BarList } from "../insights/bars";
import { Panel } from "./states";

const MAX_TASKS = 10;
const MAX_MODELS = 6;

/**
 * Kind of work × served model: how many requests of each kind each model took
 * and how they fared. It is the evidence a tier's strengths should rest on —
 * "is Fable better at front-end work than Astra here?" — so each cell carries
 * the error and truncation rates beside the count, and its shade is the
 * model's share of that kind's requests.
 */
export function RoutingTaskMatrix({ report }: { report: RoutingReport }) {
  const named = report.by_task.filter((t) => t.task !== "");
  if (named.length === 0) return null;
  // Named kinds first, busiest first; the requests with none at the bottom.
  const tasks = [...named.slice(0, MAX_TASKS - 1), ...report.by_task.filter((t) => t.task === "")];
  const inMatrix = new Set(report.task_models.map((r) => r.model));
  const models = report.by_model.map((m) => m.model).filter((m) => inMatrix.has(m)).slice(0, MAX_MODELS);
  const cell = new Map<string, RoutingTaskModelRow>();
  for (const r of report.task_models) cell.set(`${r.task}\u0000${r.model}`, r);

  return (
    <div className="grid gap-4 lg:grid-cols-3">
      <Panel
        className="lg:col-span-2"
        title="By kind of work"
        description="Requests of each kind per served model, with their error and truncation rates. The shade is the model's share of the kind — the evidence to set a tier's strengths from."
        data-testid="routing-task-matrix"
      >
        <div className="overflow-x-auto">
          <table className="w-full min-w-[560px] border-separate border-spacing-1 text-xs">
            <thead>
              <tr>
                <th className="w-40 text-left font-medium text-muted-foreground">Kind of work</th>
                {models.map((m) => (
                  <th key={m} className="px-1 text-left font-mono font-normal text-muted-foreground" title={m}>
                    {m.split("/").pop()}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody>
              {tasks.map((t) => (
                <tr key={t.task}>
                  <th scope="row" className="text-left align-top font-normal">
                    <div className="font-medium text-foreground">{taskLabel(t.task)}</div>
                    <div className="text-muted-foreground">
                      {formatInt(t.requests)} · {t.task ? `${formatPercent(t.requests > 0 ? t.task_applied / t.requests : null, 0)} confident` : "no kind named"}
                    </div>
                  </th>
                  {models.map((m) => {
                    const r = cell.get(`${t.task}\u0000${m}`);
                    if (!r) return <td key={m} className="rounded-md bg-muted/30 p-2 text-muted-foreground">—</td>;
                    const share = r.share ?? 0;
                    return (
                      <td
                        key={m}
                        className="rounded-md p-2 align-top tabular-nums"
                        style={{ background: `color-mix(in oklab, var(--primary) ${Math.round(8 + share * 42)}%, transparent)` }}
                        title={`${taskLabel(t.task)} on ${m}: ${formatInt(r.requests)} requests (${formatPercent(share, 0)} of the kind) · errors ${formatPercent(r.error_rate, 1)} · truncated ${formatPercent(r.truncation_rate, 1)} · p50 ${formatDuration(r.p50_latency_ms)} · ${r.cost_per_request == null ? "—" : formatCurrency(r.cost_per_request)} a request`}
                        data-testid={`task-cell-${t.task || "none"}-${m}`}
                      >
                        <div className="font-medium text-foreground">{formatInt(r.requests)}</div>
                        <div className="text-muted-foreground">
                          {r.errors > 0 ? `${formatPercent(r.error_rate, 0)} err` : "no errors"}
                          {r.truncated > 0 ? ` · ${formatPercent(r.truncation_rate, 0)} cut` : ""}
                        </div>
                      </td>
                    );
                  })}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </Panel>
      <Panel title="Why this model within its tier" description="Whether the tier's order chose the model, or a strength or the API preference moved another one ahead.">
        <BarList
          columns={2}
          rows={report.picked_by.map((p) => ({
            key: p.key || "order",
            label: routePickedByLabel(p.key),
            value: p.requests,
            figures: [formatInt(p.requests), formatPercent(p.share, 0)],
          }))}
        />
      </Panel>
    </div>
  );
}
