import { useState } from "react";
import { DatabaseZap } from "lucide-react";
import { Badge, Button, Label, Switch, toast } from "@tokamak/ui";

import { useBillingResource, when } from "@/components/admin/billing/shared";
import type { PlatformOrganization } from "@/services/admin-service";
import {
  CAPTURE_MODE_LABEL,
  captureAdminService,
  formatBytes,
  type CaptureMode,
  type CaptureSettingsPatch,
} from "@/services/capture-admin-service";

// Data capture, per organization, in the org side sheet. A platform admin
// switches the `data_capture` feature (same switch as the Features tab) and can
// set the mode and retention; the organization's own admins choose the rest —
// destination bucket, images, opt-out, default tags — in the customer app.
// The console shows counts only: record bodies are the organization's.
//
// Mirrors GET /v1/admin/organizations/:id/capture
// (tokamak-services/docs/reference/data-capture.md § Controls).

function errText(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

const MODES: CaptureMode[] = ["off", "metadata_only", "full"];

function Stat({ label, value, sub }: { label: string; value: string; sub?: string }) {
  return (
    <div className="rounded-md border border-border p-3">
      <p className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground">{label}</p>
      <p className="text-lg font-semibold tabular-nums">{value}</p>
      {sub && <p className="text-xs text-muted-foreground">{sub}</p>}
    </div>
  );
}

export function CapturePanel({
  org,
  enabled,
  busy: flagBusy,
  onToggleEnabled,
}: {
  org: PlatformOrganization;
  /** The resolved `data_capture` feature flag, as the Features tab reads it. */
  enabled: boolean;
  busy: boolean;
  onToggleEnabled: (enabled: boolean) => void;
}) {
  const [state, reload] = useBillingResource(() => captureAdminService.get(org.id), [org.id, enabled]);
  const [saving, setSaving] = useState(false);
  const save = async (patch: CaptureSettingsPatch, ok: string) => {
    setSaving(true);
    try {
      await captureAdminService.updateSettings(org.id, patch);
      toast.success(ok);
      reload();
    } catch (e) {
      toast.error(errText(e));
    } finally {
      setSaving(false);
    }
  };
  const busy = flagBusy || saving;
  const data = state.kind === "ready" ? state.data : null;
  const settings = data?.settings;

  return (
    <div className="space-y-6" data-testid="capture-admin-panel">
      <section className="space-y-3">
        <div>
          <h3 className="flex items-center gap-2 text-sm font-semibold">
            <DatabaseZap className="size-4 text-muted-foreground" />
            Data capture
          </h3>
          <p className="text-xs text-muted-foreground">
            Records every inference request and its reassembled response for search and training, into the platform
            bucket or the organization&rsquo;s own S3. Members see a notice at <code>tokamak launch</code>.
          </p>
        </div>

        <div className="flex items-start justify-between gap-4 rounded-md border border-border p-3">
          <div>
            <Label htmlFor="capture-enabled" className="text-sm">
              Data capture enabled
            </Label>
            <p className="text-xs text-muted-foreground">
              Feature flag <code>data_capture</code>. Turning it on starts in <b>metadata only</b>; switching it off stops
              new records within 30 s and keeps stored data until its retention.
            </p>
          </div>
          <Switch
            id="capture-enabled"
            checked={enabled}
            disabled={flagBusy}
            onCheckedChange={(v) => onToggleEnabled(v)}
            aria-label={`Data capture for ${org.name}`}
          />
        </div>

        {state.kind === "loading" && <p className="text-sm text-muted-foreground">Loading capture settings…</p>}
        {(state.kind === "error" || state.kind === "not-configured") && (
          <div className="flex items-center justify-between gap-3 rounded-md border border-destructive/40 bg-destructive/10 p-3">
            <p className="text-xs text-destructive">
              Could not load capture settings: {state.kind === "error" ? state.message : (state.detail ?? "service unavailable")}
            </p>
            <Button variant="outline" size="xs" onClick={reload}>
              Retry
            </Button>
          </div>
        )}
        {data && !data.available && (
          <p className="rounded-md border border-border bg-muted p-3 text-xs text-muted-foreground">
            Capture is disabled on this deployment (<code>CAPTURE_ENABLED=false</code>).
          </p>
        )}

        {data && settings && (
          <>
            <div className="rounded-md border border-border p-3">
              <p className="text-sm font-medium">What is recorded</p>
              <p className="mb-2 text-xs text-muted-foreground">
                Full keeps every message, tool call and thinking block; metadata only keeps identity, model, tags,
                tokens and timing.
              </p>
              <div className="flex gap-2" role="radiogroup" aria-label="Capture mode">
                {MODES.map((m) => (
                  <Button
                    key={m}
                    size="sm"
                    variant={settings.mode === m ? "default" : "outline"}
                    disabled={busy || !enabled}
                    aria-pressed={settings.mode === m}
                    onClick={() => void save({ mode: m }, `Capture mode ${CAPTURE_MODE_LABEL[m]} for “${org.name}”`)}
                  >
                    {CAPTURE_MODE_LABEL[m]}
                  </Button>
                ))}
              </div>
            </div>

            <div className="grid grid-cols-2 gap-3 md:grid-cols-4" data-testid="capture-stats">
              <Stat label="Records 24 h" value={data.stats.records_24h.toLocaleString()} />
              <Stat label="Staged" value={data.stats.staged.toLocaleString()} sub={`oldest ${data.stats.oldest_staged_seconds}s`} />
              <Stat label="Dropped" value={data.stats.dropped.toLocaleString()} sub="queue full / budget" />
              <Stat
                label="Dead letters"
                value={data.stats.dead_letters.toLocaleString()}
                sub={data.stats.last_dead_letter_error ? data.stats.last_dead_letter_error.slice(0, 60) : undefined}
              />
            </div>

            <dl className="grid grid-cols-[10rem_1fr] gap-x-4 gap-y-2 rounded-md border border-border p-3 text-sm">
              <dt className="text-muted-foreground">Destination</dt>
              <dd>
                {data.destination_kind === "org" && data.destination ? (
                  <span>
                    Organization bucket · <code>{data.destination.bucket}</code>{" "}
                    {data.destination.verified_at ? (
                      <Badge variant="outline">verified {when(data.destination.verified_at)}</Badge>
                    ) : (
                      <Badge variant="destructive">unverified</Badge>
                    )}
                  </span>
                ) : data.platform_bucket ? (
                  <span>
                    Platform bucket · <code>s3://{data.platform_bucket.bucket}/{data.platform_bucket.prefix}/org={org.id}/</code>
                  </span>
                ) : (
                  <span className="text-destructive">No platform bucket configured — the organization must add its own</span>
                )}
              </dd>
              <dt className="text-muted-foreground">Stored · 7 days</dt>
              <dd>
                {formatBytes(data.stats.stored_bytes_7d)} · {data.stats.records_7d.toLocaleString()} records
                {data.platform_bucket && data.destination_kind === "platform" && (
                  <span className="text-muted-foreground"> · quota {formatBytes(data.platform_bucket.quota_bytes)}</span>
                )}
              </dd>
              <dt className="text-muted-foreground">Retention</dt>
              <dd>{settings.retention_days} days</dd>
              <dt className="text-muted-foreground">Member opt-out</dt>
              <dd>{settings.member_opt_out_allowed ? "Allowed (--no-capture)" : "Not allowed"}</dd>
              <dt className="text-muted-foreground">Counts only</dt>
              <dd className="text-muted-foreground">
                The console never opens record bodies; browsing is the organization admins&rsquo;.
              </dd>
            </dl>
          </>
        )}
      </section>
    </div>
  );
}
