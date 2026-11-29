import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { BreakdownPage, BreakdownRow, Totals } from "@tokamak/analytics";
import { isAgentRow, parseNumber } from "@tokamak/analytics";
import {
  organizationActiveService,
  organizationTeamsService,
  type OrgTeam,
  type OrgTeamKind,
  type OrgTeamMember,
} from "@/services/admin-service";
import { analyticsTeamsService, type MyTeam } from "@/services/analytics-service";
import { agentService, type ManagedAgent } from "@/services/agent-service";
import { agentsByPrincipal } from "@/components/agents/managed-agents-model";

// Directory loading for People. Membership is loaded INDEPENDENTLY of usage
// so inactive members stay visible, and every list is fetched once per
// scope — one request per directory, one per expanded team — never one per
// member. Each hook returns the loaded/failed/pending triple so the tables
// can render distinct states rather than an empty list that looks like "no
// members".

export interface Loaded<T> {
  data: T | null;
  loading: boolean;
  error: string | null;
  reload: () => void;
}

function errorText(e: unknown): string {
  if (e && typeof e === "object" && "message" in e) {
    const m = (e as { message?: unknown }).message;
    if (typeof m === "string" && m.trim()) return m;
  }
  return e instanceof Error ? e.message : "Something went wrong";
}

export function useLoaded<T>(load: () => Promise<T>, deps: unknown[], enabled = true): Loaded<T> {
  const [state, setState] = useState<{ data: T | null; loading: boolean; error: string | null }>({ data: null, loading: enabled, error: null });
  const [attempt, setAttempt] = useState(0);
  const generation = useRef(0);
  useEffect(() => {
    if (!enabled) return;
    const gen = ++generation.current;
    setState((s) => ({ ...s, loading: true, error: null }));
    load()
      .then((data) => {
        if (gen === generation.current) setState({ data, loading: false, error: null });
      })
      .catch((e: unknown) => {
        if (gen === generation.current) setState((s) => ({ ...s, loading: false, error: errorText(e) }));
      });
    return () => {
      generation.current++;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...deps, attempt, enabled]);
  const reload = useCallback(() => setAttempt((n) => n + 1), []);
  return { ...state, reload };
}

/** Every team of the active organization (org.members.view). */
export function useTeamsDirectory(orgId: number | null | undefined): Loaded<OrgTeam[]> {
  return useLoaded(() => organizationTeamsService.list().then((r) => (r.data ?? []).filter((t) => !t.archived)), [orgId], Boolean(orgId));
}

/** The team kinds the organization may label a team with (system + its own). */
export function useTeamKinds(orgId: number | null | undefined): Loaded<OrgTeamKind[]> {
  return useLoaded(() => organizationTeamsService.listKinds().then((r) => (r.data ?? []).filter((k) => !k.archived)), [orgId], Boolean(orgId));
}

/** Every member of the active organization (org.members.view). */
export function useOrgMembers(orgId: number | null | undefined, enabled = true): Loaded<OrganizationMember[]> {
  return useLoaded(() => organizationActiveService.listMembers().then((r) => r.data ?? []), [orgId], Boolean(orgId) && enabled);
}

/**
 * The active organization's agents keyed by backing principal (the user id an
 * agent's usage rows carry), so member lists can name an agent and link to
 * it. Every member may list agents (org.members.view). Empty while loading,
 * on failure, and for a listing that belongs to another organization.
 */
export function useOrgAgentDirectory(orgId: number | null | undefined, enabled = true): Map<string, ManagedAgent> {
  const loaded = useLoaded(() => agentService.list(), [orgId], Boolean(orgId) && enabled);
  return useMemo(() => agentsByPrincipal(loaded.data, orgId), [loaded.data, orgId]);
}

/** The teams the caller is on in the active organization (member usage scope). */
export function useMyTeams(orgId: number | null | undefined): Loaded<MyTeam[]> {
  return useLoaded(() => analyticsTeamsService.myTeams().then((teams) => teams.filter((t) => t.organization_id === orgId)), [orgId], Boolean(orgId));
}

/** One team's complete roster; with includeDescendants, the rosters of its whole subtree. */
export function useTeamRoster(teamId: number | null, orgId: number | null | undefined, includeDescendants = false): Loaded<OrgTeamMember[]> {
  return useLoaded(() => organizationTeamsService.listMembers(teamId as number, { includeDescendants }).then((r) => r.data ?? []), [teamId, orgId, includeDescendants], teamId !== null && Boolean(orgId));
}

export interface TeamRosters {
  /** One entry per currently expanded team. Rebuilt each render; do not use as a dependency. */
  byTeam: Record<number, Loaded<OrgTeamMember[]>>;
  /**
   * Drop what is known about a team's roster, refetching now if it is on screen.
   *
   * STABLE ACROSS RENDERS, and that is the point: it is the dependency the
   * mutation layer builds its callbacks from. `byTeam` is a fresh object every
   * render, so anything memoised against it never actually memoises.
   *
   * Invalidating a COLLAPSED team matters as much as a visible one. Rosters are
   * cached by team id and never refetched once requested, so a team that was
   * expanded earlier in the session and then received a moved member would show
   * its old roster — without that person — the next time it is opened.
   */
  invalidate: (teamId: number) => void;
}

/**
 * Rosters for every EXPANDED team, fetched once each and kept while the page
 * lives, so collapsing and re-expanding a team (or changing the period) does
 * not refetch its membership.
 */
export function useTeamRosters(teamIds: number[], orgId: number | null | undefined): TeamRosters {
  const [rosters, setRosters] = useState<Record<number, { data: OrgTeamMember[] | null; loading: boolean; error: string | null }>>({});
  const requested = useRef(new Set<number>());
  const wantedKey = teamIds.join(",");
  // Bumped by invalidate() to re-run the fetch effect without changing which
  // teams are wanted.
  const [generation, setGeneration] = useState(0);
  const load = useCallback((teamId: number) => {
    setRosters((prev) => ({ ...prev, [teamId]: { data: prev[teamId]?.data ?? null, loading: true, error: null } }));
    organizationTeamsService
      .listMembers(teamId)
      .then((r) => setRosters((prev) => ({ ...prev, [teamId]: { data: r.data ?? [], loading: false, error: null } })))
      .catch((e: unknown) => setRosters((prev) => ({ ...prev, [teamId]: { data: prev[teamId]?.data ?? null, loading: false, error: errorText(e) } })));
  }, []);
  // Forgetting the team is the whole mechanism: the effect below re-requests
  // anything wanted that is not in `requested`, so an EXPANDED team refetches
  // immediately, and a COLLAPSED one is simply fetched fresh the next time it is
  // opened instead of replaying a cache that predates the change.
  const invalidate = useCallback((teamId: number) => {
    requested.current.delete(teamId);
    setGeneration((g) => g + 1);
  }, []);
  useEffect(() => {
    for (const id of teamIds) {
      if (!requested.current.has(id)) {
        requested.current.add(id);
        load(id);
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [wantedKey, generation, load]);
  // Organization changes drop everything: a roster belongs to one org.
  useEffect(() => {
    requested.current = new Set();
    setRosters({});
  }, [orgId]);
  const byTeam: Record<number, Loaded<OrgTeamMember[]>> = {};
  for (const id of teamIds) {
    const r = rosters[id] ?? { data: null, loading: true, error: null };
    byTeam[id] = { ...r, reload: () => load(id) };
  }
  return { byTeam, invalidate };
}

// ── Directory ordering ───────────────────────────────────────────────────

/**
 * Directory order: by display name (name, else e-mail), case-insensitively;
 * rows with neither — the client's "User <id>" fallback — sort last, by id,
 * instead of floating to the top as empty strings do under a plain compare.
 */
export function compareMembersByName(a: Pick<OrganizationMember, "name" | "email" | "user_id">, b: Pick<OrganizationMember, "name" | "email" | "user_id">): number {
  const la = (a.name || a.email || "").trim();
  const lb = (b.name || b.email || "").trim();
  if (!la || !lb) {
    if (la) return -1;
    if (lb) return 1;
    return a.user_id - b.user_id;
  }
  return la.localeCompare(lb, undefined, { sensitivity: "base" }) || a.user_id - b.user_id;
}

// ── Team attribution ─────────────────────────────────────────────────────

/**
 * True when the organization has traffic in the period and none of it is
 * attributed to any team.
 *
 * That state is not "every team did no work": a request is attributed from the
 * API key that made it, and a key's team is chosen when the key is created and
 * fixed afterwards. An organization whose keys were all
 * created without a team therefore shows every team at zero forever, which
 * reads as a broken page rather than as a configuration nobody set.
 *
 * Deliberately false while usage is loading or failed, and false when even one
 * team has a request: a partially attributed organization is working, and the
 * footnote under the table carries the unattributed remainder.
 *
 * It is also false when the breakdown that answers "which teams have usage" was
 * TRUNCATED. That page is fetched sorted by cost with a limit, and a team
 * missing from it reads as zero here — so in an organization with more teams
 * than the page holds, a team ranked outside it by cost could carry requests
 * while this function claimed nothing was attributed at all. The claim is
 * absolute ("no usage is attributed to a team"), so it may only be made from a
 * complete answer; a truncated page falls back to the footnote, which states a
 * number rather than a universal.
 */
export function noUsageAttributedToAnyTeam(input: {
  canViewUsage: boolean;
  loading: boolean;
  failed: boolean;
  /** Requests per team, read from the breakdown page. */
  teamRequestCounts: number[];
  unattributedRequests: number;
  /** Rows the breakdown returned, and how many the dimension has in total. */
  breakdownRows: number;
  breakdownTotal: number;
}): boolean {
  const { canViewUsage, loading, failed, teamRequestCounts, unattributedRequests } = input;
  if (!canViewUsage || loading || failed) return false;
  if (teamRequestCounts.length === 0 || unattributedRequests <= 0) return false;
  if (input.breakdownTotal > input.breakdownRows) return false;
  return teamRequestCounts.every((requests) => requests === 0);
}

// ── Usage joins ──────────────────────────────────────────────────────────

export interface UsageFigures {
  requests: number;
  tokens: number;
  cost: number;
  lastActiveAt?: string;
}

export function figuresFrom(row: BreakdownRow | undefined): UsageFigures | null {
  if (!row) return null;
  return { requests: row.request_count, tokens: row.total_tokens, cost: parseNumber(row.estimated_cost_usd), lastActiveAt: row.last_active_at };
}

export function totalsFigures(totals: Totals | undefined): UsageFigures | null {
  if (!totals) return null;
  return { requests: totals.request_count, tokens: totals.total_tokens, cost: parseNumber(totals.estimated_cost_usd) };
}

/** Index a breakdown page by row key. */
export function indexBreakdown(page: BreakdownPage | undefined): Map<string, BreakdownRow> {
  const out = new Map<string, BreakdownRow>();
  for (const row of page?.rows ?? []) out.set(row.key, row);
  return out;
}

/** Share of a whole, 0..1, or null when the whole is zero. */
export function shareOf(part: number, whole: number): number | null {
  return whole > 0 ? part / whole : null;
}

/**
 * A short, evidence-based insight for a row. Descriptive only: it reports
 * observed usage facts and never rates a person or a team.
 */
export function usageInsight(figures: UsageFigures | null, share: number | null, scopeLabel: string): string {
  if (!figures) return "Usage not loaded";
  if (figures.requests === 0) return "No requests in this period";
  const parts: string[] = [];
  if (share !== null) parts.push(`${(share * 100).toFixed(share >= 0.1 ? 0 : 1)}% of ${scopeLabel} cost`);
  parts.push(`${formatUnitCost(figures)} per request`);
  return parts.join(" · ");
}

export function formatUnitCost(figures: UsageFigures): string {
  if (figures.requests === 0) return "—";
  const unit = figures.cost / figures.requests;
  return unit < 0.01 ? `$${unit.toFixed(4)}` : `$${unit.toFixed(2)}`;
}

/** An agent with usage in the period, listed beside the directory's members. */
export interface AgentEntry {
  kind: "agent";
  key: string;
  name: string;
  /** The agent's id (sa_…) when the agent directory still lists it. */
  agentId?: string;
  row: BreakdownRow;
}

/**
 * The agents with usage in the period: rows the server marks as agents, named
 * from the agent directory when it lists them (the current name) and from the
 * server label otherwise (a deleted agent keeps its usage).
 */
export function agentEntries(usageByUser: Map<string, BreakdownRow>, memberIds: Set<string>, agents?: Map<string, ManagedAgent>): AgentEntry[] {
  const out: AgentEntry[] = [];
  for (const [key, row] of usageByUser) {
    if (memberIds.has(key)) continue;
    const agent = agents?.get(key);
    if (!agent && !isAgentRow(row)) continue;
    out.push({ kind: "agent", key, name: agent?.name || row.label || `Agent ${key}`, agentId: agent?.id, row });
  }
  return out.sort((a, b) => parseNumber(b.row.estimated_cost_usd) - parseNumber(a.row.estimated_cost_usd) || a.name.localeCompare(b.name));
}
