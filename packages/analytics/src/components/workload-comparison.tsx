import { useState } from "react";
import { Button } from "@tokamak/ui";
import { Panel } from "./states";
export interface Experiment {
  id: string;
  organization_id: number;
  owner_id: number;
  external_id: string;
  baseline: string;
  candidate: string;
  basis: string;
  slo_ms: number;
  created_at: string;
  promoted_at: string | null;
}
export interface ComparisonRun {
  id: string;
  outcome_id: number | null;
  acceptance: string;
  state: string;
  cost_usd: string;
  executions: number;
  priced_executions: number;
  duration_ms: number | null;
  models: string;
  acceptance_definition: string;
  rubric_version: string;
}
export interface Cohort {
  runs: number;
  samples: number;
  accepted: number;
  failed: number;
  pending: number;
  cost_usd: string;
  cost_per_accepted: string | null;
  coverage: number;
  p50_ms: number | null;
  p95_ms: number | null;
  run_details: ComparisonRun[];
  details_truncated: boolean;
}
export interface WorkloadComparison {
  experiment: Experiment;
  baseline: Cohort;
  candidate: Cohort;
  quality_lower_bound: number;
  promotable: boolean;
  reasons: string[];
}
export function WorkloadComparisonPanel({
  data,
  canPromote,
  promoting,
  onPromote,
}: {
  data: WorkloadComparison;
  canPromote: boolean;
  promoting: boolean;
  onPromote: () => void;
}) {
  const [selected, setSelected] = useState<ComparisonRun>();
  const rows: [string, Cohort][] = [
    [data.experiment.baseline, data.baseline],
    [data.experiment.candidate, data.candidate],
  ];
  return (
    <Panel
      title="Workload comparison"
      description={`Basis: ${data.experiment.basis.replaceAll("_", " ")} · Inference costs only · Collection begins ${new Date(data.experiment.created_at).toLocaleString()}`}
    >
      <div className="overflow-x-auto">
        <table className="w-full text-left text-sm">
          <thead>
            <tr>
              {[
                "Cohort",
                "Accepted / failed / pending",
                "Cost / accepted",
                "All included cost",
                "Pricing coverage",
                "p50 / p95 run latency",
              ].map((x) => (
                <th className="p-2" key={x}>
                  {x}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {rows.map(([name, c]) => (
              <tr key={name} className="border-t">
                <td className="p-2">
                  {name}
                  <small className="block text-muted-foreground">
                    {c.runs} runs · {c.samples} outcomes
                  </small>
                </td>
                <td className="p-2">
                  {c.accepted} / {c.failed} / {c.pending}
                </td>
                <td className="p-2">
                  {c.cost_per_accepted === null
                    ? "Undefined"
                    : `$${c.cost_per_accepted}`}
                </td>
                <td className="p-2">${c.cost_usd}</td>
                <td className="p-2">{(c.coverage * 100).toFixed(1)}%</td>
                <td className="p-2">
                  {c.p50_ms === null ? "Unknown" : `${Math.round(c.p50_ms)} ms`}{" "}
                  /{" "}
                  {c.p95_ms === null ? "Unknown" : `${Math.round(c.p95_ms)} ms`}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <p className="mt-3 text-sm">
        Conservative 95% quality lower bound:{" "}
        {(100 * data.quality_lower_bound).toFixed(2)} percentage points.
        Required: ≥ −2 points, ≥10% lower cost per accepted outcome, complete
        evidence, and p95 ≤ {data.experiment.slo_ms} ms.
      </p>
      {data.reasons.length > 0 && (
        <ul className="my-3 list-disc pl-5 text-sm">
          {data.reasons.map((reason) => (
            <li key={reason}>{reason}</li>
          ))}
        </ul>
      )}
      <Button
        className="mt-3"
        disabled={!canPromote || !data.promotable || promoting}
        onClick={onPromote}
      >
        {promoting ? "Checking evidence…" : "Promote same-model routing"}
      </Button>
      <p className="mt-2 text-xs text-muted-foreground">
        Promotion is rechecked on the server, applies only to the measured
        candidate workload and models for 30 days, and is revoked if included
        outcome evidence changes.
      </p>
      <details className="mt-4">
        <summary className="cursor-pointer text-sm">Inspect runs</summary>
        <div className="mt-2 flex flex-wrap gap-2">
          {rows.flatMap(([name, c]) =>
            c.run_details.map((r) => (
              <Button
                variant="outline"
                size="sm"
                key={r.id}
                onClick={() => setSelected(r)}
              >
                {name} · {r.id.slice(0, 8)}
              </Button>
            )),
          )}
        </div>
        {rows.some(([, c]) => c.details_truncated) && (
          <p className="text-xs">
            Showing the first 100 runs per cohort. Totals include all runs.
          </p>
        )}
        {selected && (
          <dl className="mt-3 grid grid-cols-2 gap-2 text-sm">
            <dt>Run</dt>
            <dd className="break-all">
              <a
                className="underline"
                href={`/settings/runs/${encodeURIComponent(selected.id)}`}
              >
                {selected.id}
              </a>
            </dd>
            <dt>Acceptance</dt>
            <dd>{selected.acceptance}</dd>
            <dt>Models</dt>
            <dd>{selected.models || "Unknown"}</dd>
            <dt>Cost</dt>
            <dd>${selected.cost_usd}</dd>
            <dt>Executions with pricing</dt>
            <dd>
              {selected.priced_executions} / {selected.executions}
            </dd>
            <dt>Definition</dt>
            <dd>
              {selected.acceptance_definition} · {selected.rubric_version}
            </dd>
          </dl>
        )}
      </details>
    </Panel>
  );
}
