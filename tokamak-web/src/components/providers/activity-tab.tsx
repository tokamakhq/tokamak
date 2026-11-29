import { useState } from "react";
import { ToggleGroup, ToggleGroupItem } from "@tokamak/ui";
import { Panel } from "@tokamak/analytics";

import { byokService, type CredentialEvent, type ProviderCredential } from "@/services/byok-service";
import { useByokLoad } from "./byok-hooks";
import { eventPill, formatEventTime } from "./byok-model";
import { Callout, Pill } from "./byok-ui";
import { CredentialSourcePanel } from "./credential-source-panel";

const DAYS = [7, 30, 90] as const;
// Recent events come from each key's detail; a handful of keys is the norm,
// and the feed stops at this many so a large fleet does not fan out.
const EVENT_KEYS = 8;

/** The usage split by credential source, and the latest events across keys. */
export function ActivityTab({ orgId, canViewUsage, credentials, onOpenKey }: { orgId: number; canViewUsage: boolean; credentials: ProviderCredential[]; onOpenKey: (id: string) => void }) {
  const [days, setDays] = useState<number>(7);
  const ids = credentials.slice(0, EVENT_KEYS).map((c) => c.id);
  const events = useByokLoad(ids.length ? `events:${orgId}:${ids.join(",")}` : null, async () => {
    const details = await Promise.allSettled(ids.map((id) => byokService.getCredential(id)));
    const merged: (CredentialEvent & { credentialId: string; alias: string })[] = [];
    for (const d of details) {
      if (d.status === "fulfilled") for (const e of d.value.events) merged.push({ ...e, credentialId: d.value.id, alias: d.value.alias });
    }
    return merged.sort((a, b) => b.at.localeCompare(a.at)).slice(0, 20);
  });

  return (
    <>
      <div className="flex items-center justify-between gap-3">
        <p className="text-sm text-muted-foreground">Usage cost uses your internal price for requests your keys served and Tokamak list price for everything else. Only “Charged by Tokamak” reaches your credit.</p>
        <ToggleGroup type="single" variant="segmented" size="sm" className="shrink-0" value={String(days)} onValueChange={(v) => v && setDays(Number(v))} aria-label="Window">
          {DAYS.map((d) => <ToggleGroupItem key={d} value={String(d)}>{d} days</ToggleGroupItem>)}
        </ToggleGroup>
      </div>
      {canViewUsage ? (
        <CredentialSourcePanel orgId={orgId} days={days} />
      ) : (
        <Callout tone="info" title="Usage by credential source needs billing or admin access">
          Organization owners, admins and billing administrators can see what your keys served and what Tokamak charged.
        </Callout>
      )}
      <Panel title="Recent key events" description="Created, tested, rotated and auto-disabled, across your keys" data-testid="byok-recent-events">
        {events.loading && !events.data ? (
          <p role="status" className="text-sm text-muted-foreground">Loading events…</p>
        ) : !events.data?.length ? (
          <p className="text-sm text-muted-foreground">No key events yet.</p>
        ) : (
          events.data.map((e, i) => {
            const pill = eventPill(e.kind);
            return (
              <div key={`${e.credentialId}-${e.at}-${i}`} className="flex gap-3 border-b border-border py-2.5 last:border-b-0">
                <div className="w-24 shrink-0 text-xs text-muted-foreground">{formatEventTime(e.at)}</div>
                <div className="min-w-0">
                  <div className="flex flex-wrap items-center gap-2">
                    <Pill tone={pill.tone}>{pill.label}</Pill>
                    <button type="button" className="text-xs font-medium hover:underline" onClick={() => onOpenKey(e.credentialId)}>{e.alias}</button>
                  </div>
                  <p className="mt-1 text-xs text-muted-foreground">{e.detail}</p>
                </div>
              </div>
            );
          })
        )}
      </Panel>
    </>
  );
}
