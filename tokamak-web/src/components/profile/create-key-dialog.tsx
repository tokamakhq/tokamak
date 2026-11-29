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
  toast,
} from "@tokamak/ui";
import { Link } from "@tanstack/react-router";
import { apiKeyService } from "@/services/admin-service";
import {
  analyticsTeamsService,
  type MyTeam,
} from "@/services/analytics-service";
import { useOrganizationStore } from "@/stores/organization-store";
import { useAuth } from "@/stores/auth-store";
import { bindingPresentation } from "./api-key-binding";
import { decideTeam, teamAttribution, type TeamChoice } from "./team-attribution";
import { AGENT_LABEL_MAX, AGENT_TYPE_OPTIONS, agentAssignmentLabel } from "./agent-labels";
import { apiUrl } from "@/lib/api-origin";

export function CreateKeyDialog({
  organization,
  onCreated,
  onClose,
  onClosedFocus,
}: {
  organization: { id: number; name: string };
  onCreated: () => Promise<void>;
  onClose: () => void;
  onClosedFocus: () => void;
}) {
  const organizations = useOrganizationStore((s) => s.organizations);
  const user = useAuth((s) => s.user);
  const [name, setName] = useState("");
  const [payer, setPayer] = useState(organization.id);
  // null until the user answers (or the answer is obvious); see TeamChoice.
  const [teamChoice, setTeamChoice] = useState<TeamChoice>(null);
  const [agentType, setAgentType] = useState<AgentType | "">("");
  const [agentLabel, setAgentLabel] = useState("");
  const [teams, setTeams] = useState<MyTeam[] | null>(null);
  const [teamError, setTeamError] = useState(false);
  const [teamAttempt, setTeamAttempt] = useState(0);
  const [error, setError] = useState<string | null>(null);
  const [pending, setPending] = useState(false);
  const [created, setCreated] = useState<CreateApiKeyResponse | null>(null);
  const [revealed, setRevealed] = useState(false);
  const successHeading = useRef<HTMLHeadingElement>(null);
  useEffect(() => {
    if (created) successHeading.current?.focus();
  }, [created]);
  const alive = useRef(true);
  const submitting = useRef(false);
  // Teams follow the PAYER, not the browser's active organization: the key is
  // billed to the payer, so its team has to be one of the payer's. Reloading on
  // every payer change is what lets the form be a cascade — pick the
  // organization, then pick from that organization's teams — instead of hiding
  // the selector and asking the user to go and switch first.
  //
  // A stale response cannot win: each load owns a flag its cleanup clears, so
  // a lookup still in flight when the payer changes (or a Retry starts) is
  // discarded rather than overwriting the newer list. teamAttempt lets the
  // user retry a failed lookup in place instead of closing the form.
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  useEffect(() => {
    let current = true;
    const requested = payer;
    setTeams(null);
    setTeamError(false);
    analyticsTeamsService
      .myTeams(requested)
      .then((result) => {
        if (!current) return;
        setTeams(result.filter((t) => t.organization_id === requested));
      })
      .catch(() => {
        if (current) setTeamError(true);
      });
    return () => {
      current = false;
    };
  }, [payer, teamAttempt]);

  // One team is not a question worth asking, so it is not asked: the single
  // team is taken as the default. Two or more is a real choice the user has to
  // make — the select starts on a placeholder and submit waits for an answer,
  // with "no team attribution" one of the answers — because an unattributed
  // key is a reporting gap, and a wrong team is a permanent mis-attribution on
  // a value that cannot be edited afterwards. decideTeam holds the rule.
  const decision = decideTeam(teams, teamChoice, teamError);
  const teamId = decision.teamId ?? 0;
  const payerName =
    organizations.find((o) => o.id === payer)?.name ?? organization.name;
  async function submit(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (submitting.current) return;
    if (!name.trim()) {
      setError("Enter a name for this key.");
      return;
    }
    if (agentType === "custom" && !agentLabel.trim()) {
      setError("Enter a name for the custom agent, or choose Unassigned.");
      return;
    }
    if (decision.kind === "undecided") {
      setError(
        `Choose which of your teams in ${payerName} this key reports against, or choose "No team attribution". The choice cannot be changed later.`,
      );
      return;
    }
    if (decision.kind === "loading") return;
    const context = useOrganizationStore.getState();
    if (
      context.isSwitching ||
      context.activeOrganizationId !== organization.id
    ) {
      setError(
        "Organization changed. Close this form and start again in the intended organization.",
      );
      return;
    }
    submitting.current = true;
    setPending(true);
    setError(null);
    try {
      const response = await apiKeyService.createApiKey({
        name: name.trim(),
        organization_id: payer,
        ...(teamId ? { default_team_id: teamId } : {}),
        ...(agentType ? { agent_type: agentType } : {}),
        ...(agentType === "custom" ? { agent_label: agentLabel.trim() } : {}),
      });
      if (!alive.current) return;
      setCreated(response);
      await onCreated();
    } catch (failure) {
      if (alive.current)
        setError(
          failure instanceof Error
            ? failure.message
            : "Key creation could not be confirmed. Refresh your key list before retrying.",
        );
    } finally {
      submitting.current = false;
      if (alive.current) setPending(false);
    }
  }
  async function copySecret() {
    if (!created) return;
    try {
      await navigator.clipboard.writeText(created.key);
      toast.success("API key copied");
    } catch {
      setError(
        "Clipboard access was denied. Reveal and copy the key manually before closing.",
      );
    }
  }
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !pending) onClose();
      }}
    >
      <DialogContent
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          onClosedFocus();
        }}
        className="max-h-[90dvh] overflow-y-auto sm:max-w-lg"
      >
        <DialogHeader>
          <DialogTitle ref={successHeading} tabIndex={-1}>
            {created ? "API key created" : "Create API key"}
          </DialogTitle>
          <DialogDescription>
            {created
              ? "Save this secret now. It is shown only during this visit and cannot be retrieved later."
              : "A personal key belongs to you and has one permanent payer. Keep it private; do not share it with teammates."}
          </DialogDescription>
        </DialogHeader>
        {error && (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        )}
        {created ? (
          <div className="space-y-4">
            <p className="text-sm">
              Owner: <strong>{user?.name || user?.email}</strong>
              <br />
              Payer:{" "}
              <strong>
                {organizations.find((o) => o.id === created.organization_id)
                  ?.name ?? payerName}
              </strong>
              <br />
              Agent: <strong>{agentAssignmentLabel(created)}</strong>
              {created.agent_type ? (
                <span className="text-muted-foreground">
                  {" "}
                  · requests made with this key will appear under it in Agents
                </span>
              ) : null}
              <br />
              {(() => {
                const attribution = teamAttribution(created, teams ?? []);
                return attribution.mode === "none" ? (
                  <>
                    Team: <strong>No team attribution</strong>
                    <span className="text-muted-foreground">
                      {" "}
                      · requests count toward the payer only; this cannot be
                      changed on this key
                    </span>
                  </>
                ) : (
                  <>
                    Team:{" "}
                    <strong>
                      {attribution.name ?? `Team ${attribution.teamId}`}
                    </strong>
                    <span className="text-muted-foreground">
                      {" "}
                      · fixed for the life of this key
                    </span>
                  </>
                );
              })()}
            </p>
            <p role="status" className="text-sm">
              {created.binding_state === "bound"
                ? "Payer bound. You can configure your application; model access, organization readiness, credit and budgets still govern each request."
                : bindingPresentation(created).explanation}
            </p>
            <div className="space-y-2">
              <Label htmlFor="created-api-key">One-time secret</Label>
              <Input
                id="created-api-key"
                data-private="true"
                type={revealed ? "text" : "password"}
                value={created.key}
                readOnly
                autoComplete="off"
              />
              <div className="flex flex-wrap gap-2">
                <Button
                  variant="outline"
                  onClick={() => setRevealed((value) => !value)}
                >
                  {revealed ? "Hide secret" : "Reveal secret"}
                </Button>
                <Button onClick={() => void copySecret()}>Copy API key</Button>
              </div>
            </div>
            <p className="text-sm">
              SDK API base: <code className="break-all">{apiUrl("v1")}</code>.
              Use the setup examples below your key list with a placeholder
              replaced in your own environment.
            </p>
            <div className="flex flex-wrap gap-2">
              <Button variant="outline" asChild>
                <Link to="/cli">Open setup guide</Link>
              </Button>
              <Button onClick={onClose}>I saved my key</Button>
            </div>
          </div>
        ) : (
          <form className="space-y-4" onSubmit={(event) => void submit(event)}>
            <div className="space-y-2">
              <Label htmlFor="key-name">Key name (required)</Label>
              <Input
                id="key-name"
                required
                maxLength={200}
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="For example, my research notebook"
                autoFocus
              />
            </div>
            <p className="text-sm">Owner: {user?.name || user?.email}</p>
            <div className="space-y-2">
              <Label htmlFor="key-payer">Permanent billing organization</Label>
              <select
                id="key-payer"
                className="h-10 w-full min-w-0 rounded-md border bg-background px-3 text-sm"
                value={payer}
                onChange={(e) => {
                  setPayer(Number(e.target.value));
                  setTeamChoice(null);
                }}
              >
                {organizations.map((org) => (
                  <option key={org.id} value={org.id}>
                    {org.name}
                  </option>
                ))}
              </select>
              <p className="text-sm text-muted-foreground">
                Requests from this key use {payerName} as their payer. Switching
                the browser organization does not move this key or its charges.
              </p>
            </div>
            {decision.kind === "none" ? (
              <p className="text-sm text-muted-foreground">
                You are not on any team in {payerName}, so this key will have no
                team attribution: its requests count toward the organization
                only. A team can be attached only when a key is created, so join
                a team first if this key should report against one.
              </p>
            ) : (
              <div className="space-y-2">
                <Label htmlFor="key-default-team">
                  {teams?.length === 1
                    ? "Team attribution"
                    : "Team attribution (choose one)"}
                </Label>
                <select
                  id="key-default-team"
                  className="h-10 w-full min-w-0 rounded-md border bg-background px-3 text-sm"
                  value={decision.teamId === null ? "" : decision.teamId}
                  disabled={decision.kind === "loading" || decision.kind === "unavailable"}
                  aria-invalid={decision.kind === "undecided" && error !== null ? true : undefined}
                  onChange={(e) => setTeamChoice(Number(e.target.value))}
                >
                  {(teams?.length ?? 0) > 1 && (
                    <option value="" disabled>
                      Choose a team…
                    </option>
                  )}
                  <option value={0}>No team attribution</option>
                  {/* Grouped by the top of each team's path, so
                      two teams named "Infra" under different departments read
                      apart; a top-level team is its own group. */}
                  {Object.entries(
                    (teams ?? []).reduce<Record<string, MyTeam[]>>((acc, team) => {
                      const group = team.path_names && team.path_names.length > 1 ? team.path_names.slice(0, -1).join(" / ") : "";
                      (acc[group] ??= []).push(team);
                      return acc;
                    }, {}),
                  )
                    .sort(([a], [b]) => a.localeCompare(b))
                    .map(([group, list]) =>
                      group ? (
                        <optgroup key={group} label={group}>
                          {list.map((team) => (
                            <option key={team.id} value={team.id}>
                              {team.name}{team.kind_label && team.kind_key !== "team" ? ` (${team.kind_label})` : ""}{team.path_slug ? ` · ${team.path_slug}` : ""}
                            </option>
                          ))}
                        </optgroup>
                      ) : (
                        list.map((team) => (
                          <option key={team.id} value={team.id}>
                            {team.name}{team.kind_label && team.kind_key !== "team" ? ` (${team.kind_label})` : ""}
                          </option>
                        ))
                      ),
                    )}
                </select>
                {decision.kind === "unavailable" ? (
                  <p className="text-sm text-muted-foreground">
                    Your teams could not be loaded.{" "}
                    <button
                      type="button"
                      className="underline"
                      onClick={() => setTeamAttempt((n) => n + 1)}
                    >
                      Retry
                    </button>
                    , or create the key without team attribution: its requests
                    will count toward {payerName} but not toward any team, and
                    that cannot be changed later.
                  </p>
                ) : (
                  <p className="text-sm text-muted-foreground">
                    {decision.kind === "loading"
                      ? "Loading your teams…"
                      : decision.kind === "single"
                        ? `Your only team in ${payerName} is selected. The team choice is fixed. Both your personal limits and the shared team budget apply; leaving the team makes this key unusable while membership is absent.`
                        : decision.kind === "declined" && teams?.length === 1
                          ? `This key will have no team attribution in ${payerName}. The choice is fixed; only your personal limits apply.`
                        : `Pick which of your teams in ${payerName} this key reports against, or choose no attribution. The choice is fixed. Both your personal limits and the shared team budget apply; leaving the team makes this key unusable while membership is absent.`}
                  </p>
                )}
              </div>
            )}
            <div className="space-y-2">
              <Label htmlFor="key-agent">Agent (optional)</Label>
              <select
                id="key-agent"
                className="h-10 w-full min-w-0 rounded-md border bg-background px-3 text-sm"
                value={agentType}
                onChange={(e) => setAgentType(e.target.value as AgentType | "")}
              >
                <option value="">Unassigned</option>
                {AGENT_TYPE_OPTIONS.map((o) => (
                  <option key={o.value} value={o.value}>
                    {o.label}
                  </option>
                ))}
              </select>
              {agentType === "custom" && (
                <Input
                  id="key-agent-label"
                  aria-label="Custom agent name"
                  value={agentLabel}
                  maxLength={AGENT_LABEL_MAX}
                  placeholder="For example, Support assistant"
                  onChange={(e) => setAgentLabel(e.target.value)}
                />
              )}
              <p className="text-sm text-muted-foreground">
                Which tool will call through this key, so Agents can group its
                usage. One agent per key; use separate keys for separate
                agents. The assignment grants nothing and can be changed later
                by you; it never changes the payer, class or team.
              </p>
            </div>
            <DialogFooter>
              <Button
                type="button"
                variant="outline"
                disabled={pending}
                onClick={onClose}
              >
                Cancel
              </Button>
              <Button
                type="submit"
                disabled={pending || decision.kind === "loading"}
              >
                {pending ? "Creating…" : "Create API key"}
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  );
}
