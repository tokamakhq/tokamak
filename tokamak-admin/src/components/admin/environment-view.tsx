import { useEffect, useState } from "react";
import { Badge, Button, Input, PageHeader, Tabs, TabsList, TabsTrigger, toast } from "@tokamak/ui";
import { RefreshCw } from "lucide-react";
import {
  environmentService,
  type EnvironmentRow,
  type EnvironmentView as EnvironmentData,
  type ObservedReport,
} from "@/services/environment-service";

const SERVICES = ["core", "auth", "billing", "gateway"];

export function isEnvironmentProblem(row: EnvironmentRow): boolean {
  return ["missing", "not-used", "old-name"].includes(row.state) ||
    row.comparison === "overrides-repository";
}

export function environmentChecklist(reports: ObservedReport[]): string {
  return [...new Set(reports.filter((observed) => !observed.stale).flatMap(({ report }) =>
    report.rows.filter((row) => row.sensitive && ["missing", "optional-unset"].includes(row.state))
      .map((row) => `tokamak-${report.environment} / ${row.item ?? `tokamak-runtime-${report.service}`} / ${row.name} (${row.state === "missing" ? "required" : "optional; check feature requirements"})`),
  ))].sort().join("\n");
}

export function EnvironmentView() {
  const [data, setData] = useState<EnvironmentData | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [refresh, setRefresh] = useState(0);
  const [service, setService] = useState("core");
  const [search, setSearch] = useState("");
  const [showAll, setShowAll] = useState(false);

  useEffect(() => {
    const controller = new AbortController();
    let active = true;
    void environmentService.list(controller.signal).then((result) => {
      if (active) { setData(result); setError(null); }
    }).catch(() => {
      if (active) { setData(null); setError("Environment reports are unavailable. Normal service traffic does not depend on this view."); }
    }).finally(() => { if (active) setLoading(false); });
    const timer = window.setTimeout(() => { if (active) setRefresh((value) => value + 1); }, 60_000);
    return () => { active = false; controller.abort(); window.clearTimeout(timer); };
  }, [refresh]);

  const reports = data?.reports ?? [];
  const selected = reports.filter((observed) => observed.report.service === service);
  const checklist = environmentChecklist(selected);

  return (
    <div className="space-y-4">
      <PageHeader title="Environment" description="Configuration reported by observed pods. Secrets are never displayed. Reports refresh about once a minute; replica coverage is not guaranteed."
        actions={<Button variant="outline" size="sm" disabled={loading} onClick={() => setRefresh((value) => value + 1)}>
          <RefreshCw className="mr-2 h-4 w-4" />Refresh
        </Button>} />
      {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
      {loading && !data && <p role="status" className="text-sm text-muted-foreground">Loading reports…</p>}
      {data && <>
        <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
          {SERVICES.map((name) => {
            const observed = reports.filter((item) => item.report.service === name);
            const fresh = observed.filter((item) => !item.stale);
            const problems = fresh.reduce((total, item) => total + item.report.rows.filter(isEnvironmentProblem).length, 0);
            return <button type="button" key={name} onClick={() => setService(name)} className="rounded-lg border p-4 text-left">
              <p className="font-medium capitalize">{name}</p>
              <p className="text-sm text-muted-foreground">{fresh.length ? `${fresh.length} recently observed pod(s), ${problems} finding(s)` : "No current report — configuration unknown"}</p>
            </button>;
          })}
        </div>
        <div className="flex flex-wrap gap-2" aria-label="Secret comparisons">
          {data.checks.map((check) => <Badge key={check.name} variant={check.status === "mismatch" ? "destructive" : "secondary"}>
            {check.name}: {check.status.replaceAll("-", " ")}
          </Badge>)}
        </div>
        <div className="flex flex-wrap items-center gap-3">
          <Tabs value={service} onValueChange={setService}>
            <TabsList aria-label="Environment service">{SERVICES.map((name) => <TabsTrigger key={name} value={name}>{name}</TabsTrigger>)}</TabsList>
          </Tabs>
          <Input className="max-w-sm" aria-label="Search environment keys" placeholder="Search configuration…" value={search} onChange={(event) => setSearch(event.target.value)} />
          <Button variant="outline" size="sm" onClick={() => setShowAll(!showAll)}>{showAll ? "Show findings" : "Show all keys"}</Button>
          <Button variant="outline" size="sm" disabled={!checklist} onClick={() => {
            void navigator.clipboard.writeText(checklist).then(() => toast.success("Missing-field checklist copied")).catch(() => toast.error("Could not copy checklist"));
          }}>Copy missing-field checklist</Button>
        </div>
        {!selected.length && <p className="rounded-lg border p-4 text-sm text-muted-foreground">
          No report received from {service}. The service may run an older image, lack an existing collection credential, or be unreachable. This is not proof of missing runtime configuration.
        </p>}
        {selected.map((observed) => <EnvironmentPod key={`${observed.report.environment}:${observed.report.pod}`} observed={observed} search={search} showAll={showAll} />)}
      </>}
    </div>
  );
}

export function EnvironmentPod({ observed, search, showAll }: { observed: ObservedReport; search: string; showAll: boolean }) {
  const { report } = observed;
  const rows = report.rows.filter((row) => row.name.toLowerCase().includes(search.toLowerCase()) &&
    (showAll || search !== "" || isEnvironmentProblem(row)));
  return <section className="rounded-lg border">
    <div className="space-y-1 border-b p-4">
      <div className="flex flex-wrap items-center gap-2"><h3 className="font-medium">{report.pod}</h3>
        <Badge variant={observed.stale ? "destructive" : "secondary"}>{observed.stale ? "Stale — not current evidence" : "Observed"}</Badge>
      </div>
      <p className="text-xs text-muted-foreground">{report.environment} · Profile: {report.profile || "none"} · Image: {report.image_version || "unknown"} · Catalog: {report.catalog_version}</p>
      <p className="text-xs text-muted-foreground">Last observation: {new Date(observed.observed_at).toLocaleString()} · Started: {new Date(report.started_at).toLocaleString()}</p>
    </div>
    {!rows.length ? <p className="p-4 text-sm text-muted-foreground">No matching findings. Show all keys to inspect defaults and optional requirements.</p> :
      <div className="overflow-x-auto"><table className="w-full text-left text-sm">
        <thead><tr className="border-b"><th className="p-3">Key</th><th className="p-3">State / source</th><th className="p-3">Value / requirements</th></tr></thead>
        <tbody>{rows.map((row) => <tr key={row.name} className="border-b last:border-0">
          <td className="p-3 align-top"><code className="break-all text-xs">{row.name}</code>
            {row.item && <p className="mt-1 text-xs text-muted-foreground">{row.item}</p>}</td>
          <td className="p-3 align-top"><p>{row.state.replaceAll("-", " ")}</p><p className="text-xs text-muted-foreground">{row.source}</p>
            {row.comparison && <p className="text-xs">{row.comparison.replaceAll("-", " ")}</p>}</td>
          <td className="max-w-xl break-all p-3 align-top">
            {row.sensitive ? <span className="text-muted-foreground">Secret value hidden</span> : <code>{row.value === undefined ? "Not supplied / default unknown" : row.value || "(empty)"}</code>}
            {row.fingerprints?.map((fingerprint) => <p key={fingerprint} className="font-mono text-xs">Fingerprint: {fingerprint}</p>)}
            {row.requirements?.map((requirement) => <p key={requirement.key} className="text-xs text-muted-foreground">Required when {requirement.key} = {requirement.equals}</p>)}
          </td>
        </tr>)}</tbody>
      </table></div>}
  </section>;
}
