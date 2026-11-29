import { useEffect, useState } from "react";
import { createFileRoute } from "@tanstack/react-router";
import { PageHeader } from "@tokamak/ui";
import { Panel } from "@tokamak/analytics";
import { economicsService, type RunReport } from "@/services/economics-service";
import {
  resolveActiveOrganization,
  useOrganizationStore,
} from "@/stores/organization-store";
import { useAuth } from "@/stores/auth-store";
export const Route = createFileRoute("/settings/runs/$runId")({
  component: RunPage,
});
function RunPage() {
  const { runId } = Route.useParams();
  const org = useOrganizationStore(
      (s) =>
        resolveActiveOrganization(s.organizations, s.activeOrganizationId)?.id,
    ),
    user = useAuth((s) => s.user?.id);
  return org ? (
    <RunDetails key={`${org}:${user}:${runId}`} id={runId} org={org} />
  ) : null;
}
function RunDetails({ id, org }: { id: string; org: number }) {
  const [data, setData] = useState<RunReport>(),
    [error, setError] = useState<string>();
  useEffect(() => {
    let live = true;
    economicsService
      .run(id)
      .then((r) => {
        if (live && r.run.organization_id === org) setData(r);
      })
      .catch(() => {
        if (live) setError("Run unavailable in this account or organization.");
      });
    return () => {
      live = false;
    };
  }, [id, org]);
  return (
    <div className="space-y-6">
      <PageHeader as="h1" title="Workload run" description={id} />
      {error && <p role="alert">{error}</p>}
      {data ? (
        <>
          <Panel title={data.run.workload} description={data.run.acceptance}>
            <p>
              {data.run.state} · Acceptance: {data.outcome_status ?? "unlinked"}
            </p>
            <p>
              {data.executions} executions · {data.tokens} tokens · Supplier
              pricing: {data.priced_executions}/{data.executions}
            </p>
            <dl className="mt-3 grid grid-cols-2 gap-2">
              {Object.entries(data.costs_by_basis).map(([basis, cost]) => (
                <div key={basis}>
                  <dt className="text-sm text-muted-foreground">
                    {basis.replaceAll("_", " ")}
                  </dt>
                  <dd>${cost}</dd>
                </div>
              ))}
            </dl>
            <p className="mt-3 text-sm text-muted-foreground">
              Supplier estimate: ${data.supplier_estimate_usd}. This is catalog
              evidence, not an invoice or a wallet debit.
            </p>
          </Panel>
          <Panel
            title="Provider attempts"
            description="Child amounts explain the attempt. They are not extra customer charges."
          >
            <div className="overflow-x-auto">
              <table className="w-full text-left text-sm">
                <thead>
                  <tr>
                    {[
                      "Execution",
                      "Attempt",
                      "Provider / model",
                      "Evidence",
                      "Outcome",
                      "Rated amount",
                    ].map((x) => (
                      <th className="p-2" key={x}>
                        {x}
                      </th>
                    ))}
                  </tr>
                </thead>
                <tbody>
                  {data.provider_children.map((c) => (
                    <tr
                      key={`${c.execution_id}:${c.child_seq}`}
                      className="border-t"
                    >
                      <td className="p-2">{c.execution_id.slice(0, 8)}</td>
                      <td>{c.child_seq}</td>
                      <td>
                        {c.provider} / {c.model}
                      </td>
                      <td>{c.evidence_kind || "unknown"}</td>
                      <td>{c.outcome || "pending"}</td>
                      <td>
                        {c.rated_actual === null
                          ? "Unknown"
                          : `$${c.rated_actual}`}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
            {!data.provider_children.length && (
              <p className="text-sm">No provider-child evidence recorded.</p>
            )}
            {data.children_truncated && (
              <p className="text-sm">
                Showing the first 1,000 provider attempts.
              </p>
            )}
          </Panel>
        </>
      ) : (
        !error && <p>Loading run…</p>
      )}
    </div>
  );
}
