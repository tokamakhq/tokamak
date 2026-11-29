import { useState } from "react";
import { Link } from "@tanstack/react-router";
import {
  Button,
  Checkbox,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Label,
  StatCard,
  toast,
} from "@tokamak/ui";
import { ErrorBanner, Panel, formatCompact, formatRelative } from "@tokamak/analytics";

import { useCaptureAccess } from "@/components/capture/capture-access";
import { rangeWindow } from "@/components/capture/capture-model";
import { PurgeDialog } from "@/components/capture/capture-purge-dialog";
import { Choice, Pill } from "@/components/capture/capture-ui";
import { HEADER_CELL, TableShell } from "@/components/people/people-cells";
import { useLoaded, useTeamsDirectory } from "@/components/people/people-data";
import { agentService, type AgentCaptureMode, type ManagedAgent } from "@/services/agent-service";
import { CAPTURE_MODE_LABEL, captureService, type CaptureMode } from "@/services/capture-service";
import { useOrgCaptureMode } from "./use-org-capture-mode";
import {
  AGENT_CAPTURE_LABEL,
  AGENT_CAPTURE_OPTIONS,
  agentCaptureMode,
  agentErrorMessage,
  capturesLessThanOrg,
  effectiveCapture,
  lowersCapture,
  ownerLabel,
} from "./managed-agents-model";

// An agent's data-capture ceiling. It is stored with the agent,
// signed into every request of its keys by the gateway and applied by core
// after the organization's capture decision, so it only ever lowers what is
// recorded and no client header or tag raises it. Whoever manages the agent
// sets it; what was already captured is shown to, and purged by, the
// organization's admins, the same people who browse Captured data.

/** "Capture off" / "Metadata only" for a lowered agent; "Follows org" otherwise, unless hidden. */
export function AgentCapturePill({ agent, hideInherit = false }: { agent: Pick<ManagedAgent, "capture_mode">; hideInherit?: boolean }) {
  const mode = agentCaptureMode(agent);
  if (mode === "off") return <Pill tone="destructive" title="Nothing from this agent's keys is recorded by data capture">Capture off</Pill>;
  if (mode === "metadata_only") return <Pill tone="info" title="No prompts or responses from this agent's keys are recorded">Metadata only</Pill>;
  return hideInherit ? null : <Pill title="Recorded the way the organization's data capture is set">Follows org</Pill>;
}

/** The three ceilings as radio cards, shared by the New agent sheet and the agent's settings. */
export function AgentCaptureChoices({ value, onChange, orgMode, disabled }: {
  value: AgentCaptureMode;
  onChange: (mode: AgentCaptureMode) => void;
  /** The organization's mode when the caller may read it; null when unknown. */
  orgMode?: CaptureMode | null;
  disabled?: boolean;
}) {
  return (
    <div role="radiogroup" aria-label="Data capture for this agent" className="grid gap-2 sm:grid-cols-3">
      {AGENT_CAPTURE_OPTIONS.map((o) => (
        <Choice
          key={o.value}
          active={value === o.value}
          disabled={disabled}
          onClick={() => onChange(o.value)}
          title={o.value === "inherit" && orgMode ? `${AGENT_CAPTURE_LABEL.inherit} (${CAPTURE_MODE_LABEL[orgMode]})` : AGENT_CAPTURE_LABEL[o.value]}
          body={o.hint}
        />
      ))}
    </div>
  );
}

/** Agent → Settings: the agent's capture ceiling, saved under the edit revision. */
export function AgentCaptureCard({ agent, onSaved, onPurged }: {
  agent: ManagedAgent;
  onSaved: (a: ManagedAgent) => void;
  /** The agent's captured records were purged (refresh any count of them). */
  onPurged?: () => void;
}) {
  const current = agentCaptureMode(agent);
  const [value, setValue] = useState<AgentCaptureMode>(current);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [confirming, setConfirming] = useState(false);
  const org = useOrgCaptureMode();
  const effective = org.mode ? effectiveCapture(value, org.mode) : null;

  // Saves without publishing the new agent: the caller hands it to onSaved
  // when its own flow is done, because the new capture_mode re-keys this card
  // (and would unmount the turn-off dialog in the middle of its purge).
  async function save(mode: AgentCaptureMode): Promise<ManagedAgent> {
    setBusy(true);
    setError(null);
    try {
      return await agentService.update(agent.id, { expected_revision: agent.revision, capture_mode: mode });
    } catch (err) {
      setError(agentErrorMessage(err));
      throw err;
    } finally {
      setBusy(false);
    }
  }

  function submit() {
    if (value === current) return;
    // Turning capture off is confirmed: an org admin may also purge what this
    // agent already left in Captured data.
    if (value === "off") {
      setConfirming(true);
      return;
    }
    void save(value).then((next) => {
      toast.success(`Data capture for ${agent.name}: ${AGENT_CAPTURE_LABEL[value]}`);
      onSaved(next);
    }, () => undefined);
  }

  return (
    <section aria-labelledby="agent-capture-title" className="space-y-4 rounded-xl border border-border bg-card p-4">
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div>
          <h2 id="agent-capture-title" className="text-sm font-semibold">Data capture</h2>
          <p className="mt-1 max-w-2xl text-xs text-muted-foreground">
            {org.mode && org.mode !== "off"
              ? `The organization records requests at ${CAPTURE_MODE_LABEL[org.mode]}. `
              : org.mode === "off"
                ? "The organization's data capture is off right now; this setting applies whenever it is turned on. "
                : ""}
            You can lower what is recorded for this agent's keys, never raise it. Tokamak enforces it on every request, so a client header or tag cannot turn it back on.
          </p>
        </div>
        <AgentCapturePill agent={{ capture_mode: current }} />
      </div>
      <AgentCaptureChoices value={value} onChange={setValue} orgMode={org.mode} disabled={busy} />
      {effective ? (
        <p className="text-xs text-muted-foreground">
          Recorded for this agent: <span className="font-medium text-foreground">{effective === "off" ? "nothing" : CAPTURE_MODE_LABEL[effective]}</span>.
        </p>
      ) : null}
      {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
      <div className="flex flex-wrap items-center gap-3">
        <Button onClick={submit} disabled={busy || value === current}>{busy ? "Saving…" : "Save data capture"}</Button>
        {value !== current && lowersCapture(current, value) ? <span className="text-xs text-muted-foreground">Applies to the agent's next request.</span> : null}
      </div>
      {confirming ? (
        <TurnOffCaptureDialog
          agent={agent}
          canPurge={org.isAdmin && org.enabled}
          onOpenChange={setConfirming}
          onConfirm={() => save("off")}
          onDone={(next, purged) => {
            onSaved(next);
            if (purged) onPurged?.();
          }}
        />
      ) : null}
    </section>
  );
}

/** Everything the agent's keys left in Captured data, from the first record on. */
const SINCE_EVER = "2000-01-01T00:00:00.000Z";

function TurnOffCaptureDialog({ agent, canPurge, onOpenChange, onConfirm, onDone }: {
  agent: ManagedAgent;
  canPurge: boolean;
  onOpenChange: (open: boolean) => void;
  /** Saves capture off and answers the agent as it now stands. */
  onConfirm: () => Promise<ManagedAgent>;
  /** Runs once the whole flow (save, then the optional purge) has finished. */
  onDone: (next: ManagedAgent, purged: boolean) => void;
}) {
  const userId = String(agent.principal_user_id);
  const [to] = useState(() => new Date(Date.now() + 60_000).toISOString());
  const captured = useLoaded(() => captureService.list({ user_id: userId, from: SINCE_EVER, to, limit: 1 }), [userId, to], canPurge);
  const records = captured.data?.summary?.records ?? 0;
  const [purge, setPurge] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function run() {
    setBusy(true);
    setError(null);
    let next: ManagedAgent;
    try {
      next = await onConfirm();
    } catch (err) {
      setError(agentErrorMessage(err));
      setBusy(false);
      return;
    }
    let message = `Data capture is off for ${agent.name}.`;
    let purged = false;
    if (purge && records > 0) {
      try {
        const deleted = await captureService.purge(SINCE_EVER, new Date(Date.now() + 60_000).toISOString(), userId);
        message += ` Purged ${deleted.toLocaleString("en-US")} captured records.`;
        purged = true;
      } catch (err) {
        // One notification per action: the error already says capture is off.
        message = "";
        toast.error(`Capture is off, but the purge failed: ${err instanceof Error ? err.message : "try again from Purge agent data"}`);
      }
    }
    if (message) toast.success(message);
    setBusy(false);
    onOpenChange(false);
    // Publish the saved agent last: it re-keys the card that owns this dialog.
    onDone(next, purged);
  }

  return (
    <Dialog open onOpenChange={(o) => { if (!busy) onOpenChange(o); }}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Turn off data capture for {agent.name}?</DialogTitle>
          <DialogDescription>New requests from this agent's keys will not be recorded. This does not delete what is already captured.</DialogDescription>
        </DialogHeader>
        {canPurge ? (
          <div className="space-y-3">
            {captured.error ? <ErrorBanner message="Captured data could not be counted." onRetry={captured.reload} /> : null}
            <p className="rounded-md border border-dashed bg-muted/40 p-3 text-sm">
              <span className="font-medium">Already captured:</span>{" "}
              {captured.loading && !captured.data ? "counting…" : `${records.toLocaleString("en-US")} records in ${(captured.data?.summary?.sessions ?? 0).toLocaleString("en-US")} sessions`}
            </p>
            {records > 0 ? (
              <div className="flex items-start gap-2">
                <Checkbox id="agent-capture-purge" checked={purge} onCheckedChange={(v) => setPurge(v === true)} />
                <div className="space-y-0.5">
                  <Label htmlFor="agent-capture-purge">Also purge this agent's captured data</Label>
                  <p className="text-xs text-muted-foreground">Deletes its records, stored objects first. Other people's records and exports already written are untouched. Audit-logged.</p>
                </div>
              </div>
            ) : null}
          </div>
        ) : (
          <p className="text-xs text-muted-foreground">Organization admins can see and purge what this agent already left in Captured data.</p>
        )}
        {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
        <DialogFooter>
          <Button variant="outline" disabled={busy} onClick={() => onOpenChange(false)}>Cancel</Button>
          <Button variant="destructive" disabled={busy} onClick={() => void run()}>
            {busy ? "Working…" : purge && records > 0 ? `Turn off and purge ${records.toLocaleString("en-US")} records` : "Turn off capture"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/**
 * What data capture already holds for this agent (the last 30 days), for the
 * organization's admins when capture is on for the organization. Records
 * carry the agent's backing principal as their user, so Captured data
 * filters on it.
 */
export function AgentCapturedData({ agent, version = 0 }: { agent: ManagedAgent; /** Bumped when the records changed elsewhere (a purge). */ version?: number }) {
  const access = useCaptureAccess();
  const visible = access.ready && access.isAdmin && access.enabled;
  const userId = String(agent.principal_user_id);
  const [window] = useState(() => rangeWindow("30d"));
  const captured = useLoaded(() => captureService.list({ user_id: userId, ...window, limit: 1 }), [userId, window, agent.revision, version], visible);
  const [purging, setPurging] = useState(false);
  if (!visible) return null;
  const summary = captured.data?.summary;
  const last = captured.data?.rows[0];
  return (
    <section aria-labelledby="agent-captured-title" className="space-y-4 rounded-xl border border-border bg-card p-4">
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <h2 id="agent-captured-title" className="text-sm font-semibold">Captured data for this agent</h2>
        <p className="text-xs text-muted-foreground">Last 30 days · organization admins only</p>
      </div>
      {captured.error ? <ErrorBanner message="Captured data could not be loaded." onRetry={captured.reload} /> : null}
      <div className="grid gap-3 sm:grid-cols-2">
        <StatCard label="Records" value={summary ? formatCompact(summary.records) : "—"} hint={summary ? `${formatCompact(summary.failed)} failed or partial` : undefined} />
        <StatCard label="Sessions" value={summary ? formatCompact(summary.sessions) : "—"} />
        <StatCard
          label="Last captured"
          value={last ? formatRelative(last.created_at) : summary ? "Never" : "—"}
          hint={last && agentCaptureMode(agent) === "off" ? "before capture was turned off" : last ? CAPTURE_MODE_LABEL[last.capture_mode] : undefined}
        />
        <StatCard label="Tokens" value={summary ? formatCompact(summary.prompt_tokens + summary.completion_tokens) : "—"} hint={summary ? `in ${formatCompact(summary.prompt_tokens)} · out ${formatCompact(summary.completion_tokens)}` : undefined} />
      </div>
      <div className="flex flex-wrap gap-2">
        <Button variant="outline" size="sm" asChild>
          <Link to="/insights/captures" search={{ user: userId, range: "30d" }}>Open in Captured data</Link>
        </Button>
        <Button variant="outline" size="sm" className="text-destructive" onClick={() => setPurging(true)}>Purge agent data…</Button>
      </div>
      <PurgeDialog
        open={purging}
        onOpenChange={setPurging}
        onPurged={captured.reload}
        userId={userId}
        subject={agent.name}
      />
    </section>
  );
}

/**
 * Settings → Data capture: the agents whose own setting records less than
 * the organization does, so an admin sees at a glance which bots are kept out
 * of Captured data. Reads the agent list (every member may).
 */
export function LoweredAgentsPanel({ orgId, orgMode }: { orgId: number | undefined; orgMode: CaptureMode }) {
  const agents = useLoaded(() => agentService.list(), [orgId], Boolean(orgId));
  const teams = useTeamsDirectory(orgId);
  const all = agents.data?.agents ?? [];
  // Only agents that record less than the organization does right now: a
  // metadata-only agent in a metadata-only organization lowers nothing.
  const lowered = all.filter((a) => capturesLessThanOrg(agentCaptureMode(a), orgMode));
  return (
    <Panel
      title="Agents with lowered capture"
      description="An agent's own setting can only lower what this page records. It wins over request headers and tags, and over Only capture tagged requests."
      actions={agents.data ? <span className="text-xs text-muted-foreground">{lowered.length} of {all.length} agents</span> : undefined}
    >
      {agents.error ? <ErrorBanner message="Agents could not be loaded." onRetry={agents.reload} /> : null}
      {agents.loading && !agents.data ? <p role="status" className="text-sm text-muted-foreground">Loading agents…</p> : null}
      {agents.data && lowered.length === 0 ? (
        <p className="text-sm text-muted-foreground">{orgMode === "off" ? "Capture is off for the organization, so no agent records anything." : "No agent records less than the organization. Lower one from its page under Agents → Settings."}</p>
      ) : null}
      {lowered.length > 0 ? (
        <TableShell caption="Agents whose data capture is lower than the organization's">
          <thead className="border-b border-border bg-muted/40">
            <tr>
              <th scope="col" className={HEADER_CELL}>Agent</th>
              <th scope="col" className={HEADER_CELL}>Owner</th>
              <th scope="col" className={HEADER_CELL}>Agent setting</th>
              <th scope="col" className={HEADER_CELL}>Recorded</th>
            </tr>
          </thead>
          <tbody>
            {lowered.map((a) => {
              const effective = effectiveCapture(agentCaptureMode(a), orgMode);
              return (
                <tr key={a.id} className="border-b border-border last:border-b-0">
                  <td className="p-3 text-sm"><Link to="/agents/$agentId" params={{ agentId: a.id }} search={{ section: "settings" }} className="font-medium underline-offset-2 hover:underline">{a.name}</Link></td>
                  <td className="p-3 text-sm">{ownerLabel(a, teams.data)}</td>
                  <td className="p-3"><AgentCapturePill agent={a} /></td>
                  <td className="p-3 text-sm text-muted-foreground">{effective === "off" ? "Nothing" : CAPTURE_MODE_LABEL[effective]}</td>
                </tr>
              );
            })}
          </tbody>
        </TableShell>
      ) : null}
      <p className="mt-3 text-xs text-muted-foreground">Whoever manages an agent (organization owners and admins, or the owning team's owners and admins) can lower its capture; lowering never exposes data. Every change is in the agent's activity.</p>
    </Panel>
  );
}
