import { useEffect, useRef, useState } from "react";
import {
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
  Label,
} from "@tokamak/ui";
import { ApiError } from "@/lib/api-client";
import { apiKeyService } from "@/services/admin-service";
import { useOrganizationStore } from "@/stores/organization-store";
import { AGENT_LABEL_MAX, AGENT_TYPE_OPTIONS, agentAssignmentLabel } from "./agent-labels";

// The owner-only agent classification edit (PUT /auth/api-keys/{id}/agent).
// It changes nothing but the assignment: payer, class, team, disabled and
// revoked state stay as they are, and the server says so too. The revision
// the key was read at travels as expected_revision, so an edit made in
// another tab is reported as stale instead of being overwritten.
export function AgentAssignmentDialog({
  apiKey,
  organizationId,
  onSaved,
  onClose,
}: {
  apiKey: ApiKey;
  organizationId: number;
  onSaved: (updated: ApiKey) => Promise<void> | void;
  onClose: () => void;
}) {
  const [agentType, setAgentType] = useState<AgentType | "">(apiKey.agent_type ?? "");
  const [agentLabel, setAgentLabel] = useState(apiKey.agent_type === "custom" ? apiKey.agent_label ?? "" : "");
  const [error, setError] = useState<string | null>(null);
  const [stale, setStale] = useState(false);
  const [pending, setPending] = useState(false);
  const submitting = useRef(false);
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  const revision = apiKey.agent_revision ?? 0;
  const unchanged = agentType === (apiKey.agent_type ?? "") && (agentType !== "custom" || agentLabel.trim() === (apiKey.agent_label ?? ""));

  async function submit(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (submitting.current) return;
    if (agentType === "custom" && !agentLabel.trim()) {
      setError("Enter a name for the custom agent.");
      return;
    }
    const context = useOrganizationStore.getState();
    if (context.isSwitching || context.activeOrganizationId !== organizationId) {
      setError("Organization changed. Close this form and start again in the intended organization.");
      return;
    }
    submitting.current = true;
    setPending(true);
    setError(null);
    try {
      const updated = await apiKeyService.setAgent(apiKey.id, {
        agent_type: agentType,
        ...(agentType === "custom" ? { agent_label: agentLabel.trim() } : {}),
        expected_revision: revision,
      });
      if (!alive.current) return;
      await onSaved(updated);
    } catch (failure) {
      if (!alive.current) return;
      if (failure instanceof ApiError && failure.code === "agent_revision_stale") {
        setStale(true);
        setError("This key's assignment changed elsewhere since you opened it. Reload the key and choose again.");
      } else if (failure instanceof ApiError && failure.code === "agent_not_applicable") {
        setError("Agent assignment applies to inference keys only.");
      } else if (failure instanceof ApiError && failure.code === "api_key_binding_required") {
        setError("Bind this key to its organization before assigning an agent.");
      } else {
        setError(failure instanceof Error ? failure.message : "The assignment could not be saved. Try again.");
      }
    } finally {
      submitting.current = false;
      if (alive.current) setPending(false);
    }
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !pending) onClose(); }}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Agent for {apiKey.name || "this key"}</DialogTitle>
          <DialogDescription>
            Currently {agentAssignmentLabel(apiKey)}. The agent describes which tool calls through this key so Agents can group its usage. It grants nothing and does not change the payer, class or team.
          </DialogDescription>
        </DialogHeader>
        {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
        <form className="space-y-4" onSubmit={(event) => void submit(event)}>
          <div className="space-y-2">
            <Label htmlFor="agent-type">Agent</Label>
            <select
              id="agent-type"
              className="h-10 w-full min-w-0 rounded-md border bg-background px-3 text-sm"
              value={agentType}
              disabled={pending || stale}
              onChange={(e) => {
                setAgentType(e.target.value as AgentType | "");
                setError(null);
              }}
            >
              <option value="">Unassigned</option>
              {AGENT_TYPE_OPTIONS.map((o) => (
                <option key={o.value} value={o.value}>{o.label}</option>
              ))}
            </select>
          </div>
          {agentType === "custom" ? (
            <div className="space-y-2">
              <Label htmlFor="agent-label">Custom agent name</Label>
              <Input id="agent-label" value={agentLabel} maxLength={AGENT_LABEL_MAX} required disabled={pending || stale} placeholder="For example, Support assistant" onChange={(e) => setAgentLabel(e.target.value)} />
              <p className="text-xs text-muted-foreground">Keys with the same name (ignoring case and spacing) are grouped as one agent. A custom agent named Codex stays separate from the built-in Codex type.</p>
            </div>
          ) : null}
          <p className="text-xs text-muted-foreground">
            Applies to requests admitted after you save; usage recorded earlier keeps the assignment it had. Assignment revision {revision}.
          </p>
          <DialogFooter>
            <Button type="button" variant="outline" disabled={pending} onClick={onClose}>Cancel</Button>
            <Button type="submit" disabled={pending || stale || unchanged}>{pending ? "Saving…" : agentType === "" ? "Clear assignment" : "Save assignment"}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
