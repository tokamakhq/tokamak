import { useState } from "react";
import { GitBranch } from "lucide-react";
import { toast } from "@tokamak/ui";
import { Panel } from "@tokamak/analytics";

import { byokService, type ByokSettings, type Precedence } from "@/services/byok-service";
import { errorMessage } from "./byok-hooks";
import { PRECEDENCE_OPTIONS } from "./byok-model";
import { Callout, Pill, RadioCard } from "./byok-ui";

/**
 * What happens when the organization's key cannot serve a request. The
 * choice is org-wide (PUT settings); the platform's own switch and fee are
 * shown next to it because they bound what the choice can do.
 */
export function RoutingCard({ settings, onChanged, detailed }: { settings: ByokSettings; onChanged: () => void; detailed?: boolean }) {
  const [saving, setSaving] = useState<Precedence | null>(null);
  const choose = async (precedence: Precedence) => {
    if (precedence === settings.precedence || saving) return;
    setSaving(precedence);
    try {
      await byokService.setPrecedence(precedence);
      toast.success(`Routing set to ${PRECEDENCE_OPTIONS.find((o) => o.value === precedence)?.title ?? precedence}`);
      onChanged();
    } catch (err) {
      toast.error(errorMessage(err, "Routing could not be changed."));
    } finally {
      setSaving(null);
    }
  };
  const current = saving ?? settings.precedence;
  return (
    <div className="space-y-4">
      <Panel
        data-testid="byok-routing"
        title={<span className="inline-flex items-center gap-1.5"><GitBranch className="size-4" aria-hidden />Routing</span>}
        description="What happens when your key can't serve a request"
      >
        <div className="grid grid-cols-1 gap-3 md:grid-cols-3" role="radiogroup" aria-label="Routing">
          {PRECEDENCE_OPTIONS.map((option) => (
            <RadioCard
              key={option.value}
              name="byok-precedence"
              value={option.value}
              checked={current === option.value}
              disabled={saving !== null}
              onSelect={(v) => void choose(v as Precedence)}
              title={option.title}
              badge={settings.precedence === option.value ? <Pill tone="primary">Current</Pill> : undefined}
              description={option.value === "org_first" && !settings.allow_fallback ? "Tokamak fallback is switched off for this organization, so this behaves like Your key only." : option.description}
              data-testid={`byok-precedence-${option.value}`}
            />
          ))}
        </div>
      </Panel>
      {detailed && (
        <>
          <dl className="grid grid-cols-1 gap-3 sm:grid-cols-2" data-testid="byok-platform-settings">
            <div className="rounded-xl border border-border bg-card p-4">
              <dt className="text-xs font-medium uppercase tracking-wide text-muted-foreground">Platform fee</dt>
              <dd className="mt-2 text-2xl font-semibold tabular-nums leading-none">{(settings.fee_bps / 100).toLocaleString("en-US")}%</dd>
              <dd className="mt-1.5 text-xs text-muted-foreground">of list value on requests your keys serve · set by Tokamak</dd>
            </div>
            <div className="rounded-xl border border-border bg-card p-4">
              <dt className="text-xs font-medium uppercase tracking-wide text-muted-foreground">Fallback to Tokamak</dt>
              <dd className="mt-2 text-2xl font-semibold leading-none">{settings.allow_fallback ? "Allowed" : "Off"}</dd>
              <dd className="mt-1.5 text-xs text-muted-foreground">
                {settings.allow_fallback ? "A failed key retries once on Tokamak capacity, charged at list price." : "Tokamak has switched fallback off for this organization: a failed key returns 503."}
              </dd>
            </div>
          </dl>
          <Callout tone="info" title="Fallback is charged to your Tokamak credit">
            A request your key cannot serve is retried on Tokamak capacity at list price and tagged “fallback” in analytics. Choose <b>Your key only</b> to never be charged for fallback.
          </Callout>
        </>
      )}
    </div>
  );
}
