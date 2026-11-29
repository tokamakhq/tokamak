import { useCallback, useEffect, useRef, useState } from "react";
import { Link, useLocation, useNavigate } from "@tanstack/react-router";
import {
  Badge,
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  PageHeader,
} from "@tokamak/ui";
import { apiKeyService, usageService } from "@/services/admin-service";
import { useOrganizationStore } from "@/stores/organization-store";
import { useAuth } from "@/stores/auth-store";
import {
  bindingDeadlineNote,
  bindingPresentation,
  explainBindingFailure,
} from "./api-key-binding";
import { formatCount } from "@tokamak/analytics";
import { formatCurrency } from "@/components/admin/usage-limits/shared";
import { getDateRange } from "@/lib/usage-utils";
import { CreateKeyDialog } from "./create-key-dialog";
import {
  analyticsTeamsService,
  type MyTeam,
} from "@/services/analytics-service";
import { ApiSetup } from "./api-setup";
import { AgentAssignmentDialog } from "./agent-assignment-dialog";
import { agentAssignmentEditable, agentAssignmentLabel, agentClassificationSupported } from "./agent-labels";
import { teamAttribution, teamNameOrganizations } from "./team-attribution";

import { keyStatus } from "./api-key-status";

type KeyFilter = "active" | "revoked" | "all";
type Action = {
  key: ApiKey;
  kind: "revoke" | "delete" | "bind";
  organizationId: number;
  organizationName: string;
};

export function ApiKeysTab() {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  return <ScopedApiKeys key={`${userId}:${orgId}`} />;
}
function ScopedApiKeys() {
  const { organizations, activeOrganizationId, isSwitching } =
    useOrganizationStore();
  const user = useAuth((s) => s.user);
  const organization = organizations.find((o) => o.id === activeOrganizationId);
  const location = useLocation();
  const navigate = useNavigate();
  const [keys, setKeys] = useState<ApiKey[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [systemKeys, setSystemKeys] = useState(false);
  const [filter, setFilter] = useState<KeyFilter>("active");
  const [source, setSource] = useState("all");
  const [teams, setTeams] = useState<MyTeam[]>([]);
  const [usage, setUsage] = useState<KeyUsageSummary[] | null>(null);
  const [action, setAction] = useState<Action | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [pending, setPending] = useState(false);
  // The key whose agent assignment is being edited. The Agents page links
  // here with #agent-<key id>; the hash is consumed once the list is loaded.
  const [agentKeyId, setAgentKeyId] = useState<string | null>(null);
  const agentHash = location.hash.startsWith("agent-") ? location.hash.slice("agent-".length) : null;
  const agentKey = keys.find((k) => k.id === (agentKeyId ?? agentHash)) ?? null;
  const alive = useRef(true);
  const request = useRef(0);
  const mutation = useRef(false);
  const createButton = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  const reload = useCallback(() => {
    const id = ++request.current;
    return apiKeyService
      .listApiKeys(systemKeys)
      .then((response) => {
        if (alive.current && id === request.current) {
          setKeys(response.items ?? []);
          setLoadError(null);
        }
      })
      .catch((error: unknown) => {
        if (alive.current && id === request.current)
          setLoadError(
            error instanceof Error
              ? error.message
              : "Keys could not be loaded.",
          );
      })
      .finally(() => {
        if (alive.current && id === request.current) setLoading(false);
      });
  }, [systemKeys]);
  useEffect(() => {
    void reload();
  }, [reload]);
  // Team names are resolved per payer organization: a key keeps its original
  // payer when the browser switches workspaces, so the active organization's
  // roster alone would leave every other key's team unnamed. An organization
  // the user has since left answers 403 and is simply skipped — that key then
  // shows its team id rather than a guessed name.
  const teamOrgs = teamNameOrganizations(keys, activeOrganizationId).join(",");
  useEffect(() => {
    let current = true;
    const orgs = teamOrgs ? teamOrgs.split(",").map(Number) : [];
    if (orgs.length === 0) return;
    Promise.all(
      orgs.map((org) => analyticsTeamsService.myTeams(org).catch((): MyTeam[] => [])),
    ).then((rosters) => {
      if (current) setTeams(rosters.flat());
    });
    return () => {
      current = false;
    };
  }, [teamOrgs]);
  useEffect(() => {
    let current = true;
    const { startDate, endDate } = getDateRange("30d");
    usageService
      .getMyKeyUsage(startDate, endDate)
      .then((result) => {
        if (current) setUsage(result ?? []);
      })
      .catch(() => {});
    return () => {
      current = false;
    };
  }, []);
  const filtered = keys.filter((key) => source === "all" || key.source === source).filter(
    (key) => filter === "all" || keyStatus(key) === filter,
  );
  function review(key: ApiKey, kind: Action["kind"]) {
    setActionError(null);
    setAction({
      key,
      kind,
      organizationId: activeOrganizationId ?? 0,
      organizationName: organization?.name ?? "this organization",
    });
  }
  async function confirm() {
    if (!action || mutation.current) return;
    if (
      useOrganizationStore.getState().isSwitching ||
      useOrganizationStore.getState().activeOrganizationId !==
        action.organizationId
    ) {
      setActionError(
        "Organization changed. Close this review and try again in the intended organization.",
      );
      return;
    }
    mutation.current = true;
    setPending(true);
    setActionError(null);
    try {
      if (action.kind === "bind")
        await apiKeyService.bindApiKey(action.key.id, action.organizationId);
      else if (action.kind === "delete")
        await apiKeyService.permanentDeleteApiKey(action.key.id);
      else await apiKeyService.deleteApiKey(action.key.id);
      if (!alive.current) return;
      setAction(null);
      await reload();
      createButton.current?.focus();
    } catch (error) {
      if (alive.current)
        setActionError(
          action.kind === "bind"
            ? explainBindingFailure(error)
            : error instanceof Error
              ? error.message
              : "The key could not be changed. Try again.",
        );
    } finally {
      mutation.current = false;
      if (alive.current) setPending(false);
    }
  }
  return (
    <div className="min-w-0 space-y-6">
      <PageHeader
        as="h1"
        title="Your API keys"
        description={`Owned by ${user?.name || user?.email || "you"}, across your organizations. Each key keeps its original payer when you switch workspaces.`}
        actions={
          <Button
            ref={createButton}
            disabled={isSwitching || !organization}
            onClick={() =>
              void navigate({ to: "/account/api-keys", hash: "create-key" })
            }
          >
            Create API key
          </Button>
        }
      />
      {!organization && (
        <p role="status">
          Choose or{" "}
          <Link to="/organizations/create" className="underline">
            create an organization
          </Link>{" "}
          before creating a key.
        </p>
      )}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div
          className="flex flex-wrap gap-2"
          role="group"
          aria-label="Key status filter"
        >
          {(["active", "revoked", "all"] as const).map((value) => (
            <Button
              key={value}
              size="sm"
              variant={filter === value ? "default" : "outline"}
              aria-pressed={filter === value}
              onClick={() => setFilter(value)}
            >
              {value[0].toUpperCase() + value.slice(1)}
            </Button>
          ))}
        </div>
        <label className="flex items-center gap-2 text-sm">
          <input
            type="checkbox"
            checked={systemKeys}
            onChange={(e) => {
              setLoading(true);
              setSystemKeys(e.target.checked);
            }}
          />
          Include system keys
        </label>
        <label className="flex items-center gap-2 text-sm">Created by
          <select aria-label="Key source filter" value={source} onChange={(e) => setSource(e.target.value)} className="rounded border p-2">
            <option value="all">All sources</option><option value="manual">Manual</option><option value="cli">CLI</option><option value="system">System</option><option value="keycloak">Keycloak</option>
          </select>
        </label>
        <Button
          variant="outline"
          onClick={() => {
            setLoading(true);
            void reload();
          }}
          disabled={loading}
        >
          Refresh keys
        </Button>
      </div>
      <p className="text-sm text-muted-foreground">
        Keep each personal key private. Optional team attribution still
        identifies you; it does not turn the key into a shared team secret.
        Secrets are available only at creation.
      </p>
      {loadError ? (
        <p role="alert">{loadError} Use Refresh keys to retry.</p>
      ) : loading ? (
        <p role="status">Loading keys…</p>
      ) : filtered.length === 0 ? (
        <div className="rounded-lg border p-6">
          <h2 className="font-medium">
            No {filter === "all" ? "matching" : filter} keys
          </h2>
          <p className="text-sm text-muted-foreground">
            {filter === "active"
              ? "Create a key to connect an application, or choose All to inspect older keys."
              : "Try another status filter or include system keys."}
          </p>
        </div>
      ) : (
        <section aria-label="Your keys" className="space-y-3">
          {filtered.map((key) => {
            const binding = bindingPresentation(key);
            const payer =
              organizations.find((o) => o.id === key.organization_id)?.name ??
              (key.organization_id
                ? `Organization ${key.organization_id}`
                : "Not yet bound");
            const status = keyStatus(key);
            const rowUsage = usage?.find((row) => row.api_key_id === key.id);
            const sameOrg = key.organization_id === activeOrganizationId;
            return (
              <article
                key={key.id}
                className="min-w-0 rounded-lg border p-4 space-y-3"
              >
                <div className="flex flex-wrap items-start justify-between gap-3">
                  <div className="min-w-0">
                    <h2 className="break-words font-semibold">
                      {key.name || "Unnamed key"}
                    </h2>
                    {key.source === "cli" && <p className="text-sm text-muted-foreground">{key.client_name || "Legacy CLI key"}{key.installation_id ? ` · Installation ${key.installation_id}` : " · Installation not recorded"}</p>}
                    <p className="text-sm">
                      Payer: <strong>{payer}</strong>
                    </p>
                  </div>
                  <div className="flex flex-wrap gap-2">
                    <Badge variant="outline">
                      {status[0].toUpperCase() + status.slice(1)}
                    </Badge>
                    <Badge variant="secondary">{key.source || "Unknown source"}</Badge>
                    <Badge variant="secondary">
                      {key.kind === "management"
                        ? "Management only"
                        : "Inference"}
                    </Badge>
                  </div>
                </div>
                <p className="text-sm text-muted-foreground">
                  {binding.state === "bound"
                    ? "Payer bound. Readiness also depends on organization status, model access, credit and applicable budgets."
                    : binding.explanation}{" "}
                  {bindingDeadlineNote(key)}
                </p>
                {agentClassificationSupported(key) && key.kind !== "management" && (
                  <p className="text-sm">
                    Agent: <strong>{agentAssignmentLabel(key)}</strong>
                    {key.agent_type ? (
                      <span className="text-muted-foreground"> · manually assigned · revision {key.agent_revision}</span>
                    ) : (
                      <span className="text-muted-foreground"> · usage appears under Unassigned in Agents</span>
                    )}
                    {agentAssignmentEditable(key, status) && (
                      <>
                        {" "}
                        <Button
                          variant="link"
                          size="sm"
                          className="h-auto p-0"
                          aria-label={`Edit agent for ${key.name}`}
                          onClick={() => setAgentKeyId(key.id)}
                        >
                          {key.agent_type ? "Change agent" : "Assign agent"}
                        </Button>
                      </>
                    )}
                    {key.agent_type ? (
                      <>
                        {" · "}
                        <Link to="/agents/$agentId" params={{ agentId: key.agent_id ?? "none" }} search={{ scope: "me" }} className="underline">
                          View in Agents
                        </Link>
                      </>
                    ) : null}
                  </p>
                )}
                {(() => {
                  const attribution = teamAttribution(key, teams);
                  const usageLink = (
                    <Link
                      to="/analytics"
                      search={{ scope: "me", key: key.id }}
                      className="underline"
                    >
                      View this key’s usage
                    </Link>
                  );
                  if (attribution.mode === "fixed") {
                    return (
                      <p className="text-sm">
                        Team:{" "}
                        <strong>
                          {attribution.name ?? "Attribution enabled (name unavailable)"}
                        </strong>
                        . Its team choice is fixed; leaving that team makes it
                        unusable until membership is restored. {usageLink}
                      </p>
                    );
                  }
                  // A key minted before the team question existed carries no
                  // stored team, yet auth attributes its requests to the
                  // owner's team from live membership (attributed_team_id).
                  // Saying "no team attribution" for such a key was false:
                  // its spend does land on a team on People — it just follows
                  // the owner around instead of being fixed.
                  if (attribution.mode === "derived") {
                    return (
                      <p className="text-sm">
                        Team:{" "}
                        <strong>
                          {attribution.name ?? `Team ${attribution.teamId}`}
                        </strong>
                        <span className="text-muted-foreground">
                          {" "}
                          · derived from your current membership
                        </span>
                        . This key was created before a team could be chosen,
                        so its requests follow the team you belong to rather
                        than a fixed one; create a new key to pin a team.{" "}
                        {usageLink}
                      </p>
                    );
                  }
                  // A key with no team is the silent default, and nothing on this
                  // page used to say so — which is why an organization can run for
                  // months with every team reading $0.00 on People and nobody able
                  // to tell why. The choice cannot be changed on an existing key
                  // (the schema makes default_team_id immutable: revoke
                  // and reissue), so the honest thing to say is what a new key
                  // would do differently.
                  return key.kind !== "management" ? (
                    <p className="text-sm text-muted-foreground">
                      No team attribution: this key’s requests count toward the
                      organization but not toward any team. A key’s team is chosen
                      when it is created and cannot be changed afterwards.
                    </p>
                  ) : null;
                })()}
                {sameOrg && (
                  <p className="text-sm">
                    Your usage in {organization?.name} · last 30 days:{" "}
                    {usage === null
                      ? "unavailable"
                      : rowUsage
                        ? `${formatCount(rowUsage.request_count, "request")} · ${formatCurrency(rowUsage.estimated_cost_usd)} usage cost`
                        : "No requests recorded"}
                    .{" "}
                    <Link
                      to="/analytics"
                      search={{ scope: "me", key: key.id, range: "30d" }}
                      className="underline"
                    >
                      Open usage
                    </Link>
                  </p>
                )}
                <details className="text-sm">
                  <summary className="cursor-pointer text-muted-foreground">
                    Key details
                  </summary>
                  <dl className="mt-2 grid gap-2 sm:grid-cols-2">
                    <div>
                      <dt>Key fingerprint</dt>
                      <dd className="break-all font-mono">
                        {key.prefix ?? "key"}…{key.suffix ?? key.id.slice(-4)}
                      </dd>
                    </div>
                    <div>
                      <dt>Created</dt>
                      <dd>{new Date(key.created_at).toLocaleString()}</dd>
                    </div>
                    {key.default_team_id ? (
                      <div>
                        <dt>Default team ID</dt>
                        <dd>{key.default_team_id}</dd>
                      </div>
                    ) : key.attributed_team_id ? (
                      <div>
                        <dt>Attributed team ID (derived)</dt>
                        <dd>{key.attributed_team_id}</dd>
                      </div>
                    ) : null}
                    <div>
                      <dt>Key ID</dt>
                      <dd className="break-all font-mono">{key.id}</dd>
                    </div>
                  </dl>
                </details>
                <div className="flex flex-wrap gap-2">
                  {binding.canBind && organization && (
                    <Button
                      variant="outline"
                      size="sm"
                      onClick={() => review(key, "bind")}
                    >
                      Bind payer to {organization.name}
                    </Button>
                  )}
                  <Button
                    variant="outline"
                    size="sm"
                    aria-label={`${status === "revoked" ? "Delete" : "Revoke"} key ${key.name}`}
                    onClick={() =>
                      review(key, status === "revoked" ? "delete" : "revoke")
                    }
                  >
                    {status === "revoked" ? "Delete key" : "Revoke key"}
                  </Button>
                </div>
              </article>
            );
          })}
        </section>
      )}
      {organization && <ApiSetup organizationName={organization.name} />}
      {agentKey && organization && (
        <AgentAssignmentDialog
          key={agentKey.id}
          apiKey={agentKey}
          organizationId={organization.id}
          onSaved={async () => {
            setAgentKeyId(null);
            if (agentHash) void navigate({ to: "/account/api-keys", hash: "" });
            await reload();
          }}
          onClose={() => {
            setAgentKeyId(null);
            if (agentHash) void navigate({ to: "/account/api-keys", hash: "" });
          }}
        />
      )}
      {location.hash === "create-key" && organization && (
        <CreateKeyDialog
          organization={organization}
          onCreated={reload}
          onClosedFocus={() => createButton.current?.focus()}
          onClose={() => {
            void navigate({ to: "/account/api-keys", hash: "" });
          }}
        />
      )}
      <Dialog
        open={action !== null}
        onOpenChange={(open) => {
          if (!open && !pending) setAction(null);
        }}
      >
        <DialogContent
          onCloseAutoFocus={(event) => {
            event.preventDefault();
            createButton.current?.focus();
          }}
        >
          <DialogHeader>
            <DialogTitle>
              {action?.kind === "bind"
                ? "Confirm permanent payer"
                : action?.kind === "delete"
                  ? "Delete revoked key"
                  : "Revoke API key"}
            </DialogTitle>
            <DialogDescription>
              {action?.key.name}.{" "}
              {action?.kind === "bind"
                ? `Future requests will use ${action.organizationName} as the permanent payer. Switching organizations will not move this binding.`
                : action?.kind === "delete"
                  ? "Remove this revoked key from your list. This does not erase historical request costs."
                  : "Applications using this key will stop authenticating. Revocation is permanent; create a replacement key if needed."}
            </DialogDescription>
          </DialogHeader>
          {actionError && (
            <p role="alert" className="text-sm text-destructive">
              {actionError}
            </p>
          )}
          <DialogFooter>
            <Button
              variant="outline"
              disabled={pending}
              onClick={() => setAction(null)}
            >
              Cancel
            </Button>
            <Button
              disabled={pending || isSwitching}
              onClick={() => void confirm()}
            >
              {pending
                ? "Saving…"
                : action?.kind === "bind"
                  ? "Confirm payer"
                  : action?.kind === "delete"
                    ? "Delete key"
                    : "Revoke key"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
