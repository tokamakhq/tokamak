import { useState, type ReactNode } from "react";
import { Link } from "@tanstack/react-router";
import { Button, Input, PageHeader, StatCard, Switch, ToggleGroup, ToggleGroupItem, toast } from "@tokamak/ui";
import { EmptyState, ErrorBanner, Panel, formatCompact, formatRelative } from "@tokamak/analytics";

import { LoweredAgentsPanel } from "@/components/agents/agent-capture";
import { useLoaded } from "@/components/people/people-data";
import { OrganizationSettingsTabs } from "@/components/workspace/organization-settings-tabs";
import {
  CAPTURE_MODE_LABEL,
  captureService,
  type CaptureDestination,
  type CaptureImages,
  type CaptureMode,
  type CaptureOverview,
  type CaptureSettings,
  type CaptureSettingsPatch,
} from "@/services/capture-service";
import { errorMessage, useCaptureAccess } from "./capture-access";
import { DestinationCard } from "./capture-destination-card";
import { formatBytes } from "./capture-model";
import { PurgeDialog } from "./capture-purge-dialog";
import { Choice, Pill, TagInput } from "./capture-ui";

// Organization settings → Data capture (/admin/organization/data-capture),
// for the organization's owners and administrators (org.admin). The platform
// operator switches the `data_capture` feature itself on in the console;
// here the organization chooses what is recorded, where it goes and for how
// long, and sees the pipeline's health. Every change is audit-logged by the
// server. Contract: GET/PUT /v1/admin/active-org/capture-settings and
// …/capture-destination[/verify].

const MODES: { value: CaptureMode; body: string }[] = [
  { value: "off", body: "Nothing recorded. Existing data follows retention." },
  { value: "metadata_only", body: "Identity, model, tags, tokens, cost, timing, status. No prompts or responses." },
  { value: "full", body: "Every message, tool definition, tool call, thinking block and the reassembled response." },
];

const MAX_RETENTION = 730;

export function CaptureSettingsPage() {
  const access = useCaptureAccess();
  const overview = useLoaded(() => captureService.getOverview(), [access.orgId], Boolean(access.orgId) && access.isAdmin);
  // Writes answer the new settings/destination; they patch the loaded
  // overview in place so a toggle does not refetch the counters.
  // Keyed by the load it patched, so a reload's answer supersedes it.
  const [patch, setPatch] = useState<{ base: CaptureOverview; value: CaptureOverview } | null>(null);
  const ov = patch && patch.base === overview.data ? patch.value : overview.data;
  const setPatched = (value: CaptureOverview) => overview.data && setPatch({ base: overview.data, value });

  const mode = ov?.feature_enabled ? ov.settings.mode : "off";
  return (
    <div className="space-y-6">
      <PageHeader
        as="h1"
        title="Data capture"
        description={`Record requests and responses sent through Tokamak for search and training. Enabled for ${access.orgName ?? "this organization"} by the platform operator; you choose what is kept and where.`}
        actions={ov ? <Pill tone={mode === "off" ? "muted" : "destructive"}>{mode === "off" ? "Not recording" : `Recording · ${CAPTURE_MODE_LABEL[mode].toLowerCase()}`}</Pill> : undefined}
      />
      <OrganizationSettingsTabs active="data-capture" />
      {access.rbacError ? <ErrorBanner message="Could not load your permissions." onRetry={access.retryRbac} /> : null}
      {!access.ready ? (
        <p role="status" className="text-sm text-muted-foreground">Checking access…</p>
      ) : !access.isAdmin ? (
        <EmptyState title="Data capture is managed by administrators" description="This organization's owners and administrators choose what is recorded." />
      ) : overview.error ? (
        <ErrorBanner message={`Could not load capture settings: ${overview.error}`} onRetry={overview.reload} />
      ) : !ov ? (
        <p role="status" className="text-sm text-muted-foreground">Loading capture settings…</p>
      ) : !ov.feature_enabled ? (
        <EmptyState title="Enabled by the platform operator" description="Data capture records the requests and responses your organization sends through Tokamak. It is off until a platform administrator switches it on for this organization; nothing is recorded meanwhile." />
      ) : (
        <SettingsBody
          overview={ov}
          orgId={access.orgId}
          onSettings={(settings) => setPatched({ ...ov, settings })}
          onDestination={(destination) => setPatched({ ...ov, destination, destination_kind: destination ? "org" : "platform" })}
          reload={overview.reload}
        />
      )}
    </div>
  );
}

function SettingsBody({ overview, orgId, onSettings, onDestination, reload }: {
  overview: CaptureOverview;
  orgId: number | undefined;
  onSettings: (s: CaptureSettings) => void;
  onDestination: (d: CaptureDestination | null) => void;
  reload: () => void;
}) {
  const [purging, setPurging] = useState(false);
  const disabled = !overview.available;
  return (
    <>
      {disabled ? <ErrorBanner message="Capture is not available on this deployment (the operator has not enabled the capture pipeline). Settings are shown read-only." /> : null}
      <Stats overview={overview} disabled={disabled} reload={reload} />
      <div className="grid gap-4 xl:grid-cols-[minmax(0,1fr)_24rem]">
        <RecordingCard key={`${overview.settings.retention_days}:${(overview.settings.default_tags ?? []).join(",")}`} settings={overview.settings} disabled={disabled} onSaved={onSettings} />
        <div className="space-y-4">
          <DestinationCard overview={overview} orgId={orgId} disabled={disabled} onChanged={onDestination} />
          <Panel title="Purge" description="Delete captured records, objects and prompt blocks in a date range. Audit-logged." className="border-destructive/30">
            <Button variant="outline" size="sm" className="text-destructive" onClick={() => setPurging(true)} disabled={disabled}>Purge data…</Button>
          </Panel>
        </div>
      </div>
      <LoweredAgentsPanel orgId={orgId} orgMode={overview.settings.mode} />
      <p className="text-xs text-muted-foreground">
        Browse what was recorded in <Link to="/insights/captures" className="text-primary hover:underline">Insights → Captured data</Link>.
      </p>
      <PurgeDialog open={purging} onOpenChange={setPurging} onPurged={reload} />
    </>
  );
}

function Stats({ overview, disabled, reload }: { overview: CaptureOverview; disabled: boolean; reload: () => void }) {
  const s = overview.stats;
  const [retrying, setRetrying] = useState(false);
  const retry = async () => {
    setRetrying(true);
    try {
      const n = await captureService.retryDeadLetters();
      toast.success(`Requeued ${n.toLocaleString("en-US")} dead letters`);
      reload();
    } catch (err) {
      toast.error(errorMessage(err, "The dead letters could not be requeued."));
    } finally {
      setRetrying(false);
    }
  };
  return (
    <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <StatCard label="Captured · 7 days" value={formatCompact(s.records_7d)} hint={`records · ${formatBytes(s.stored_bytes_7d)} stored`} />
      <StatCard label="Staged now" value={formatCompact(s.staged)} hint={s.staged ? `oldest ${s.oldest_staged_seconds} s${s.last_upload_at ? ` · last upload ${formatRelative(s.last_upload_at)}` : ""}` : s.last_upload_at ? `outbox empty · last upload ${formatRelative(s.last_upload_at)}` : "outbox empty"} />
      <StatCard label="Dropped" value={formatCompact(s.dropped)} hint="queue full or memory budget; the request was still served" tone={s.dropped ? "warning" : "default"} />
      <StatCard
        label="Dead letters"
        value={<span className={s.dead_letters ? "text-destructive" : undefined}>{formatCompact(s.dead_letters)}</span>}
        hint={
          s.dead_letters ? (
            <span className="flex flex-wrap items-center gap-1">
              <span className="truncate" title={s.last_dead_letter_error ?? undefined}>{s.last_dead_letter_error?.slice(0, 48) || "upload failed"}</span>
              <button type="button" className="cursor-pointer font-medium text-primary hover:underline disabled:opacity-50" disabled={disabled || retrying} onClick={() => void retry()}>{retrying ? "Retrying…" : "Retry"}</button>
            </span>
          ) : "every staged record uploaded"
        }
      />
    </div>
  );
}

function ToggleRow({ title, body, checked, disabled, onChange }: { title: string; body: ReactNode; checked: boolean; disabled: boolean; onChange: (v: boolean) => void }) {
  return (
    <div className="flex items-start justify-between gap-4 rounded-lg border border-border px-4 py-3">
      <div className="min-w-0">
        <p className="text-sm font-medium">{title}</p>
        <p className="mt-0.5 text-xs text-muted-foreground">{body}</p>
      </div>
      <Switch checked={checked} disabled={disabled} onCheckedChange={onChange} aria-label={title} />
    </div>
  );
}

const code = (s: string) => <code className="font-mono">{s}</code>;

function RecordingCard({ settings, disabled, onSaved }: { settings: CaptureSettings; disabled: boolean; onSaved: (s: CaptureSettings) => void }) {
  const [busy, setBusy] = useState(false);
  // Drafts; the parent remounts this card when the saved values change.
  const [tags, setTags] = useState(settings.default_tags ?? []);
  const [retention, setRetention] = useState(String(settings.retention_days));
  const retentionN = Number(retention);
  const retentionValid = Number.isInteger(retentionN) && retentionN >= 1 && retentionN <= MAX_RETENTION;
  const tagsDirty = tags.join(",") !== (settings.default_tags ?? []).join(",");
  const retentionDirty = retentionValid && retentionN !== settings.retention_days;

  const save = async (patch: CaptureSettingsPatch, done?: string) => {
    setBusy(true);
    try {
      const next = await captureService.updateSettings(patch);
      onSaved(next ?? { ...settings, ...patch });
      if (done) toast.success(done);
    } catch (err) {
      toast.error(errorMessage(err, "The setting could not be saved."));
    } finally {
      setBusy(false);
    }
  };
  const off = disabled || busy;

  return (
    <Panel title="What is recorded" bodyClassName="space-y-5">
      <div role="radiogroup" aria-label="Capture mode" className="grid gap-2 sm:grid-cols-3">
        {MODES.map((m) => (
          <Choice key={m.value} active={settings.mode === m.value} disabled={off} onClick={() => settings.mode !== m.value && void save({ mode: m.value }, `Capture mode: ${CAPTURE_MODE_LABEL[m.value]}`)} title={CAPTURE_MODE_LABEL[m.value]} body={m.body} />
        ))}
      </div>

      <div className="space-y-1.5">
        <p className="text-sm font-medium">Images and documents</p>
        <ToggleGroup type="single" variant="segmented" size="sm" value={settings.images} disabled={off} onValueChange={(v) => v && v !== settings.images && void save({ images: v as CaptureImages })} aria-label="Images and documents">
          <ToggleGroupItem value="sidecar">Sidecar (dedup)</ToggleGroupItem>
          <ToggleGroupItem value="inline">Inline</ToggleGroupItem>
          <ToggleGroupItem value="drop">Drop</ToggleGroupItem>
        </ToggleGroup>
      </div>

      <div className="space-y-2">
        <ToggleRow title="Redact secrets before storage" body={<>API keys, tokens, AWS keys, JWTs and PEM blocks become {code("[REDACTED:kind]")} before hashing and export. Best-effort.</>} checked={settings.redact} disabled={off} onChange={(v) => void save({ redact: v })} />
        <ToggleRow title="Only capture tagged requests" body={<>Record a request only when it carries an {code("X-Tokamak-Tag")} (for example {code("tokamak launch --tag")}).</>} checked={settings.require_tag} disabled={off} onChange={(v) => void save({ require_tag: v })} />
        <ToggleRow title="Members may opt out" body={<>{code("tokamak launch --no-capture")} sends {code("X-Tokamak-Capture: off")}. Metadata-only is always allowed.</>} checked={settings.member_opt_out_allowed} disabled={off} onChange={(v) => void save({ member_opt_out_allowed: v })} />
        <ToggleRow
          title="Members can export their own data"
          body={<>Any member can export the requests they sent from Account → Captured data, in full mode, with the same formats and filters. Requests other people sent are never included; each request keeps the history the member&apos;s client sent with it. Exports land in this organization&apos;s destination and are listed under Exports.</>}
          checked={settings.member_self_export ?? false}
          disabled={off}
          onChange={(v) => void save({ member_self_export: v }, v ? "Members can export their own data" : "Member exports turned off")}
        />
        <ToggleRow title="Keep raw SSE events" body="Exact stream bytes for replay. Off: only the reassembled response is kept." checked={settings.raw_sse} disabled={off} onChange={(v) => void save({ raw_sse: v })} />
      </div>

      <div className="space-y-1.5">
        <p className="text-sm font-medium">Default tags</p>
        <TagInput value={tags} onChange={setTags} disabled={off} ariaLabel="Default tags" />
        <div className="flex items-center justify-between gap-3">
          <p className="text-xs text-muted-foreground">Added to each captured record after the request&rsquo;s own tags (16 at most; request tags come first). Usage analytics keeps the request&rsquo;s tags only.</p>
          {tagsDirty ? <Button size="xs" disabled={off} onClick={() => void save({ default_tags: tags }, "Default tags saved")}>Save tags</Button> : null}
        </div>
      </div>

      <div className="space-y-1.5">
        <p className="text-sm font-medium">Retention</p>
        <div className="flex flex-wrap items-center gap-3">
          <div className="flex items-center gap-2">
            <Input type="number" min={1} max={MAX_RETENTION} value={retention} onChange={(e) => setRetention(e.target.value)} disabled={off} aria-label="Retention in days" aria-invalid={!retentionValid} className="w-24" />
            <span className="text-sm text-muted-foreground">days</span>
          </div>
          {retentionDirty ? <Button size="xs" disabled={off} onClick={() => void save({ retention_days: retentionN }, "Retention saved")}>Save</Button> : null}
          <p className="text-xs text-muted-foreground">Rows, objects and prompt blocks are deleted after this. Max {MAX_RETENTION}.</p>
        </div>
        {!retentionValid ? <p className="text-xs text-destructive">A whole number of days from 1 to {MAX_RETENTION}.</p> : null}
      </div>
    </Panel>
  );
}
