import { useState } from "react";
import { Link } from "@tanstack/react-router";
import {
  Button,
  Input,
  Label,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
  Textarea,
} from "@tokamak/ui";
import { cn } from "@/lib/utils";
import { useTeamsDirectory } from "@/components/people/people-data";
import { agentService, type AgentCaptureMode, type CreatedAgent } from "@/services/agent-service";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { AgentCaptureChoices } from "./agent-capture";
import { useOrgCaptureMode } from "./use-org-capture-mode";
import { OneTimeSecret } from "./agent-dialogs";
import { KEY_EXPIRY_OPTIONS, agentErrorMessage, agentNameError, ownerChoices, type AgentAccess } from "./managed-agents-model";

/**
 * New agent: details, owner and the first key, then the key's secret once.
 * There is no runtime choice: any client may call with the key, and the one
 * that does is observed per request. The owner choices follow the caller's
 * authority: Organization only for org owners/admins, teams only where the
 * caller is an owner/admin (the server refuses anything else). The form
 * mounts per opening, so a closed sheet holds no secret.
 */
export function CreateAgentSheet({ access, open, onOpenChange, onCreated }: {
  access: AgentAccess;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated: (created: CreatedAgent) => void;
}) {
  return (
    <Sheet open={open} onOpenChange={onOpenChange}>
      {open ? <CreateAgentForm access={access} onClose={() => onOpenChange(false)} onCreated={onCreated} /> : null}
    </Sheet>
  );
}

function ChoiceCard({ name, value, checked, onChange, title, hint, disabled = false }: {
  name: string; value: string; checked: boolean; onChange: (v: string) => void; title: string; hint: string; disabled?: boolean;
}) {
  return (
    <label className={cn("flex items-start gap-3 rounded-lg border bg-card p-3 text-sm", disabled ? "cursor-not-allowed opacity-60" : "cursor-pointer", checked ? "border-primary ring-1 ring-primary" : "border-border")}>
      <input type="radio" name={name} value={value} checked={checked} disabled={disabled} onChange={() => onChange(value)} className="mt-1 accent-[var(--primary)]" />
      <span className="min-w-0">
        <span className="block font-medium">{title}</span>
        <span className="block text-xs text-muted-foreground">{hint}</span>
      </span>
    </label>
  );
}

function CreateAgentForm({ access, onClose, onCreated }: { access: AgentAccess; onClose: () => void; onCreated: (created: CreatedAgent) => void }) {
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const org = resolveActiveOrganization(organizations, activeOrganizationId);
  const [orgAtOpen] = useState(() => org?.id);
  const teams = useTeamsDirectory(org?.id);
  const choices = ownerChoices(teams.data, access);

  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [ownerKind, setOwnerKind] = useState<"team" | "org">("team");
  const [picked, setTeamId] = useState("");
  // A caller who reaches exactly one team gets it preselected.
  const teamId = picked || (!access.canManageOrg && choices.teams.length === 1 ? String(choices.teams[0].internal_id) : "");
  const [captureMode, setCaptureMode] = useState<AgentCaptureMode>("inherit");
  const orgCapture = useOrgCaptureMode();
  const [keyName, setKeyName] = useState("default");
  const [days, setDays] = useState("90");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [created, setCreated] = useState<CreatedAgent | null>(null);

  const nameProblem = name ? agentNameError(name) : null;

  async function submit(event: React.FormEvent) {
    event.preventDefault();
    const problem = agentNameError(name);
    if (problem) {
      setError(`Name: ${problem}`);
      return;
    }
    if (ownerKind === "org" && !choices.org) {
      setError("Only organization owners and admins can create organization agents. Pick one of your teams.");
      return;
    }
    if (ownerKind === "team" && !teamId) {
      setError(choices.org ? "Pick the team that owns this agent, or choose Organization." : "Pick the team that owns this agent.");
      return;
    }
    const state = useOrganizationStore.getState();
    if (state.isSwitching || resolveActiveOrganization(state.organizations, state.activeOrganizationId)?.id !== orgAtOpen) {
      setError("The active organization changed. Close this panel and try again.");
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const out = await agentService.create({
        name: name.trim().toLowerCase(),
        description: description.trim(),
        ...(ownerKind === "team" ? { team_id: Number(teamId) } : {}),
        ...(captureMode !== "inherit" ? { capture_mode: captureMode } : {}),
        first_key: { name: keyName.trim() || "default", expires_in_days: Number(days) },
      });
      setCreated(out);
      onCreated(out);
    } catch (err) {
      setError(agentErrorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  if (created) {
    return (
      <SheetContent className="flex w-full flex-col gap-0 sm:max-w-lg">
        <SheetHeader className="border-b">
          <p className="text-xs uppercase tracking-wide text-muted-foreground">Step 2 of 2 · Key</p>
          <SheetTitle>{created.agent.name} is ready</SheetTitle>
          <SheetDescription>Copy the key now. You won't be able to see it again.</SheetDescription>
        </SheetHeader>
        <div className="flex-1 space-y-4 overflow-y-auto p-4">
          {created.secret ? <OneTimeSecret secret={created.secret} keyInfo={created.key} /> : null}
        </div>
        <div className="flex flex-wrap justify-end gap-2 border-t p-4">
          <Button variant="outline" asChild>
            <Link to="/agents/$agentId" params={{ agentId: created.agent.id }}>Open agent</Link>
          </Button>
          <Button onClick={onClose}>Done</Button>
        </div>
      </SheetContent>
    );
  }

  return (
    <SheetContent className="flex w-full flex-col gap-0 sm:max-w-lg">
      <SheetHeader className="border-b">
        <p className="text-xs uppercase tracking-wide text-muted-foreground">Step 1 of 2 · Agent</p>
        <SheetTitle>New agent</SheetTitle>
        <SheetDescription>{org?.name ?? "The organization"} owns the agent and pays for its usage.</SheetDescription>
      </SheetHeader>
      <form id="new-agent-form" className="flex-1 space-y-6 overflow-y-auto p-4" onSubmit={(e) => void submit(e)} noValidate>
        <fieldset className="space-y-3">
          <legend className="mb-1 text-sm font-semibold">Details</legend>
          <div className="space-y-1.5">
            <Label htmlFor="agent-name">Name</Label>
            <p className="text-xs text-muted-foreground">Lowercase letters, numbers and dashes. Shown in usage and logs.</p>
            <Input id="agent-name" value={name} onChange={(e) => setName(e.target.value)} placeholder="deploy-checker" autoComplete="off" autoFocus aria-invalid={Boolean(nameProblem)} />
            {nameProblem ? <p className="text-xs text-destructive">{nameProblem}</p> : null}
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="agent-description">Purpose <span className="font-normal text-muted-foreground">(optional)</span></Label>
            <Textarea id="agent-description" value={description} onChange={(e) => setDescription(e.target.value)} maxLength={280} rows={2} placeholder="Checks staging deploys and opens an issue when a smoke test fails." />
          </div>
        </fieldset>

        <fieldset className="space-y-3">
          <legend className="mb-1 text-sm font-semibold">Owner</legend>
          <div className="grid gap-2 sm:grid-cols-2">
            <ChoiceCard name="agent-owner" value="team" checked={ownerKind === "team"} onChange={() => setOwnerKind("team")} title="A team" hint={choices.org ? "Usage shows under the team" : "One of the teams you own or administer"} />
            <ChoiceCard name="agent-owner" value="org" checked={ownerKind === "org"} onChange={() => setOwnerKind("org")} title="Organization" hint={choices.org ? "Not tied to a team" : "Organization owners and admins only"} disabled={!choices.org} />
          </div>
          {ownerKind === "team" ? (
            <div className="space-y-1.5">
              <Label htmlFor="agent-team">Team</Label>
              <Select value={teamId} onValueChange={setTeamId} disabled={teams.loading}>
                <SelectTrigger id="agent-team"><SelectValue placeholder={teams.loading ? "Loading teams…" : "Pick a team"} /></SelectTrigger>
                <SelectContent>
                  {choices.teams.map((t) => (
                    <SelectItem key={t.internal_id} value={String(t.internal_id)}>{t.path_names?.length ? t.path_names.join(" / ") : t.name}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
              {teams.error ? <p role="alert" className="text-xs text-destructive">{choices.org ? "Teams could not be loaded. Choose Organization or try again later." : "Teams could not be loaded. Try again later."}</p> : null}
            </div>
          ) : null}
          <p className="text-xs text-muted-foreground">The owner can't be changed after the agent is created. It decides who manages the agent: organization owners and admins, plus the owning team's owners and admins.</p>
        </fieldset>

        <fieldset className="space-y-3">
          <legend className="mb-1 text-sm font-semibold">Data capture</legend>
          <AgentCaptureChoices value={captureMode} onChange={setCaptureMode} orgMode={orgCapture.mode} />
          <p className="text-xs text-muted-foreground">Choose Off when the agent handles personal, financial or customer data. It applies from the first request, and you can change it later under Settings.</p>
        </fieldset>

        <fieldset className="space-y-3">
          <legend className="mb-1 text-sm font-semibold">First key</legend>
          <div className="grid gap-3 sm:grid-cols-2">
            <div className="space-y-1.5">
              <Label htmlFor="agent-first-key">Key name</Label>
              <Input id="agent-first-key" value={keyName} onChange={(e) => setKeyName(e.target.value)} maxLength={64} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="agent-first-key-expiry">Expires</Label>
              <Select value={days} onValueChange={setDays}>
                <SelectTrigger id="agent-first-key-expiry"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {KEY_EXPIRY_OPTIONS.map((o) => <SelectItem key={o.days} value={String(o.days)}>{o.label}</SelectItem>)}
                </SelectContent>
              </Select>
            </div>
          </div>
        </fieldset>
        {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
      </form>
      <div className="flex flex-wrap justify-end gap-2 border-t p-4">
        <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
        <Button type="submit" form="new-agent-form" disabled={busy}>{busy ? "Creating…" : "Create agent and key"}</Button>
      </div>
    </SheetContent>
  );
}
