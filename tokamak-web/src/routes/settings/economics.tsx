import { useEffect, useRef, useState } from "react";
import { createFileRoute } from "@tanstack/react-router";
import { Button, Input, PageHeader } from "@tokamak/ui";
import {
  Panel,
  WorkloadComparisonPanel,
  type WorkloadComparison,
} from "@tokamak/analytics";
import { economicsService } from "@/services/economics-service";
import { useAuth } from "@/stores/auth-store";
import {
  resolveActiveOrganization,
  useOrganizationStore,
} from "@/stores/organization-store";
import {
  PlatformPermissions,
  useOrgPermission,
} from "@/stores/platform-rbac-store";
export const Route = createFileRoute("/settings/economics")({
  component: EconomicsPage,
});
function EconomicsPage() {
  const org = useOrganizationStore(
      (s) =>
        resolveActiveOrganization(s.organizations, s.activeOrganizationId)?.id,
    ),
    user = useAuth((s) => s.user?.id);
  const canPromote = useOrgPermission(
      PlatformPermissions.OrgOutcomesVerify,
      org,
    ),
    canReport = useOrgPermission(PlatformPermissions.OrgOutcomesReport, org);
  return (
    <div className="space-y-6">
      <PageHeader
        as="h1"
        title="Workload efficiency"
        description="Declare a comparison before collecting runs. Compare the same model and acceptance definition with complete pricing."
      />
      {org && (
        <ComparisonForm
          key={`${user}:${org}`}
          org={org}
          canPromote={canPromote}
          canReport={canReport}
        />
      )}
    </div>
  );
}
function ComparisonForm({
  org,
  canPromote,
  canReport,
}: {
  org: number;
  canPromote: boolean;
  canReport: boolean;
}) {
  const [id, setID] = useState(""),
    [external, setExternal] = useState(""),
    [baseline, setBaseline] = useState(""),
    [candidate, setCandidate] = useState(""),
    [basis, setBasis] = useState("committed_charge"),
    [slo, setSLO] = useState("60000");
  const [data, setData] = useState<WorkloadComparison>(),
    [error, setError] = useState<string>(),
    [busy, setBusy] = useState(false);
  const live = useRef(true);
  useEffect(() => {
    live.current = true;
    return () => {
      live.current = false;
    };
  }, []);
  async function act(action: "declare" | "read" | "promote") {
    setBusy(true);
    setError(undefined);
    try {
      let current = id;
      if (action === "declare") {
        const e = await economicsService.declareExperiment({
          external_id: external,
          baseline,
          candidate,
          basis,
          slo_ms: Number(slo),
        });
        if (e.organization_id !== org)
          throw new Error("Organization changed; reload this page.");
        current = e.id;
        if (live.current) setID(e.id);
      }
      const result =
        action === "promote"
          ? await economicsService.promote(current)
          : await economicsService.compare(current);
      if (result.experiment.organization_id !== org)
        throw new Error("Organization changed; reload this page.");
      if (live.current) setData(result);
    } catch (e) {
      if (live.current)
        setError(e instanceof Error ? e.message : "Comparison failed");
    } finally {
      if (live.current) setBusy(false);
    }
  }
  const fields: [string, string, (value: string) => void][] = [
    ["Comparison name", external, setExternal],
    ["Baseline workload version", baseline, setBaseline],
    ["Candidate workload version", candidate, setCandidate],
    ["Latency SLO (milliseconds)", slo, setSLO],
  ];
  return (
    <>
      <Panel
        title="Declare a comparison"
        description="Only your runs starting after this declaration count. Failed and rejected work stays in the cost numerator. Definitions are immutable."
      >
        <div className="grid gap-3 md:grid-cols-2">
          {fields.map(([label, value, setter]) => (
            <label className="text-sm" key={label}>
              {label}
              <Input value={value} onChange={(e) => setter(e.target.value)} />
            </label>
          ))}
          <label className="text-sm">
            Cost basis
            <select
              className="block w-full rounded border bg-background p-2"
              value={basis}
              onChange={(e) => setBasis(e.target.value)}
            >
              {[
                "committed_charge",
                "per_source_estimate",
                "fallback_estimate",
                "catalog_estimate",
                "not_billed_shadow",
                "not_billed_bypass",
              ].map((x) => (
                <option key={x} value={x}>
                  {x.replaceAll("_", " ")}
                </option>
              ))}
            </select>
          </label>
        </div>
        <Button
          className="mt-3"
          disabled={!canReport || busy || !external || !baseline || !candidate}
          onClick={() => void act("declare")}
        >
          Declare comparison
        </Button>
        <div className="mt-4 flex gap-2">
          <Input
            aria-label="Existing experiment ID"
            value={id}
            onChange={(e) => setID(e.target.value)}
            placeholder="Existing comparison ID"
          />
          <Button
            variant="outline"
            disabled={busy || !id}
            onClick={() => void act("read")}
          >
            Load / refresh
          </Button>
        </div>
        {error && (
          <p className="mt-3 text-sm text-destructive" role="alert">
            {error}
          </p>
        )}
      </Panel>
      {data && (
        <WorkloadComparisonPanel
          key={data.experiment.id}
          data={data}
          canPromote={canPromote}
          promoting={busy}
          onPromote={() => void act("promote")}
        />
      )}
    </>
  );
}
