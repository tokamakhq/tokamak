import { useCallback, useEffect, useLayoutEffect, useMemo, useState } from "react";
import { Link, useNavigate } from "@tanstack/react-router";
import { Building2, UserCircle, UsersRound } from "lucide-react";
import {
  Button,
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  ToggleGroup,
  ToggleGroupItem,
} from "@tokamak/ui";
import {
  AnalyticsWorkspace,
  type AnalyticsSource,
  type AnalyticsViewState,
  EmptyState,
  ErrorBanner,
  invalidateAnalytics,
  parseViewState,
  serializeViewState,
} from "@tokamak/analytics";

import { MemberFilter } from "@/components/analytics/member-filter";
import { useOrgAgentDirectory } from "@/components/people/people-data";
import { MemberPolicies } from "@/components/analytics/member-policies";
import type { AnalyticsSearch } from "@/components/analytics/analytics-search";
import { shouldFallBackToOwnUsage } from "@/components/analytics/scope-redirect";
import { GenerationInvestigation, RequestEvidence } from "@/components/analytics/generation-investigation";
import { AnalyticsCredentialSource, AnalyticsViewSwitch } from "@/components/providers/analytics-credential-source";
import { useByokAccess } from "@/components/providers/byok-hooks";
import { byokDaysForRange } from "@/components/providers/byok-model";
import { apiKeyService } from "@/services/admin-service";
import {
  type AnalyticsTeamRef,
  analyticsTeamsService,
  meAnalyticsSource,
  orgAnalyticsSource,
  orgMemberAnalyticsAvailable,
  teamAnalyticsSource,
  teamPathLabel,
} from "@/services/analytics-service";
import { organizationBudgetService } from "@/services/usage-limits-service";
import { useAuth } from "@/stores/auth-store";
import {
  resolveActiveOrganization,
  useOrganizationStore,
} from "@/stores/organization-store";
import {
  PlatformPermissions,
  useOrgPermission,
  usePlatformRbacStore,
} from "@/stores/platform-rbac-store";
import { useUIPreferences } from "@/stores/ui-preferences-store";
import { DetailModeToggle } from "@/components/workspace/detail-mode-toggle";

// The ONE usage-analytics page of the customer app. It renders the shared
// @tokamak/analytics workspace at three scope levels — the caller, a team, the
// active organization — and keeps every control in the URL, so a drilled-in
// view is a link.
//
// Scope and entity ride the search params next to the workspace's own state:
//   /analytics?scope=me
//   /analytics?scope=team&team=3
//   /analytics?scope=org&member=7&model=gpt-4o
//
// `team` doubles as the org view's team filter and the team view's entity, on
// purpose: switching an org view drilled into a team over to the Team scope
// keeps looking at that team.

type Scope = "me" | "team" | "org";
// Numbers stay numbers so the router writes `team=1` rather than the
// JSON-quoted `team=%221%22` it uses to preserve a string's type; every
// reader below stringifies.

const SCOPES: Scope[] = ["me", "team", "org"];

// The router serialises a numeric-looking STRING with JSON quotes (`team=%221%22`)
// to keep its type; ids are read back as strings either way, so hand them
// over as numbers and the URL stays `team=1`.
function tidySearch(search: Record<string, string>): AnalyticsSearch {
  const out: AnalyticsSearch = {};
  for (const [k, v] of Object.entries(search))
    out[k] = /^\d+$/.test(v) ? Number(v) : v;
  return out;
}

/** The search record as strings, for everything that reads it. */
function asStrings(search: AnalyticsSearch): Record<string, string> {
  const out: Record<string, string> = {};
  for (const [k, v] of Object.entries(search)) out[k] = String(v);
  return out;
}

function withoutMember(search: AnalyticsSearch): AnalyticsSearch {
  const next = { ...search };
  delete next.member;
  delete next.execution;
  return next;
}

export function AnalyticsPage({ rawSearch, memberId }: { rawSearch: AnalyticsSearch; memberId?: string }) {
  const search = useMemo<Record<string, string>>(() => ({ ...asStrings(rawSearch), ...(memberId ? { member: memberId, scope: "org" } : {}) }), [rawSearch, memberId]);
  const navigate = useNavigate();

  const organizations = useOrganizationStore((s) => s.organizations);
  const organizationsLoaded = useOrganizationStore(
    (s) => s.organizationsLoaded,
  );
  const activeOrganizationId = useOrganizationStore(
    (s) => s.activeOrganizationId,
  );
  const isSwitching = useOrganizationStore((s) => s.isSwitching);
  const fetchOrganizations = useOrganizationStore((s) => s.fetchOrganizations);
  useEffect(() => {
    void fetchOrganizations();
  }, [fetchOrganizations]);
  const activeOrg = resolveActiveOrganization(
    organizations,
    activeOrganizationId,
  );
  const user = useAuth((s) => s.user);
  const depth = useUIPreferences((s) => s.detailMode);

  const contextMatches = Boolean(
    activeOrg && (!search.org || search.org === String(activeOrg.id)),
  );
  useEffect(() => {
    if (activeOrg && !search.org && !memberId)
      void navigate({
        to: "/analytics",
        search: { ...rawSearch, org: activeOrg.id },
        replace: true,
      });
  }, [activeOrg, search.org, rawSearch, navigate, memberId]);

  // The org-admin surface is gated by org.usage_limits.manage AT the active
  // org (R9: permissions, never role names — a billing administrator
  // holds it too). useOrgPermission fails closed until the snapshot is in,
  // so wait for it before choosing a surface. The sidebar's access loader
  // fetches the snapshot; this page renders that sidebar.
  const isOrgAdmin = useOrgPermission(
    PlatformPermissions.OrgUsageLimits,
    activeOrg?.id,
  );
  // The store stamps lastCheckedAt on BOTH outcomes (its TTL needs that), so a
  // USABLE snapshot is one that both ran and did not error. A failed one is
  // not "member" — it is unknown, and choosing a surface on it would silently
  // demote an admin to the member view. So the org and team scopes wait for a
  // usable snapshot, and a failed one shows a banner with a retry instead.
  const rbacChecked = usePlatformRbacStore((s) => s.lastCheckedAt !== null);
  const rbacError = usePlatformRbacStore((s) => s.lastError);
  const loadPlatformAccess = usePlatformRbacStore((s) => s.loadPlatformAccess);
  const rbacReady = rbacChecked && rbacError === null;
  const rbacUnavailable = rbacError !== null;
  const rosterReady = organizationsLoaded && rbacReady;

  // One principal's cached answers must never surface for another: sign-in,
  // org switch and impersonation all change this pair, and each drops the cache
  // (in a layout effect, before the panels below subscribe and fetch).
  const identity = useMemo(
    () => ({
      userId: user?.id ?? "anonymous",
      organizationId: activeOrg?.id ?? null,
    }),
    [user?.id, activeOrg?.id],
  );
  useLayoutEffect(() => {
    invalidateAnalytics();
  }, [identity]);

  // Members may read the organization aggregate unless the organization has
  // opted OUT of member usage transparency (a per-organization feature, on by
  // default, that a platform operator clears); where it is cleared the server
  // answers 403. Probe once so the Organization scope is offered only where it
  // answers. Admins skip the probe: their surface is gated by permission, not
  // by the switch.
  const [probeError, setProbeError] = useState(false);
  const [retry, setRetry] = useState(0);
  const [memberProbe, setMemberProbe] = useState<{
    orgId: number | undefined;
    ok: boolean;
  } | null>(null);
  useEffect(() => {
    // Wait for the roster: before it loads every caller looks like a member,
    // and admins would pay for a probe whose answer they never use.
    if (!rosterReady || isOrgAdmin) return;
    let cancelled = false;
    const orgId = activeOrg?.id;
    orgMemberAnalyticsAvailable()
      .then((ok) => {
        if (!cancelled) {
          setMemberProbe({ orgId, ok });
          setProbeError(false);
        }
      })
      .catch(() => {
        if (!cancelled) setProbeError(true);
      });
    return () => {
      cancelled = true;
    };
  }, [rosterReady, isOrgAdmin, activeOrg?.id, retry]);
  const memberOrgAvailable: boolean | null = isOrgAdmin
    ? true
    : memberProbe && memberProbe.orgId === activeOrg?.id
      ? memberProbe.ok
      : null;
  const orgAvailable = memberOrgAvailable === true;

  // Teams for the picker: admins see the org's teams, members their own. The
  // roster is stored WITH the identity it was loaded for and read only while
  // that identity is current, so an org switch or an impersonation never shows
  // the previous principal's team names or builds a source from a stale team.
  const [teamState, setTeamState] = useState<{
    identity: typeof identity;
    teams: AnalyticsTeamRef[];
    members: AnalyticsTeamRef[];
    failed?: boolean;
  } | null>(null);
  useEffect(() => {
    if (!rosterReady) return;
    let cancelled = false;
    const forIdentity = identity;
    const load = isOrgAdmin
      ? organizationBudgetService(activeOrg!.id).getWorkspace!().then((r) => ({
          teams: r.targets
            .filter((t) => t.scope_kind === "team")
            .map((t) => ({ id: t.id, name: t.name })),
          members: r.targets
            .filter((t) => t.scope_kind === "user")
            .map((t) => ({ id: t.id, name: t.name })),
        }))
      : analyticsTeamsService
          .myTeams()
          .then((r) => ({
            teams: r
              .filter((t) => t.organization_id === activeOrg?.id)
              .map((t) => ({ id: t.id, name: teamPathLabel(t) })),
            members: [],
          }));
    load
      .then((list) => {
        if (!cancelled) setTeamState({ identity: forIdentity, ...list });
      })
      .catch(() => {
        if (!cancelled)
          setTeamState({ identity: forIdentity, teams: [], members: [], failed: true });
      });
    return () => {
      cancelled = true;
    };
  }, [rosterReady, identity, isOrgAdmin, activeOrg, retry]);
  const teamFailed = teamState?.identity === identity && teamState.failed;
  const teams =
    teamState && teamState.identity === identity ? teamState.teams : null;
  // The server labels a member by display name, else the local part of
  // whatever address it holds, so an account provisioned without a name reads
  // as "do" rather than "Member 193934". This used to patch that up for the
  // CALLER's row alone by substituting their full email — which would now make
  // the signed-in user the one full address in an otherwise consistent list.
  const members =
    teamState && teamState.identity === identity ? teamState.members : null;
  // Minimal spending-target identities are available to usage administrators,
  // including delegated billing admins, without reading the member directory.
  // Unlike usage breakdown labels, these also cover members with no activity.
  const memberLabels = useMemo(
    () => new Map(members?.map((member) => [String(member.id), member.name.trim()])),
    [members],
  );
  // The organization's agents by backing principal: an agent is not a member
  // (no spending target names it), so its leaderboard row is named here and
  // opens the agent rather than a member page.
  const agentDirectory = useOrgAgentDirectory(activeOrg?.id, isOrgAdmin && contextMatches);
  const agentOptions = useMemo(
    () => [...agentDirectory.values()].map((agent) => ({ id: agent.principal_user_id, name: agent.name })),
    [agentDirectory],
  );

  // The caller's own keys label the API-key dimension. Names are resolved
  // LAZILY, for the ids a breakdown actually shows, in one small request per
  // unseen batch — never by downloading the caller's whole inventory, which on
  // a production account runs to thousands of expired CLI keys. Labels are
  // stored WITH the identity they were fetched for and used only while that
  // identity is current, so one principal's key names never label another's
  // rows — without a synchronous reset inside an effect.
  //
  // Each id is "pending" while its request is in flight (so two breakdowns
  // that land together — the Top API keys panel and the breakdown tab — do
  // not fetch it twice), "unknown" when the server did not return it (not the
  // caller's key, or gone), or carries its name — an empty name included.
  type KeyLabelEntry = { state: "pending" } | { state: "unknown" } | { state: "known"; name: string };
  const [keyLabels, setKeyLabels] = useState<{
    identity: typeof identity;
    labels: Map<string, KeyLabelEntry>;
  }>(() => ({ identity, labels: new Map() }));
  const knownKeyLabels = keyLabels.identity === identity ? keyLabels.labels : undefined;
  const resolveKeyLabels = useCallback((ids: string[]) => {
    const forIdentity = identity;
    const unknown = [...new Set(ids)].filter((id) => id && id !== "none" && !knownKeyLabels?.has(id));
    if (unknown.length === 0) return;
    // A write for THIS identity only: a response that lands after the user
    // switched identity must not resurrect the previous principal's slot.
    const mergeFor = (apply: (labels: Map<string, KeyLabelEntry>) => void, allowFresh: boolean) =>
      setKeyLabels((prev) => {
        if (prev.identity !== forIdentity && !allowFresh) return prev;
        const labels = new Map(prev.identity === forIdentity ? prev.labels : []);
        apply(labels);
        return { identity: forIdentity, labels };
      });
    mergeFor((labels) => {
      for (const id of unknown) if (!labels.has(id)) labels.set(id, { state: "pending" });
    }, true);
    // The endpoint takes at most 200 ids per request; a wider breakdown is
    // resolved in as many requests as it needs rather than left half-named.
    for (let start = 0; start < unknown.length; start += 200) {
      const batch = unknown.slice(start, start + 200);
      apiKeyService
        .listApiKeys(true, { ids: batch })
        .then((res) => {
          mergeFor((labels) => {
            const named = new Set<string>();
            for (const key of res.items ?? []) {
              labels.set(key.id, { state: "known", name: key.name });
              named.add(key.id);
            }
            for (const id of batch) if (!named.has(id) && labels.get(id)?.state === "pending") labels.set(id, { state: "unknown" });
          }, false);
        })
        .catch(() => {
          // Forget the in-flight marks so the next view can retry.
          mergeFor((labels) => {
            for (const id of batch) if (labels.get(id)?.state === "pending") labels.delete(id);
          }, false);
        });
    }
  }, [identity, knownKeyLabels]);
  const keyLabel = useCallback(
    (id: string) => {
      const entry = knownKeyLabels?.get(id);
      return entry?.state === "known" ? entry.name : undefined;
    },
    [knownKeyLabels],
  );

  const requestedScope = SCOPES.includes(search.scope as Scope)
    ? (search.scope as Scope)
    : undefined;
  const scope: Scope = requestedScope ?? (isOrgAdmin ? "org" : "me");
  const effectiveScope: Scope = scope;

  // A legacy redirect or an old bookmark may ask for the organization scope a
  // member does not have (the organization has opted out of member usage
  // transparency). Land them on their own usage instead of a notice; the
  // decision itself lives in shouldFallBackToOwnUsage, where it is tested.
  useEffect(() => {
    if (shouldFallBackToOwnUsage({ contextMatches, requestedScope, memberOrgAvailable, memberId }))
      void navigate({
        to: "/analytics",
        search: { ...rawSearch, scope: "me" },
        replace: true,
      });
  }, [contextMatches, requestedScope, memberOrgAvailable, memberId, rawSearch, navigate]);

  const teamId = search.team ? Number(search.team) : undefined;
  const selectedTeam = useMemo(() => {
    if (!teams || teams.length === 0) return undefined;
    return teamId === undefined ? teams[0] : teams.find((t) => t.id === teamId);
  }, [teams, teamId]);

  // Org and team sources depend on the caller's role, so neither is built
  // before the roster answers: a first render that assumed "member" would
  // fire four requests at the member surface and then throw them away.
  const baseSource: AnalyticsSource | null = useMemo(() => {
    if (!contextMatches || isSwitching || (!rosterReady && !requestedScope) || (memberId && (!isOrgAdmin || !search.org || !/^[1-9]\d*$/.test(memberId)))) return null;
    switch (effectiveScope) {
      case "me":
        return meAnalyticsSource(identity, keyLabel);
      case "org":
        return rosterReady && orgAvailable
          ? orgAnalyticsSource(identity, {
              admin: isOrgAdmin,
              orgName: activeOrg?.name,
            })
          : null;
      case "team":
        return rosterReady && selectedTeam
          ? teamAnalyticsSource(identity, selectedTeam, { admin: isOrgAdmin })
          : null;
    }
  }, [
    requestedScope,
    contextMatches,
    isSwitching,
    orgAvailable,
    effectiveScope,
    identity,
    keyLabel,
    rosterReady,
    isOrgAdmin,
    activeOrg?.name,
    selectedTeam,
    memberId,
    search.org,
  ]);
  const source = useMemo<AnalyticsSource | null>(() => baseSource && ({
    ...baseSource,
    key: memberId ? `${baseSource.key}:member:${memberId}` : baseSource.key,
    dimensions: memberId ? baseSource.dimensions.filter((dimension) => dimension !== "user") : baseSource.dimensions,
    labelFor: (dimension, key) =>
      (isOrgAdmin && dimension === "user" ? memberLabels.get(key) || agentDirectory.get(key)?.name : undefined)
      || (dimension === "api_key" ? keyLabel(key) : undefined)
      || baseSource.labelFor?.(dimension, key),
    // On the personal view every API-key breakdown that lands names the keys
    // it shows, so their labels are fetched for exactly those ids (see
    // resolveKeyLabels). The lookup answers only the caller's own keys, so
    // the org and team views — whose rows are mostly other members' keys —
    // never ask, exactly as before this labeler existed.
    breakdown: async (query, by, options, signal) => {
      const page = await baseSource.breakdown(query, by, options, signal);
      if (by === "api_key" && effectiveScope === "me") resolveKeyLabels(page.rows.map((row) => row.key));
      return page;
    },
  }), [baseSource, isOrgAdmin, memberLabels, agentDirectory, memberId, keyLabel, resolveKeyLabels, effectiveScope]);

  const state = useMemo(() => parseViewState({ ...(search.tab === "leaderboard" ? { metric: "cost", sort: "cost", by: "user" } : {}), ...search }), [search]);

  const setSearch = useCallback(
    (next: Record<string, string>) => {
      const nextSearch = tidySearch({
          ...next,
          ...(activeOrg ? { org: String(activeOrg.id) } : {}),
          ...(memberId ? { member: memberId, scope: "org" } : {}),
        });
      if (memberId) void navigate({ to: "/analytics/members/$memberId", params: { memberId }, search: nextSearch, replace: true });
      else void navigate({ to: "/analytics", search: nextSearch, replace: true });
    },
    [navigate, activeOrg, memberId],
  );

  const onStateChange = useCallback(
    (patch: Partial<AnalyticsViewState>) => {
      const nextState: AnalyticsViewState = {
        ...state,
        ...patch,
        filters: patch.filters ?? state.filters,
      };
      const next: Record<string, string> = { ...serializeViewState(nextState) };
      if (search.scope) next.scope = search.scope;
      // In the team scope the team is the entity, not a filter; keep it.
      if (effectiveScope === "team" && selectedTeam && !next.team)
        next.team = String(selectedTeam.id);
      setSearch(next);
    },
    [state, search.scope, effectiveScope, selectedTeam, setSearch],
  );

  const switchScope = (next: Scope) => {
    const carried: Record<string, string> = {};
    // Range and metric travel across scopes; filters do not (each level has
    // its own vocabulary and the workspace would drop the rest anyway).
    for (const k of ["range", "start", "end", "granularity", "metric", "tab"]) {
      if (search[k]) carried[k] = search[k];
    }
    if (next === "team") {
      const team = teams?.find((t) => t.id === teamId)?.id ?? selectedTeam?.id ?? teams?.[0]?.id;
      if (team) carried.team = String(team);
    }
    setSearch({ ...carried, scope: next });
  };

  // Credential source (BYOK): who served the organization's requests and what
  // reached its credit. Offered on the organization scope only, where the
  // organization switched `byok` on and the caller may read the split
  // (org.admin or org.billing.view at the active organization).
  const byok = useByokAccess();
  const credentialSourceAvailable = !memberId && contextMatches && effectiveScope === "org" && Boolean(activeOrg) && byok.enabled && byok.canViewUsage;
  const credentialSourceView = credentialSourceAvailable && search.view === "credential-source";
  const setView = (view: "usage" | "credential-source") => {
    const next = { ...search };
    if (view === "credential-source") next.view = view;
    else delete next.view;
    setSearch(next);
  };

  const description = memberId
    ? `Usage attributed to this member in ${activeOrg?.name ?? "this organization"}. Activity under their keys can include automation.`
    : effectiveScope === "me"
      ? `Your requests in ${activeOrg?.name ?? "this organization"}, across your API keys: volume, tokens, usage cost, latency and outcomes.`
      : effectiveScope === "team"
        ? selectedTeam
          ? `Everything attributed to ${selectedTeam.name}, by member, key and model.`
          : "Usage attributed to the selected team."
        : activeOrg
          ? `Spend and requests across ${activeOrg.name}, by team, member, key and model.`
          : "Spend and requests across your organization.";

  const header = memberId ? undefined : (
    <div
      className="flex flex-wrap items-center gap-2"
      data-testid="analytics-scope"
    >
      <ToggleGroup
        type="single"
        variant="segmented"
        size="sm"
        value={effectiveScope}
        onValueChange={(v) => {
          if (v) switchScope(v as Scope);
        }}
        aria-label="Scope"
      >
        <ToggleGroupItem value="me" aria-label="My usage">
          <UserCircle className="size-4" aria-hidden />
          Me
        </ToggleGroupItem>
        {(teams === null || teams.length > 0) && (
          <ToggleGroupItem
            value="team"
            aria-label="Team usage"
            disabled={teams !== null && teams.length === 0}
          >
            <UsersRound className="size-4" aria-hidden />
            Team
          </ToggleGroupItem>
        )}
        {orgAvailable && (
          <ToggleGroupItem value="org" aria-label="Organization usage">
            <Building2 className="size-4" aria-hidden />
            Organization
          </ToggleGroupItem>
        )}
      </ToggleGroup>
      {isOrgAdmin && contextMatches && source?.filterKeys.includes("userId") && (
        <MemberFilter
          members={members}
          agents={agentOptions}
          selectedId={search.member}
          failed={Boolean(teamFailed)}
          onRetry={() => setRetry((n) => n + 1)}
          onChange={(member) => {
            const next = { ...search };
            if (member) next.member = member;
            else delete next.member;
            setSearch(next);
          }}
        />
      )}
      {effectiveScope === "team" && teams && teams.length > 0 && (
        <Select
          value={selectedTeam ? String(selectedTeam.id) : ""}
          onValueChange={(v) =>
            setSearch({ ...search, scope: "team", team: v })
          }
        >
          <SelectTrigger size="sm" aria-label="Team" className="min-w-[180px]">
            <SelectValue placeholder="Choose a team" />
          </SelectTrigger>
          <SelectContent>
            {teams.map((t) => (
              <SelectItem key={t.id} value={String(t.id)}>
                {t.name}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      )}
    </div>
  );

  return (
    <div className="space-y-6">
      {memberId && <Link to="/analytics" search={{ ...withoutMember(rawSearch), tab: "leaderboard", by: "user", scope: "org", metric: state.metric, sort: state.metric }} className="inline-flex text-sm text-primary hover:underline">← Back to leaderboard</Link>}
      <PageHeader as="h1" title={memberId ? memberLabels.get(memberId) || agentDirectory.get(memberId)?.name || (members === null ? "Loading member…" : `Member name unavailable (#${memberId})`) : "Analytics"} description={description} actions={<DetailModeToggle />} />
      {memberId && <p className="text-sm text-muted-foreground">{agentDirectory.has(memberId) ? <>Agent · {activeOrg?.name} · Usage details · <Link to="/agents/$agentId" params={{ agentId: agentDirectory.get(memberId)!.id }} className="underline">Open agent</Link></> : <>Member #{memberId} · {activeOrg?.name} · Usage details</>}</p>}
      {memberId && !search.org && <p role="alert">This member link needs an organization. Open the member from the leaderboard in the intended workspace.</p>}
      {memberId && !/^[1-9]\d*$/.test(memberId) && <p role="alert">This member identifier is invalid.</p>}
      {memberId && rbacReady && !isOrgAdmin && <p role="alert">Organization usage permission is required to inspect another member. Platform permissions do not grant this access.</p>}
      <p className="text-sm text-muted-foreground">
        Usage cost is the reported cost of requests in this view. It is separate
        from wallet charges, purchased credit and budget headroom.{" "}
        <Link to={isOrgAdmin && effectiveScope !== "me" ? "/admin/organization/limits" : "/settings/usage"} className="underline">
          Review current budgets & limits
        </Link>
        .
      </p>
      {!contextMatches && activeOrg && (
        <div role="status" className="space-y-2 rounded-lg border p-4">
          <p>
            This link belongs to a different organization. Your current
            workspace is {activeOrg.name}. Switch workspaces using the
            organization menu, or open this workspace’s usage below.
          </p>
          <Button onClick={() => switchScope(scope)}>
            Show {activeOrg.name} usage
          </Button>
        </div>
      )}
      {probeError && (
        <ErrorBanner
          message="Organization usage access could not be checked."
          onRetry={() => setRetry((n) => n + 1)}
        />
      )}
      {teamFailed && (
        <ErrorBanner
          message={isOrgAdmin
            ? "Member and team names could not be loaded. Your filters still apply. Retry to load names."
            : "Team names could not be loaded. This does not mean there are no teams."}
          onRetry={() => setRetry((n) => n + 1)}
        />
      )}
      {contextMatches &&
        effectiveScope === "org" &&
        memberOrgAvailable === false && (
          <div role="status">
            <p>You do not have organization-wide usage access here.</p>
            <Button variant="link" onClick={() => switchScope("me")}>
              View your own usage
            </Button>
          </div>
        )}
      {contextMatches &&
        effectiveScope === "team" &&
        teams &&
        !teamFailed &&
        teamId !== undefined &&
        !selectedTeam && (
          <p role="status">
            The selected team is unavailable in this organization. Choose an
            available team using the selector.
          </p>
        )}
      {rbacUnavailable && (
        <ErrorBanner
          message="Could not load your permissions, so the organization and team views are unavailable until they are."
          onRetry={() => void loadPlatformAccess(true)}
        />
      )}
      {credentialSourceAvailable && (
        <AnalyticsViewSwitch view={credentialSourceView ? "credential-source" : "usage"} onView={setView} />
      )}
      {credentialSourceView && activeOrg ? (
        <div className="space-y-4">
          {header}
          <AnalyticsCredentialSource orgId={activeOrg.id} days={byokDaysForRange(search.range)} onRange={(range) => setSearch({ ...search, range })} />
        </div>
      ) : source ? (
        <AnalyticsWorkspace
          source={source}
          state={state}
          onStateChange={onStateChange}
          memberDetail={Boolean(memberId)}
          enableEfficiency
          leaderboardMembers={members ?? undefined}
          onOpenMember={isOrgAdmin && effectiveScope === "org" && !memberId ? (id) => {
            // An agent opens its own page; one the directory no longer lists
            // (deleted) falls back to the member view of its usage.
            const agent = agentDirectory.get(id);
            if (agent) void navigate({ to: "/agents/$agentId", params: { agentId: agent.id } });
            else void navigate({ to: "/analytics/members/$memberId", params: { memberId: id }, search: { ...withoutMember(rawSearch), org: activeOrg!.id, scope: "org", tab: "overview" } });
          } : undefined}
          policyContent={memberId && activeOrg && user ? <MemberPolicies key={`${user.id}:${activeOrg.id}:${memberId}`} userId={user.id} organizationId={activeOrg.id} memberId={memberId} /> : undefined}
          header={header}
          requestTools={!memberId && isOrgAdmin && effectiveScope === "org" && activeOrg && user ? <GenerationInvestigation key={`${user.id}:${activeOrg.id}:${search.execution ?? ""}`} identity={{ userId: user.id, organizationId: activeOrg.id }} organizationName={activeOrg.name} initialExecutionId={search.execution} /> : undefined}
          renderRequestEvidence={activeOrg && user ? (row) => <RequestEvidence key={row.execution_id || row.id} row={row} identity={{ userId: user.id, organizationId: activeOrg.id }} /> : undefined}
          onInspectExecution={isOrgAdmin && effectiveScope === "org" ? (execution) => { void navigate({ to: "/analytics", search: { ...rawSearch, org: activeOrg!.id, member: memberId ?? search.member, scope: "org", tab: "requests", execution } }); } : undefined}
          depth={depth}
        />
      ) : (
        <div className="space-y-4">
          {header}
          {effectiveScope === "team" &&
            rosterReady &&
            teams !== null &&
            teams.length === 0 &&
            !teamFailed && (
              <EmptyState
                title="You are not on a team yet"
                description="Team analytics show requests explicitly attributed to a team. Ask an organization admin to add you to one."
              />
            )}
        </div>
      )}
    </div>
  );
}
