import { useEffect, useMemo, useState } from "react";
import { Button } from "@tokamak/ui";
import { loadOrganizationTeams, type OrganizationTeams as TeamData } from "@/services/organization-teams-service";
import { useAuth } from "@/stores/auth-store";

export function OrganizationTeams({ organizationId }: { organizationId: number }) {
  const identity = useAuth((state) => state.user?.id);
  const token = useAuth((state) => state.accessToken);
  const [revision, setRevision] = useState(0);
  const scope = useMemo(() => ({ identity, organizationId, revision, authenticated: Boolean(token) }), [identity, organizationId, revision, token]);
  const [result, setResult] = useState<{ scope: object; data?: TeamData; error?: string }>();
  useEffect(() => {
    const abort = new AbortController();
    if (identity && token) {
      loadOrganizationTeams(organizationId, abort.signal).then(
        (data) => { if (!abort.signal.aborted) setResult({ scope, data }); },
        (error: unknown) => { if (!abort.signal.aborted) setResult({ scope, error: error instanceof Error ? error.message : "Teams unavailable" }); },
      );
    }
    return () => abort.abort();
  }, [identity, token, organizationId, scope]);
  const current = result?.scope === scope ? result : undefined;
  return (
    <section className="space-y-4" aria-label="Organization teams">
      <h3 className="text-sm font-semibold">Teams and attributed usage</h3>
      <p className="text-sm text-muted-foreground">Tenant-authorized view only. Platform standing does not grant access. The organization pays; teams are attribution groups, not billing subjects.</p>
      <Button variant="outline" onClick={() => setRevision((value) => value + 1)}>Refresh teams</Button>
      {current?.error ? <p role="alert">{current.error}</p> : current?.data ? <>
        <ul className="space-y-2">{current.data.teams.map((team) => <li key={team.internal_id} className="rounded-md border p-3">{team.path_names.join(" / ") || team.name}{team.archived ? " (archived)" : ""}</li>)}</ul>
        {!current.data.teams.length && <p>No teams in this organization.</p>}
        <h4 className="text-sm font-semibold">Last 30 days · direct team attribution</h4>
        <p className="text-xs text-muted-foreground">Usage cost in USD, not wallet debits. No descendant roll-up. Teams absent from this ranking are not assumed to have zero cost.</p>
        {current.data.spendError ? <p role="alert">{current.data.spendError}</p> : current.data.spend === null ? <p>Spend requires org.usage_limits.manage in this organization.</p> : <>
          <table className="w-full text-sm"><thead><tr><th className="text-left">Team</th><th className="text-right">Requests</th><th className="text-right">Usage cost (USD)</th></tr></thead><tbody>{current.data.spend.map((row) => <tr key={row.key}><td>{row.label || "Unattributed"}</td><td className="text-right">{row.request_count}</td><td className="text-right font-mono">{row.estimated_cost_usd}</td></tr>)}</tbody></table>
          <p className="text-xs text-muted-foreground">Showing {current.data.spend.length} of {current.data.spendTotal} attribution groups, ordered by cost.</p>
        </>}
      </> : <p>{identity && token ? "Loading team access…" : "Sign in to view teams."}</p>}
    </section>
  );
}
