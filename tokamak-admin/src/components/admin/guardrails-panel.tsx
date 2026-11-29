import { ShieldCheck } from "lucide-react";
import { Badge, Button, Label, Switch } from "@tokamak/ui";

import { useBillingResource, when } from "@/components/admin/billing/shared";
import type { PlatformOrganization } from "@/services/admin-service";
import {
  ENFORCEMENT_LABEL,
  GUARDRAIL_ACTIONS,
  guardrailAdminService,
  totalMatches,
  type GuardrailEnforcement,
} from "@/services/guardrail-admin-service";

// Guardrails, per organization, in the org side sheet. A platform admin
// switches the `guardrails` feature (the same switch as the Features tab) and
// sees counts only: the default policy's name and version, how many policies
// and per-key policies exist, 7-day matches by action and stage, and resolve
// errors. Rule definitions and matched content stay with the organization.
//
// Mirrors GET /v1/admin/organizations/:id/guardrails.

const nf = new Intl.NumberFormat();

const ACTION_CLASS: Record<string, string> = {
  block: "text-destructive",
  mask: "text-warning",
  cloak: "text-chart-7",
  flag: "text-info",
};

function Stat({ label, value, sub, tone }: { label: string; value: string; sub?: string; tone?: "destructive" }) {
  return (
    <div className="rounded-md border border-border p-3">
      <p className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground">{label}</p>
      <p className={`truncate text-lg font-semibold tabular-nums ${tone === "destructive" ? "text-destructive" : ""}`}>{value}</p>
      {sub && <p className="text-xs text-muted-foreground">{sub}</p>}
    </div>
  );
}

export function EnforcementBadge({ enforcement }: { enforcement: GuardrailEnforcement }) {
  const cls =
    enforcement === "enforce"
      ? "border-success/40 bg-success/10 text-success"
      : enforcement === "flag_only"
        ? "border-warning/40 bg-warning/10 text-warning"
        : "border-destructive/40 bg-destructive/10 text-destructive";
  return (
    <Badge variant="outline" className={`text-[11px] ${cls}`}>
      Platform: {ENFORCEMENT_LABEL[enforcement]}
    </Badge>
  );
}

export function GuardrailsPanel({
  org,
  enabled,
  busy,
  onToggleEnabled,
}: {
  org: PlatformOrganization;
  /** The resolved `guardrails` feature flag, as the Features tab reads it. */
  enabled: boolean;
  busy: boolean;
  onToggleEnabled: (enabled: boolean) => void;
}) {
  const [state, reload] = useBillingResource(() => guardrailAdminService.organization(org.id), [org.id, enabled]);
  const data = state.kind === "ready" ? state.data : null;
  const s = data?.summary;
  const stages = ["input", "output"];

  return (
    <div className="space-y-6" data-testid="guardrails-admin-panel">
      <section className="space-y-3">
        <div className="flex items-start justify-between gap-3">
          <div>
            <h3 className="flex items-center gap-2 text-sm font-semibold">
              <ShieldCheck className="size-4 text-muted-foreground" />
              Guardrails
            </h3>
            <p className="text-xs text-muted-foreground">
              Content policies that flag, mask, cloak or block PII and secrets on this organization&rsquo;s requests. Its
              owners and admins write the policies in the customer app.
            </p>
          </div>
          {data && <EnforcementBadge enforcement={data.enforcement} />}
        </div>

        <div className="flex items-start justify-between gap-4 rounded-md border border-border p-3">
          <div>
            <Label htmlFor="guardrails-enabled" className="text-sm">
              Guardrails enabled
            </Label>
            <p className="text-xs text-muted-foreground">
              Feature flag <code>guardrails</code>. Off by default; while off, requests are forwarded unchanged and the
              organization&rsquo;s policies are kept but not applied.
            </p>
          </div>
          <Switch
            id="guardrails-enabled"
            checked={enabled}
            disabled={busy}
            onCheckedChange={(v) => onToggleEnabled(v)}
            aria-label={`Guardrails for ${org.name}`}
          />
        </div>

        {state.kind === "loading" && <p className="text-sm text-muted-foreground">Loading guardrail summary…</p>}
        {(state.kind === "error" || state.kind === "not-configured") && (
          <div className="flex items-center justify-between gap-3 rounded-md border border-destructive/40 bg-destructive/10 p-3">
            <p className="text-xs text-destructive">
              Could not load the guardrail summary: {state.kind === "error" ? state.message : (state.detail ?? "service unavailable")}
            </p>
            <Button variant="outline" size="xs" onClick={reload}>
              Retry
            </Button>
          </div>
        )}

        {s && (
          <>
            <div className="grid grid-cols-2 gap-3 md:grid-cols-4" data-testid="guardrails-stats">
              <Stat
                label="Default policy"
                value={s.default_policy || "None"}
                sub={s.default_policy ? `v${s.default_version}` : "keys are not screened"}
              />
              <Stat
                label="Policies"
                value={nf.format(s.policies)}
                sub={s.disabled_policies ? `${s.disabled_policies} disabled` : "none disabled"}
              />
              <Stat label="Keys with own policy" value={nf.format(s.bound_keys)} />
              <Stat
                label="Resolve errors"
                value={nf.format(s.resolve_errors)}
                sub={`failure mode: ${s.fail_mode || "open"}`}
                tone={s.resolve_errors ? "destructive" : undefined}
              />
            </div>

            <div className="rounded-md border border-border p-3">
              <p className="mb-2 text-sm font-medium">
                Matches · 7 days <span className="font-normal text-muted-foreground">({nf.format(totalMatches(s.by_action))})</span>
              </p>
              <table className="w-full text-sm">
                <thead>
                  <tr className="text-left text-[11px] uppercase tracking-wide text-muted-foreground">
                    <th className="py-1 font-medium">Stage</th>
                    {GUARDRAIL_ACTIONS.map((a) => (
                      <th key={a} className="py-1 text-right font-medium">
                        {a}
                      </th>
                    ))}
                  </tr>
                </thead>
                <tbody className="tabular-nums">
                  {stages.map((st) => (
                    <tr key={st} className="border-t border-border">
                      <td className="py-1.5 capitalize">{st}</td>
                      {GUARDRAIL_ACTIONS.map((a) => (
                        <td key={a} className="py-1.5 text-right">
                          {nf.format(s.by_stage[st]?.[a] ?? 0)}
                        </td>
                      ))}
                    </tr>
                  ))}
                  <tr className="border-t border-border font-medium">
                    <td className="py-1.5">All</td>
                    {GUARDRAIL_ACTIONS.map((a) => (
                      <td key={a} className={`py-1.5 text-right ${s.by_action[a] ? ACTION_CLASS[a] : ""}`}>
                        {nf.format(s.by_action[a] ?? 0)}
                      </td>
                    ))}
                  </tr>
                </tbody>
              </table>
            </div>

            <dl className="grid grid-cols-[10rem_1fr] gap-x-4 gap-y-2 rounded-md border border-border p-3 text-sm">
              <dt className="text-muted-foreground">Last change</dt>
              <dd>
                {s.last_change_at ? `${when(s.last_change_at)}${s.last_change_by ? ` · ${s.last_change_by}` : ""}` : "—"}
              </dd>
              <dt className="text-muted-foreground">Counts only</dt>
              <dd className="text-muted-foreground">
                Rule definitions and matched content are visible only to the organization&rsquo;s owners and admins.
              </dd>
            </dl>
          </>
        )}
      </section>
    </div>
  );
}
