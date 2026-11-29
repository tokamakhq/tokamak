import { useMemo, useState } from "react";
import { Link } from "@tanstack/react-router";
import { ShieldCheck } from "lucide-react";
import {
  Alert,
  AlertDescription,
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  AlertTitle,
  Badge,
  Button,
  Empty,
  EmptyDescription,
  EmptyHeader,
  EmptyMedia,
  EmptyTitle,
  PageHeader,
  Skeleton,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  ToggleGroup,
  ToggleGroupItem,
  toast,
} from "@tokamak/ui";

import { useBillingResource, when } from "@/components/admin/billing/shared";
import { platformOrganizationsService } from "@/services/admin-service";
import {
  ENFORCEMENT_LABEL,
  GUARDRAIL_ACTIONS,
  guardrailAdminService,
  overviewRows,
  type GuardrailEnforcement,
  type GuardrailPlatformOverview,
} from "@/services/guardrail-admin-service";

// Platform → Guardrails: the one platform-wide lever for incidents (Enforce /
// Flag only / Off, confirmed before it applies), the detection ruleset this
// deployment runs, and every organization using the feature — counts only.
// A row opens that organization's side panel on its Guardrails tab.
//
// Reads GET /v1/admin/guardrails/organizations; writes PUT /v1/admin/guardrails/platform.

const nf = new Intl.NumberFormat();

const EFFECT: Record<GuardrailEnforcement, string> = {
  enforce: "Every organization's policies apply as written: blocks refuse, masks and cloaks rewrite the request.",
  flag_only:
    "Blocks, masks and cloaks are recorded as flags and requests go to providers unchanged, including any PII and secrets they contain.",
  off: "No screening runs and nothing is recorded. Requests go to providers unchanged, including any PII and secrets they contain.",
};

export function GuardrailsOverviewPage() {
  const [state, reload] = useBillingResource(
    () =>
      Promise.all([guardrailAdminService.overview(), platformOrganizationsService.list(true).then((r) => r.data ?? [])]).then(
        ([overview, orgs]) => ({ overview, orgs }),
      ),
    [],
  );
  const data = state.kind === "ready" ? state.data : null;
  const loading = state.kind === "loading";
  const rows = useMemo(() => (data ? overviewRows(data.overview.organizations, data.orgs) : []), [data]);
  const featureOn = rows.filter((r) => r.feature_enabled).length;

  return (
    <div className="space-y-6" data-testid="guardrails-admin-overview">
      <PageHeader
        as="h1"
        title="Guardrails"
        description="Content policies run inside core for every organization that has the feature switched on. Organizations write their own policies; the console sees counts only."
      />

      {(state.kind === "error" || state.kind === "not-configured") && (
        <Alert variant="destructive">
          <AlertTitle>Could not load guardrails</AlertTitle>
          <AlertDescription className="flex flex-wrap items-center gap-3">
            {state.kind === "error" ? state.message : (state.detail ?? "Service unavailable")}
            <Button variant="outline" size="xs" onClick={reload}>
              Retry
            </Button>
          </AlertDescription>
        </Alert>
      )}

      <div className="grid gap-4 lg:grid-cols-[minmax(0,1fr)_minmax(0,24rem)]">
        <EnforcementCard overview={data?.overview ?? null} featureOn={featureOn} loading={loading} onSaved={reload} />
        <RulesetCard overview={data?.overview ?? null} loading={loading} />
      </div>

      <div className="overflow-x-auto rounded-lg border border-border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Organization</TableHead>
              <TableHead>Feature</TableHead>
              <TableHead>Default policy</TableHead>
              <TableHead className="text-right">Own-policy keys</TableHead>
              {GUARDRAIL_ACTIONS.map((a) => (
                <TableHead key={a} className="text-right capitalize">
                  {a} 7d
                </TableHead>
              ))}
              <TableHead>Failure mode</TableHead>
              <TableHead className="text-right">Errors</TableHead>
              <TableHead>
                <span className="sr-only">Open</span>
              </TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {loading &&
              Array.from({ length: 3 }, (_, i) => (
                <TableRow key={`s-${i}`}>
                  {Array.from({ length: 11 }, (_, j) => (
                    <TableCell key={j}>
                      <Skeleton className="h-4 w-12" />
                    </TableCell>
                  ))}
                </TableRow>
              ))}
            {rows.map((o) => {
              const idle = !o.feature_enabled && o.policies === 0;
              return (
                <TableRow key={o.organization_id}>
                  <TableCell className="font-medium">{o.name}</TableCell>
                  <TableCell>
                    {o.feature_enabled ? (
                      <Badge variant="outline" className="border-success/40 bg-success/10 text-[11px] text-success">
                        On
                      </Badge>
                    ) : (
                      <Badge variant="outline" className="text-[11px] text-muted-foreground">
                        Off
                      </Badge>
                    )}
                  </TableCell>
                  <TableCell className="font-mono text-xs">
                    {o.default_policy ? (
                      `${o.default_policy} · v${o.default_version}`
                    ) : (
                      <span className="font-sans text-muted-foreground">{idle ? "—" : "No default yet"}</span>
                    )}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">{idle ? "—" : nf.format(o.bound_keys)}</TableCell>
                  {GUARDRAIL_ACTIONS.map((a) => (
                    <TableCell key={a} className="text-right tabular-nums">
                      {idle ? "—" : nf.format(o.by_action[a] ?? 0)}
                    </TableCell>
                  ))}
                  <TableCell className="capitalize">{idle ? "—" : o.fail_mode || "open"}</TableCell>
                  <TableCell className={`text-right tabular-nums ${o.resolve_errors ? "text-destructive" : ""}`}>
                    {idle ? "—" : nf.format(o.resolve_errors)}
                  </TableCell>
                  <TableCell className="text-right">
                    <Link
                      to="/organizations"
                      search={{ org: o.organization_id, tab: "guardrails" }}
                      className="text-sm font-medium text-primary hover:underline"
                      aria-label={`Open guardrails for ${o.name}`}
                    >
                      Open
                    </Link>
                  </TableCell>
                </TableRow>
              );
            })}
            {data && rows.length === 0 && (
              <TableRow>
                <TableCell colSpan={11} className="p-0">
                  <Empty className="border-0">
                    <EmptyHeader>
                      <EmptyMedia variant="icon">
                        <ShieldCheck />
                      </EmptyMedia>
                      <EmptyTitle>No organization uses guardrails yet</EmptyTitle>
                      <EmptyDescription>
                        Turn on the Guardrails feature for an organization from its panel on the Organizations page.
                      </EmptyDescription>
                    </EmptyHeader>
                  </Empty>
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      </div>
      <p className="text-xs text-muted-foreground">
        Rule definitions and matched content are visible only to the organization&rsquo;s owners and admins. Matches
        are never billing evidence.
      </p>
    </div>
  );
}

function EnforcementCard({
  overview,
  featureOn,
  loading,
  onSaved,
}: {
  overview: GuardrailPlatformOverview | null;
  featureOn: number;
  loading: boolean;
  onSaved: () => void;
}) {
  const current = overview?.platform.enforcement;
  const [pending, setPending] = useState<GuardrailEnforcement | null>(null);
  const [saving, setSaving] = useState(false);

  const apply = async (next: GuardrailEnforcement) => {
    setSaving(true);
    try {
      await guardrailAdminService.setEnforcement(next);
      toast.success(`Guardrail enforcement: ${ENFORCEMENT_LABEL[next]}`);
      setPending(null);
      onSaved();
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <section className="space-y-3 rounded-lg border border-border p-4">
      <div>
        <h2 className="text-sm font-semibold">Platform enforcement</h2>
        <p className="text-xs text-muted-foreground">One lever for every organization, for incidents. The change is audited.</p>
      </div>
      {loading || !current ? (
        <Skeleton className="h-8 w-64" />
      ) : (
        <ToggleGroup
          type="single"
          variant="segmented"
          size="sm"
          value={current}
          disabled={saving}
          onValueChange={(v) => v && v !== current && setPending(v as GuardrailEnforcement)}
          aria-label="Platform enforcement"
        >
          {(Object.keys(ENFORCEMENT_LABEL) as GuardrailEnforcement[]).map((e) => (
            <ToggleGroupItem key={e} value={e}>
              {ENFORCEMENT_LABEL[e]}
            </ToggleGroupItem>
          ))}
        </ToggleGroup>
      )}
      {current && <p className="text-xs text-muted-foreground">{EFFECT[current]}</p>}
      {overview?.platform.updated_at && (
        <p className="text-xs text-muted-foreground">
          Last changed {when(overview.platform.updated_at)}
          {overview.platform.updated_by ? ` by ${overview.platform.updated_by}` : ""}
        </p>
      )}

      <AlertDialog open={pending !== null} onOpenChange={(o) => !o && setPending(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>
              {pending === "enforce" ? "Restore enforcement for every organization?" : `Switch every organization to ${pending ? ENFORCEMENT_LABEL[pending] : ""}?`}
            </AlertDialogTitle>
            <AlertDialogDescription>
              {featureOn} {featureOn === 1 ? "organization has" : "organizations have"} guardrails on. From the next request onward:{" "}
              {pending ? EFFECT[pending].charAt(0).toLowerCase() + EFFECT[pending].slice(1) : ""}
            </AlertDialogDescription>
          </AlertDialogHeader>
          {pending && pending !== "enforce" && (
            <div className="rounded-md border border-warning/40 bg-warning/10 p-3 text-sm">
              <span className="font-semibold">Use during incidents.</span>{" "}
              <span className="text-muted-foreground">Organization admins see a banner while this is active. The change is audited.</span>
            </div>
          )}
          <AlertDialogFooter>
            <AlertDialogCancel disabled={saving}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={saving}
              onClick={(e) => {
                e.preventDefault();
                if (pending) void apply(pending);
              }}
            >
              {saving ? "Saving…" : pending === "enforce" ? "Restore enforcement" : `Switch to ${pending ? ENFORCEMENT_LABEL[pending] : ""}`}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </section>
  );
}

function RulesetCard({ overview, loading }: { overview: GuardrailPlatformOverview | null; loading: boolean }) {
  return (
    <section className="space-y-2 rounded-lg border border-border p-4">
      <h2 className="text-sm font-semibold">Detection ruleset</h2>
      {loading || !overview ? (
        <Skeleton className="h-16 w-full" />
      ) : (
        <dl className="grid grid-cols-[9rem_1fr] gap-x-3 gap-y-1.5 text-sm">
          <dt className="text-muted-foreground">Version</dt>
          <dd className="font-mono text-xs">{overview.ruleset_version || "—"}</dd>
          <dt className="text-muted-foreground">Secret rules</dt>
          <dd className="tabular-nums">{nf.format(overview.secret_rules)}</dd>
          <dt className="text-muted-foreground">PII entities</dt>
          <dd className="tabular-nums">{nf.format(overview.entities)}</dd>
          <dt className="text-muted-foreground">Cloak</dt>
          <dd>{overview.cloak_available ? "Available" : <span className="text-warning">Not configured — cloak rules mask</span>}</dd>
          <dt className="text-muted-foreground">Events dropped</dt>
          <dd className={`tabular-nums ${overview.events_dropped ? "text-warning" : ""}`}>{nf.format(overview.events_dropped)}</dd>
          <dt className="text-muted-foreground">Resolve errors</dt>
          <dd className={`tabular-nums ${overview.resolve_errors ? "text-destructive" : ""}`}>{nf.format(overview.resolve_errors)}</dd>
        </dl>
      )}
    </section>
  );
}
