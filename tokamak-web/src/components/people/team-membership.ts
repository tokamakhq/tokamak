import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "@tokamak/ui";
import { organizationTeamsService, type OrgTeam, type OrgTeamMember } from "@/services/admin-service";

// Membership editing for the People > Teams table.
//
// The table itself stays presentational: everything that WRITES lives here, so
// the roster rendering and the mutations can be read — and tested — apart.
//
// Roles are admin and member only. Owner is deliberately absent: the backend
// refuses it through the member endpoint so core's teams.owner_id and auth's
// owner assignment cannot drift, and ownership moves through the transfer
// endpoint instead. The same rule makes the owner un-removable, which is why
// every mutation below asks canEdit() first rather than letting the server
// answer with a 400 the reader has to interpret.

export type AssignableRole = "admin" | "member";
export const ASSIGNABLE_ROLES: AssignableRole[] = ["admin", "member"];

/** MIME type carrying {teamId,userId} from a roster row to a team row. */
export const MEMBER_DRAG_TYPE = "application/x-tokamak-team-member";

export interface MemberDragPayload {
  teamId: number;
  userId: number;
}

/** Reads a drag payload, returning null for anything not dragged from this table. */
export function readMemberDrag(dt: DataTransfer | null): MemberDragPayload | null {
  if (!dt) return null;
  const raw = dt.getData(MEMBER_DRAG_TYPE);
  if (!raw) return null;
  try {
    const parsed: unknown = JSON.parse(raw);
    if (parsed && typeof parsed === "object") {
      const { teamId, userId } = parsed as Partial<MemberDragPayload>;
      if (typeof teamId === "number" && typeof userId === "number") return { teamId, userId };
    }
  } catch {
    // A drag from outside the table: not ours, so not a move.
  }
  return null;
}

export function errorText(e: unknown): string {
  if (e && typeof e === "object" && "message" in e) {
    const m = (e as { message?: unknown }).message;
    if (typeof m === "string" && m.trim()) return m;
  }
  return e instanceof Error ? e.message : "Something went wrong";
}

/** The owner holds their team's roster row and the backend refuses to change or remove it. */
export function isTeamOwner(team: OrgTeam | undefined, userId: number): boolean {
  return Boolean(team && team.owner_id !== null && team.owner_id === userId);
}

/** Org members who are not already on the team — the pool "Add member" draws from. */
export function addableMembers(orgMembers: OrganizationMember[], roster: OrgTeamMember[] | null): OrganizationMember[] {
  const onTeam = new Set((roster ?? []).map((m) => m.user_id));
  return orgMembers
    .filter((m) => !onTeam.has(m.user_id))
    .sort((a, b) => (a.name || a.email || `User ${a.user_id}`).localeCompare(b.name || b.email || `User ${b.user_id}`));
}

/** The calls a move needs, so the sequence below can be tested without React. */
export interface MoveApi {
  listMembers: (teamId: number) => Promise<{ data: OrgTeamMember[] }>;
  upsertMember: (teamId: number, userId: number, role: AssignableRole) => Promise<unknown>;
  removeMember: (teamId: number, userId: number) => Promise<unknown>;
}

/** What a move turned out to be, so the announcement can say the true thing. */
export type MoveOutcome = "moved" | "left-source";

/**
 * Move a member between teams.
 *
 * READ THE DESTINATION FIRST. Team membership is many-to-many, so the person
 * being dragged may already belong to the destination — with a DIFFERENT role.
 * Upserting them there with the source's role would silently overwrite it in
 * either direction (an admin quietly demoted, or a member quietly promoted)
 * while the announcement claimed only that they had moved. When they are
 * already there, the move is just a departure from the source and the
 * destination's role is left exactly as it was.
 *
 * Otherwise: ADD FIRST, then remove. There is no transaction across the two
 * calls, so one can land alone. Adding first means a failure leaves the member
 * on BOTH teams — visible, and an administrator can remove the extra. The other
 * order leaves them on NEITHER on the same failure, silently dropping a
 * membership and losing the only record of where they were.
 */
export async function performMove(
  api: MoveApi,
  fromTeamId: number,
  toTeamId: number,
  userId: number,
  role: AssignableRole,
): Promise<MoveOutcome> {
  const destination = await api.listMembers(toTeamId);
  if ((destination.data ?? []).some((m) => m.user_id === userId)) {
    await api.removeMember(fromTeamId, userId);
    return "left-source";
  }
  await api.upsertMember(toTeamId, userId, role);
  await api.removeMember(fromTeamId, userId);
  return "moved";
}

export interface TeamMembershipDeps {
  canManage: boolean;
  orgMembers: OrganizationMember[];
  /** Refetch one team's roster after it changed. */
  reloadRoster: (teamId: number) => void;
  /** Refetch the directory so member_count and owner_id stay honest. */
  reloadTeams: () => void;
}

export interface TeamMembership {
  canManage: boolean;
  orgMembers: OrganizationMember[];
  /** True while a write touching this team/user pair is in flight. */
  isBusy: (teamId: number, userId: number) => boolean;
  /** True while any write touching this team is in flight. */
  isTeamBusy: (teamId: number) => boolean;
  addMember: (team: OrgTeam, userId: number, role: AssignableRole) => Promise<void>;
  setRole: (team: OrgTeam, member: OrgTeamMember, role: AssignableRole) => Promise<void>;
  removeMember: (team: OrgTeam, member: OrgTeamMember) => Promise<void>;
  /** Move a member between teams: added to the destination, then removed from the source. */
  moveMember: (from: OrgTeam, to: OrgTeam, member: OrgTeamMember) => Promise<void>;
  /** The row currently being dragged, or null. Drives the row's dimmed state. */
  dragging: MemberDragPayload | null;
  setDragging: (v: MemberDragPayload | null) => void;
  /**
   * The same value read synchronously.
   *
   * dragover fires immediately after dragstart, before React has committed the
   * state above, and it is the handler that must call preventDefault to mark a
   * row droppable. Reading state there loses the first events — the row does
   * not light up until the pointer moves again. dataTransfer.getData() is
   * unreadable during dragover (only on drop), so the source team has to come
   * from here.
   */
  getDragging: () => MemberDragPayload | null;
  /** Text for the table's live region, so a pointer-free reader hears the result. */
  announcement: string;
}

const key = (teamId: number, userId: number) => `${teamId}:${userId}`;

export function useTeamMembership({ canManage, orgMembers, reloadRoster, reloadTeams }: TeamMembershipDeps): TeamMembership {
  const [busy, setBusy] = useState<Set<string>>(new Set());
  const [dragging, setDraggingState] = useState<MemberDragPayload | null>(null);
  const draggingRef = useRef<MemberDragPayload | null>(null);
  const [announcement, setAnnouncement] = useState("");
  // Guards the post-await writes in `run`. Without the cleanup below it is
  // always true and every `if (!mounted.current)` is dead code, so navigating
  // away mid-request still fires setState and a toast for a page that is gone.
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  const setDragging = useCallback((v: MemberDragPayload | null) => {
    draggingRef.current = v;
    setDraggingState(v);
  }, []);
  const getDragging = useCallback(() => draggingRef.current, []);

  const mark = useCallback((k: string, on: boolean) => {
    setBusy((prev) => {
      const next = new Set(prev);
      if (on) next.add(k);
      else next.delete(k);
      return next;
    });
  }, []);

  // Every mutation funnels through here so the busy key, the error toast, the
  // refetch and the announcement are identical whichever control started it —
  // a drop and a menu item must not behave differently.
  const run = useCallback(
    async (k: string, teamIds: number[], announce: string, op: () => Promise<string | void>) => {
      mark(k, true);
      try {
        // An op may return its own wording when the outcome was not the one the
        // caller assumed — a move onto a team the member already belonged to.
        const said = (await op()) || announce;
        if (!mounted.current) return;
        for (const id of teamIds) reloadRoster(id);
        reloadTeams();
        setAnnouncement(said);
        toast.success(said);
      } catch (e) {
        if (!mounted.current) return;
        const text = errorText(e);
        setAnnouncement(text);
        toast.error(text);
      } finally {
        if (mounted.current) mark(k, false);
      }
    },
    [mark, reloadRoster, reloadTeams],
  );

  const nameOf = useCallback(
    (userId: number, fallback?: string) => {
      const m = orgMembers.find((o) => o.user_id === userId);
      return m?.name || m?.email || fallback || `User ${userId}`;
    },
    [orgMembers],
  );

  const addMember = useCallback(
    async (team: OrgTeam, userId: number, role: AssignableRole) => {
      if (!canManage) return;
      await run(key(team.internal_id, userId), [team.internal_id], `${nameOf(userId)} added to ${team.name}`, () =>
        organizationTeamsService.upsertMember(team.internal_id, userId, role).then(() => undefined),
      );
    },
    [canManage, run, nameOf],
  );

  const setRole = useCallback(
    async (team: OrgTeam, member: OrgTeamMember, role: AssignableRole) => {
      if (!canManage || isTeamOwner(team, member.user_id) || role === member.role) return;
      const who = member.name || member.email || nameOf(member.user_id);
      await run(key(team.internal_id, member.user_id), [team.internal_id], `${who} is now ${role} of ${team.name}`, () =>
        organizationTeamsService.upsertMember(team.internal_id, member.user_id, role).then(() => undefined),
      );
    },
    [canManage, run, nameOf],
  );

  const removeMember = useCallback(
    async (team: OrgTeam, member: OrgTeamMember) => {
      if (!canManage || isTeamOwner(team, member.user_id)) return;
      const who = member.name || member.email || nameOf(member.user_id);
      await run(key(team.internal_id, member.user_id), [team.internal_id], `${who} removed from ${team.name}`, () =>
        organizationTeamsService.removeMember(team.internal_id, member.user_id),
      );
    },
    [canManage, run, nameOf],
  );

  const moveMember = useCallback(
    async (from: OrgTeam, to: OrgTeam, member: OrgTeamMember) => {
      if (!canManage || from.internal_id === to.internal_id) return;
      if (isTeamOwner(from, member.user_id)) return;
      const who = member.name || member.email || nameOf(member.user_id);
      // The role travels with the person; owner never reaches here.
      const role: AssignableRole = member.role === "admin" ? "admin" : "member";
      await run(
        key(from.internal_id, member.user_id),
        [from.internal_id, to.internal_id],
        `${who} moved from ${from.name} to ${to.name}`,
        async () => {
          const outcome = await performMove(organizationTeamsService, from.internal_id, to.internal_id, member.user_id, role);
          // Say what actually happened: they were already on the destination,
          // so this removed them from the source and left their role there
          // untouched. Reporting it as a move would hide that.
          return outcome === "left-source"
            ? `${who} was already on ${to.name}; removed from ${from.name}, role on ${to.name} unchanged`
            : undefined;
        },
      );
    },
    [canManage, run, nameOf],
  );

  const isBusy = useCallback((teamId: number, userId: number) => busy.has(key(teamId, userId)), [busy]);
  const isTeamBusy = useCallback((teamId: number) => [...busy].some((k) => k.startsWith(`${teamId}:`)), [busy]);

  return useMemo(
    () => ({
      canManage,
      orgMembers,
      isBusy,
      isTeamBusy,
      addMember,
      setRole,
      removeMember,
      moveMember,
      dragging,
      setDragging,
      getDragging,
      announcement,
    }),
    [canManage, orgMembers, isBusy, isTeamBusy, addMember, setRole, removeMember, moveMember, dragging, setDragging, getDragging, announcement],
  );
}
