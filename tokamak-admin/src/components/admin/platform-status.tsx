import { Fragment, useEffect, useMemo, useState } from "react";
import {
  AlertTriangle,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  CircleDashed,
  CircleHelp,
  Copy,
  Info,
  Loader2,
  MinusCircle,
  RefreshCw,
  XCircle,
} from "lucide-react";
import {
  Badge,
  Button,
  Input,
  PageHeader,
  StatCard,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  Tabs,
  TabsList,
  TabsTrigger,
  toast,
} from "@tokamak/ui";
import {
  platformStatusService,
  type FeatureStatus,
  type StatusCheck,
  type StatusFeature,
  type StatusService,
  type StatusSnapshot,
  type Tri,
} from "@/services/platform-status-service";
import { settingsAccess, usePlatformRbacStore } from "@/stores/platform-rbac-store";
import { filterFeatures, groupFeatures, needsAttention, type StatusFilter } from "./platform-status-model";

// Status — one page that says, for every feature and integration of this
// deployment, whether it is switched on, whether its settings are present and
// whether it actually works. Core builds the snapshot from the environment
// reports every service publishes plus live probes; nothing here is a secret.

const REFRESH_MS = 30_000;

const STATUS_LABEL: Record<FeatureStatus, string> = {
  operational: "Operational",
  degraded: "Degraded",
  unknown: "Unknown",
  misconfigured: "Misconfigured",
  failing: "Failing",
  disabled: "Disabled",
};

const STATUS_CLASS: Record<FeatureStatus, string> = {
  operational: "border-success/40 bg-success/10 text-success",
  degraded: "border-warning/40 bg-warning/10 text-warning",
  unknown: "border-border bg-muted text-muted-foreground",
  misconfigured: "border-destructive/40 bg-destructive/10 text-destructive",
  failing: "border-destructive/40 bg-destructive/10 text-destructive",
  disabled: "border-border bg-transparent text-muted-foreground",
};

function StatusBadge({ status }: { status: FeatureStatus }) {
  return <Badge variant="outline" className={STATUS_CLASS[status]}>{STATUS_LABEL[status]}</Badge>;
}

function TriCell({ value, muted }: { value: Tri; muted?: boolean }) {
  if (muted) return <span className="text-muted-foreground" aria-label="Not applicable">—</span>;
  if (value === "yes") return <CheckCircle2 className="h-4 w-4 text-success" aria-label="Yes" />;
  if (value === "no") return <XCircle className="h-4 w-4 text-destructive" aria-label="No" />;
  return <CircleHelp className="h-4 w-4 text-muted-foreground" aria-label="Unknown" />;
}

function CheckIcon({ level }: { level: StatusCheck["level"] }) {
  switch (level) {
    case "ok": return <CheckCircle2 className="h-4 w-4 shrink-0 text-success" aria-label="Passed" />;
    case "fail": return <XCircle className="h-4 w-4 shrink-0 text-destructive" aria-label="Failed" />;
    case "warn": return <AlertTriangle className="h-4 w-4 shrink-0 text-warning" aria-label="Warning" />;
    case "info": return <Info className="h-4 w-4 shrink-0 text-info" aria-label="Information" />;
    default: return <CircleDashed className="h-4 w-4 shrink-0 text-muted-foreground" aria-label="Unknown" />;
  }
}

function ago(iso: string | undefined, now: number): string {
  if (!iso) return "never";
  const seconds = Math.max(0, Math.round((now - new Date(iso).getTime()) / 1000));
  if (seconds < 60) return `${seconds}s ago`;
  if (seconds < 3600) return `${Math.round(seconds / 60)}m ago`;
  return `${Math.round(seconds / 3600)}h ago`;
}

export function PlatformStatus() {
  // Nothing else in the console loads platform access, so this page must.
  const loadPlatformAccess = usePlatformRbacStore((s) => s.loadPlatformAccess);
  const access = usePlatformRbacStore(settingsAccess);
  const accessError = usePlatformRbacStore((s) => s.lastError);
  useEffect(() => { void loadPlatformAccess(); }, [loadPlatformAccess]);

  if (access === "error") {
    return (
      <div className="space-y-2 text-sm text-muted-foreground">
        <p>Could not load your platform permissions: {accessError}</p>
        <Button variant="outline" size="sm" onClick={() => void loadPlatformAccess(true)}>
          <RefreshCw className="mr-2 h-4 w-4" />Retry
        </Button>
      </div>
    );
  }
  if (access === "loading") {
    return (
      <div className="flex items-center justify-center py-12" aria-label="Loading permissions">
        <Loader2 className="h-6 w-6 animate-spin text-muted-foreground" />
      </div>
    );
  }
  if (access === "denied") {
    return <p className="text-sm text-muted-foreground">Platform settings permission is required.</p>;
  }
  return <StatusView />;
}

function StatusView() {
  const [data, setData] = useState<StatusSnapshot | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [tick, setTick] = useState({ count: 0, refresh: false });
  const [filter, setFilter] = useState<StatusFilter>("attention");
  const [search, setSearch] = useState("");
  const [open, setOpen] = useState<Set<string>>(new Set());
  const [now, setNow] = useState(() => Date.now());

  useEffect(() => {
    const controller = new AbortController();
    let active = true;
    void platformStatusService.get(tick.refresh, controller.signal).then((result) => {
      if (!active) return;
      setData(result);
      setError(null);
      setNow(Date.now());
    }).catch(() => {
      if (active) setError("The status snapshot is unavailable. Core may be restarting or unreachable.");
    }).finally(() => { if (active) setLoading(false); });
    const timer = window.setTimeout(() => {
      if (!active) return;
      setLoading(true);
      setTick((value) => ({ count: value.count + 1, refresh: false }));
    }, REFRESH_MS);
    return () => { active = false; controller.abort(); window.clearTimeout(timer); };
  }, [tick]);

  const features = useMemo(() => data?.features ?? [], [data]);
  const attention = useMemo(() => features.filter(needsAttention).length, [features]);
  const visible = useMemo(() => filterFeatures(features, filter, search), [features, filter, search]);
  const counts = data?.counts ?? {};
  const enabled = features.filter((feature) => feature.enabled === "yes").length;

  const toggle = (id: string) => setOpen((previous) => {
    const next = new Set(previous);
    if (next.has(id)) next.delete(id);
    else next.add(id);
    return next;
  });

  const copyPublicUrl = () => {
    void navigator.clipboard.writeText(platformStatusService.publicUrl())
      .then(() => toast.success("Public status URL copied"))
      .catch(() => toast.error("Could not copy the URL"));
  };

  return (
    <div className="space-y-5">
      <PageHeader
        title="Status"
        description="Every feature and integration of this deployment: is it enabled, is it configured, and does it work. Built from the configuration each service reports plus live checks; secrets are never shown."
        actions={
          <div className="flex gap-2">
            <Button variant="outline" size="sm" onClick={copyPublicUrl}>
              <Copy className="mr-2 h-4 w-4" />Public status URL
            </Button>
            <Button variant="outline" size="sm" disabled={loading} onClick={() => {
              setLoading(true);
              setTick((value) => ({ count: value.count + 1, refresh: true }));
            }}>
              {loading ? <Loader2 className="mr-2 h-4 w-4 animate-spin" /> : <RefreshCw className="mr-2 h-4 w-4" />}
              Refresh
            </Button>
          </div>
        }
      />
      {error && <p role="alert" className="rounded-lg border border-destructive/50 bg-destructive/10 p-4 text-sm text-destructive">{error}</p>}
      {!data && loading && (
        <div className="flex min-h-[300px] items-center justify-center" aria-label="Loading status">
          <Loader2 className="h-6 w-6 animate-spin text-muted-foreground" />
        </div>
      )}
      {data && <>
        <OverallBanner data={data} attention={attention} now={now} />
        {(data.notices ?? []).map((notice) => (
          <p key={notice} role="alert" className="rounded-lg border border-warning/40 bg-warning/10 p-3 text-sm">{notice}</p>
        ))}
        <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
          <StatCard label="Enabled features" value={`${enabled} / ${features.length}`} hint={`${counts.disabled ?? 0} switched off`}
            icon={<CheckCircle2 />} tone="primary" />
          <StatCard label="Operational" value={counts.operational ?? 0} hint="Enabled, configured, working" icon={<CheckCircle2 />} tone="success" />
          <StatCard label="Need attention" value={attention}
            hint={`${(counts.misconfigured ?? 0) + (counts.failing ?? 0)} broken · ${counts.degraded ?? 0} degraded`}
            icon={<AlertTriangle />} tone={attention ? "destructive" : "default"} />
          <StatCard label="Unverified" value={counts.unknown ?? 0} hint="Not enough evidence to judge" icon={<CircleHelp />} />
        </div>
        <section aria-label="Services" className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
          {data.services.map((service) => <ServiceCard key={service.service} service={service} now={now} />)}
        </section>
        <div className="flex flex-wrap items-center gap-3">
          <Tabs value={filter} onValueChange={(value) => setFilter(value as StatusFilter)}>
            <TabsList aria-label="Feature filter">
              <TabsTrigger value="attention">Needs attention ({attention})</TabsTrigger>
              <TabsTrigger value="enabled">Enabled ({enabled})</TabsTrigger>
              <TabsTrigger value="all">All ({features.length})</TabsTrigger>
              <TabsTrigger value="disabled">Disabled ({counts.disabled ?? 0})</TabsTrigger>
            </TabsList>
          </Tabs>
          <Input className="max-w-xs" aria-label="Search features" placeholder="Search features or settings…"
            value={search} onChange={(event) => setSearch(event.target.value)} />
        </div>
        {visible.length === 0 && (
          <p className="rounded-lg border p-6 text-center text-sm text-muted-foreground">
            {filter === "attention" && !search ? "Nothing needs attention: every enabled feature is configured and working." : "No feature matches."}
          </p>
        )}
        {groupFeatures(visible).map(([group, items]) => (
          <section key={group} className="space-y-2" aria-label={group}>
            <h2 className="text-sm font-semibold text-muted-foreground">{group}</h2>
            <div className="overflow-x-auto rounded-lg border">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead className="w-[28%]">Feature</TableHead>
                    <TableHead className="w-20 text-center">Enabled</TableHead>
                    <TableHead className="w-24 text-center">Configured</TableHead>
                    <TableHead className="w-20 text-center">Working</TableHead>
                    <TableHead className="w-32">Status</TableHead>
                    <TableHead>Summary</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {items.map((feature) => (
                    <FeatureRows key={feature.id} feature={feature} open={open.has(feature.id)} onToggle={() => toggle(feature.id)} />
                  ))}
                </TableBody>
              </Table>
            </div>
          </section>
        ))}
        <p className="text-xs text-muted-foreground">
          Evidence covers pods that reported in the last hour; other replicas are not observed. Configuration detail per pod is under
          Platform settings → Environment. The public summary at <code>/v1/status</code> lists component states only.
        </p>
      </>}
    </div>
  );
}

function OverallBanner({ data, attention, now }: { data: StatusSnapshot; attention: number; now: number }) {
  const healthy = data.status === "operational";
  const Icon = healthy ? CheckCircle2 : data.status === "unknown" || data.status === "degraded" ? AlertTriangle : XCircle;
  const tone = healthy ? "border-success/40 bg-success/5" : data.status === "unknown" ? "border-border bg-muted/40" :
    data.status === "degraded" ? "border-warning/40 bg-warning/5" : "border-destructive/40 bg-destructive/5";
  const iconTone = healthy ? "text-success" : data.status === "degraded" ? "text-warning" : data.status === "unknown" ? "text-muted-foreground" : "text-destructive";
  return (
    <div className={`flex flex-wrap items-center gap-4 rounded-lg border p-4 ${tone}`} role="status">
      <Icon className={`h-8 w-8 shrink-0 ${iconTone}`} aria-hidden="true" />
      <div className="min-w-0 flex-1">
        <p className="text-lg font-semibold">
          {healthy ? "All systems operational" : `${STATUS_LABEL[data.status]} — ${attention} item${attention === 1 ? "" : "s"} need attention`}
        </p>
        <p className="text-sm text-muted-foreground">
          Environment <span className="font-medium text-foreground">{data.environment || "unknown"}</span> · checked {ago(data.generated_at, now)} · refreshes every 30 s
        </p>
      </div>
      <StatusBadge status={data.status} />
    </div>
  );
}

function ServiceCard({ service, now }: { service: StatusService; now: number }) {
  const probe = service.probe;
  return (
    <div className="space-y-2 rounded-lg border bg-card p-4">
      <div className="flex items-center justify-between gap-2">
        <p className="font-medium capitalize">{service.service}</p>
        <StatusBadge status={service.status} />
      </div>
      <p className="text-sm text-muted-foreground">{service.detail}</p>
      <dl className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs">
        <dt className="text-muted-foreground">Image</dt>
        <dd className="truncate font-mono" title={service.image_versions.join(", ")}>{service.image_versions.join(", ") || "unknown"}</dd>
        <dt className="text-muted-foreground">Pods</dt>
        <dd>{service.pods}{service.stale_pods ? ` (+${service.stale_pods} stale)` : ""}</dd>
        <dt className="text-muted-foreground">Last report</dt>
        <dd>{ago(service.last_report_at, now)}</dd>
        <dt className="text-muted-foreground">Probe</dt>
        <dd className="truncate" title={probe?.detail}>
          {!probe || probe.skipped ? <span className="text-muted-foreground">{probe?.detail ?? "none"}</span>
            : probe.ok ? <span className="text-success">ok · {probe.latency_ms} ms</span>
              : <span className="text-destructive">{probe.detail}</span>}
        </dd>
      </dl>
    </div>
  );
}

function FeatureRows({ feature, open, onToggle }: { feature: StatusFeature; open: boolean; onToggle: () => void }) {
  const disabled = feature.enabled === "no";
  const Chevron = open ? ChevronDown : ChevronRight;
  return (
    <Fragment>
      <TableRow className="cursor-pointer" onClick={onToggle} aria-expanded={open}>
        <TableCell>
          <div className="flex items-start gap-2">
            <Chevron className="mt-0.5 h-4 w-4 shrink-0 text-muted-foreground" aria-hidden="true" />
            <div className="min-w-0">
              <p className={`font-medium ${disabled ? "text-muted-foreground" : ""}`}>{feature.name}</p>
              <p className="text-xs text-muted-foreground">{feature.services.join(" · ")}</p>
            </div>
          </div>
        </TableCell>
        <TableCell className="text-center"><span className="inline-flex justify-center">
          {feature.enabled === "no" ? <MinusCircle className="h-4 w-4 text-muted-foreground" aria-label="No" /> : <TriCell value={feature.enabled} />}
        </span></TableCell>
        <TableCell className="text-center"><span className="inline-flex justify-center"><TriCell value={feature.configured} muted={disabled} /></span></TableCell>
        <TableCell className="text-center"><span className="inline-flex justify-center"><TriCell value={feature.correct} muted={disabled} /></span></TableCell>
        <TableCell><StatusBadge status={feature.status} /></TableCell>
        <TableCell className="max-w-md whitespace-normal text-sm text-muted-foreground">{feature.summary}</TableCell>
      </TableRow>
      {open && (
        <TableRow className="bg-muted/30 hover:bg-muted/30">
          <TableCell colSpan={6} className="whitespace-normal">
            <div className="space-y-3 py-1 pl-6">
              <p className="text-sm">{feature.description}</p>
              {feature.checks.length === 0 ? <p className="text-sm text-muted-foreground">No checks apply while it is switched off.</p> : (
                <ul className="space-y-1.5">
                  {feature.checks.map((check, index) => (
                    <li key={`${check.name}-${index}`} className="flex items-start gap-2 text-sm">
                      <CheckIcon level={check.level} />
                      <span className="font-medium">{check.name}</span>
                      <Badge variant="outline" className="text-[10px] text-muted-foreground">{check.kind === "config" ? "config" : "live"}</Badge>
                      <span className="break-all text-muted-foreground">{check.detail}</span>
                    </li>
                  ))}
                </ul>
              )}
              {feature.settings.length > 0 && (
                <div className="flex flex-wrap gap-1.5" aria-label="Settings read">
                  {feature.settings.map((name) => <code key={name} className="rounded bg-muted px-1.5 py-0.5 text-[11px]">{name}</code>)}
                </div>
              )}
            </div>
          </TableCell>
        </TableRow>
      )}
    </Fragment>
  );
}
