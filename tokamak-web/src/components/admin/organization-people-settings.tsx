import { useEffect, useMemo, useState } from "react";
import { Link } from "@tanstack/react-router";
import { Lock, MoreVertical, Search } from "lucide-react";
import {
  Button,
  Checkbox,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  Input,
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
  toast,
} from "@tokamak/ui";
import { EmptyState, ErrorBanner } from "@tokamak/analytics";

import { Pill } from "@/components/capture/capture-ui";
import { useLoaded, useTeamsDirectory } from "@/components/people/people-data";
import { OrganizationSettingsTabs } from "@/components/workspace/organization-settings-tabs";
import { organizationActiveService, type MemberWriteResult } from "@/services/admin-service";
import { useAuth } from "@/stores/auth-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { PlatformPermissions, useOrgPermission, usePlatformRbacStore } from "@/stores/platform-rbac-store";
import { EnableDialog, RoleDialog, TakeOutDialog, type TakeOutMode } from "./organization-people-dialogs";
import {
  EMPTY_PEOPLE_FILTERS,
  MEMBER_LOCK_REASON,
  assignableRoles,
  filterPeople,
  memberLock,
  memberStatus,
  organizationRoleLabels,
  peopleActor,
  teamPathLabel,
  type PeopleActor,
  type PeopleFilters,
  type PeopleQuickFilter,
  type PeopleRole,
} from "./people-model";

// Organization settings › People (/admin/organization/people): the
// organization's member administration, for its owner and admins. Change a
// member's role, disable or re-enable them in this organization, or remove
// them. Who may act on whom is the shared rule in people-model.ts (memberLock),
// which core enforces again in authorizeMemberMutation. Teams and usage stay
// under People in the workspace. Contract: GET /v1/admin/active-org/members
// ?include=teams, GET …/members/suspended, PUT/DELETE …/members/:user_id,
// POST …/members/:user_id/disable|enable.

export const PEOPLE_ADMIN_ONLY = "Only the owner or an admin can manage people";

/** How often the roster is re-read while a row's change is pending in auth. */
export const PENDING_POLL_MS = 2_000;

const QUICK_FILTERS: { id: PeopleQuickFilter; label: string }[] = [
  { id: "no_team", label: "No team" },
  { id: "admins", label: "Admins" },
  { id: "disabled", label: "Disabled" },
  { id: "never_signed_in", label: "Never signed in" },
  { id: "idle_14d", label: "Idle 14d+" },
];

type Pending =
  | { kind: "take-out"; member: OrganizationMember }
  | { kind: "remove"; member: OrganizationMember }
  | { kind: "enable"; member: OrganizationMember }
  | { kind: "role"; member: OrganizationMember };

function memberName(m: OrganizationMember): string {
  return m.name || m.email || `Member ${m.user_id}`;
}

function initials(m: OrganizationMember): string {
  const parts = memberName(m).replace(/@.*/, "").split(/[\s._-]+/).filter(Boolean);
  return ((parts[0]?.[0] ?? "") + (parts[1]?.[0] ?? "")).toUpperCase() || "?";
}

function relative(iso: string | undefined, now = Date.now()): string {
  if (!iso) return "Never";
  const ms = now - new Date(iso).getTime();
  const h = Math.floor(ms / 3_600_000);
  if (h < 1) return "Just now";
  if (h < 24) return `${h} h ago`;
  const d = Math.floor(h / 24);
  return `${d} ${d === 1 ? "day" : "days"} ago`;
}

function shortDate(iso: string): string {
  return new Date(iso).toLocaleDateString(undefined, { month: "short", day: "numeric" });
}

function errorText(e: unknown, fallback: string): string {
  if (e && typeof e === "object" && "message" in e) {
    const m = (e as { message?: unknown }).message;
    if (typeof m === "string" && m.trim()) return m;
  }
  return fallback;
}

export function OrganizationPeopleSettings() {
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const org = resolveActiveOrganization(organizations, activeOrganizationId);
  const orgId = org?.id;
  const canManage = useOrgPermission(PlatformPermissions.OrgAdmin, orgId);
  const rbacChecked = usePlatformRbacStore((s) => s.lastCheckedAt !== null);
  const userId = useAuth((s) => s.user?.id);
  // Remount per organization and identity so nothing from one leaks into the other.
  return (
    <div className="space-y-6">
      <PageHeader
        as="h1"
        title="People"
        description={`Everyone in ${org?.name ?? "this organization"} and the access they hold. The owner and admins can change roles, disable or remove members; only the owner can change, disable or remove an admin. Teams and usage live under People in the workspace.`}
      />
      <OrganizationSettingsTabs active="people" />
      {!rbacChecked ? (
        <p role="status" className="text-sm text-muted-foreground">Checking access…</p>
      ) : !canManage || !orgId ? (
        <EmptyState title={PEOPLE_ADMIN_ONLY} description="The owner and admins of this organization change roles, disable and remove members here." />
      ) : (
        <PeopleDirectory key={`${userId}:${orgId}`} orgId={orgId} orgName={org?.name ?? "this organization"} />
      )}
    </div>
  );
}

function PeopleDirectory({ orgId, orgName }: { orgId: number; orgName: string }) {
  const roster = useLoaded(() => organizationActiveService.listMembers({ includeTeams: true }).then((r) => r.data ?? []), [orgId]);
  const suspended = useLoaded(() => organizationActiveService.listSuspendedMembers().then((r) => r.data ?? []), [orgId]);
  const teams = useTeamsDirectory(orgId);
  const [filters, setFilters] = useState<PeopleFilters>(EMPTY_PEOPLE_FILTERS);
  const [pending, setPending] = useState<Pending | null>(null);
  const [busy, setBusy] = useState<number | null>(null);

  // The caller is the roster row core marks is_self (never the auth-store id).
  const actor: PeopleActor = peopleActor(roster.data);
  // A change auth has not applied yet: re-read the roster until it has.
  const anyPending = (roster.data ?? []).some((m) => m.sync_state === "pending");
  const reloadRoster = roster.reload;
  useEffect(() => {
    if (!anyPending) return;
    const handle = setInterval(reloadRoster, PENDING_POLL_MS);
    return () => clearInterval(handle);
  }, [anyPending, reloadRoster]);
  const roles = assignableRoles(actor);

  const teamPaths = useMemo(() => new Map((teams.data ?? []).map((t) => [t.internal_id, t.path_ids] as const)), [teams.data]);
  const everyone = useMemo(
    () => [...(roster.data ?? []), ...(suspended.data ?? []).map((m) => ({ ...m, suspended: true }))]
      .sort((a, b) => memberName(a).localeCompare(memberName(b))),
    [roster.data, suspended.data],
  );
  const shown = useMemo(() => filterPeople(everyone, filters, teamPaths), [everyone, filters, teamPaths]);
  const selectedTeam = filters.teamId != null ? teams.data?.find((t) => t.internal_id === filters.teamId) : undefined;
  const subTeams = selectedTeam ? (teams.data ?? []).filter((t) => t.internal_id !== selectedTeam.internal_id && t.path_ids.includes(selectedTeam.internal_id)) : [];

  // A mutation must land in the organization this page was loaded for.
  function stillActive(): boolean {
    const state = useOrganizationStore.getState();
    if (state.isSwitching || resolveActiveOrganization(state.organizations, state.activeOrganizationId)?.id !== orgId) {
      toast.error("The active organization changed. Reload and try again.");
      return false;
    }
    return true;
  }

  async function run(member: OrganizationMember, action: () => Promise<MemberWriteResult>, done: string, failed: string) {
    if (!stillActive()) return;
    setBusy(member.user_id);
    try {
      const result = await action();
      if (result.pending) {
        toast.info(`${done} — pending: the authorization service has not confirmed it yet. The row updates when it does.`);
      } else {
        toast.success(done);
      }
      setPending(null);
      roster.reload();
    } catch (e) {
      toast.error(errorText(e, failed));
    } finally {
      setBusy(null);
    }
  }

  const changeRole = (member: OrganizationMember, role: PeopleRole) => {
    if (role === member.role) return;
    void run(member, () => organizationActiveService.upsertMember(member.user_id, role),
      `${memberName(member)} is now ${organizationRoleLabels[role] ?? role}`, "Could not change the role.");
  };
  const takeOut = (member: OrganizationMember, mode: TakeOutMode) => {
    void run(member,
      () => mode === "remove" ? organizationActiveService.removeMember(member.user_id) : organizationActiveService.disableMember(member.user_id),
      mode === "remove" ? `${memberName(member)} was removed from ${orgName}` : `${memberName(member)} is disabled in ${orgName}`,
      mode === "remove" ? "Could not remove the member." : "Could not disable the member.");
  };
  const enable = (member: OrganizationMember) => {
    void run(member, () => organizationActiveService.enableMember(member.user_id), `${memberName(member)} is re-enabled`, "Could not re-enable the member.");
  };

  const set = (patch: Partial<PeopleFilters>) => setFilters((f) => ({ ...f, ...patch }));
  const total = everyone.length;

  return (
    <TooltipProvider>
      <div className="space-y-4">
        {roster.error ? <ErrorBanner message={`Members could not be loaded: ${roster.error}`} onRetry={roster.reload} /> : null}
        {suspended.error ? <p role="status" className="text-xs text-muted-foreground">Suspended accounts could not be listed.</p> : null}
        <div className="flex flex-wrap items-center gap-2">
          <div className="relative min-w-56 flex-1">
            <Search className="pointer-events-none absolute left-2.5 top-2.5 size-4 text-muted-foreground" aria-hidden />
            <Input value={filters.search} onChange={(e) => set({ search: e.target.value })} placeholder="Search by name or email…" aria-label="Search people" className="pl-8" />
          </div>
          <Select value={filters.teamId != null ? String(filters.teamId) : "any"} onValueChange={(v) => set({ teamId: v === "any" ? null : Number(v) })}>
            <SelectTrigger aria-label="Team" className="w-56"><SelectValue placeholder="Team: Any" /></SelectTrigger>
            <SelectContent>
              <SelectItem value="any">Team: Any</SelectItem>
              {(teams.data ?? []).map((t) => (
                <SelectItem key={t.internal_id} value={String(t.internal_id)}>{t.path_names.join(" › ")}</SelectItem>
              ))}
            </SelectContent>
          </Select>
          <label className="flex items-center gap-1.5 text-sm">
            <Checkbox checked={filters.includeSubTeams} onCheckedChange={(v) => set({ includeSubTeams: v === true })} aria-label="Include sub-teams" />
            incl. sub-teams
          </label>
          <Select value={filters.role ?? "any"} onValueChange={(v) => set({ role: v === "any" ? null : (v as PeopleFilters["role"]) })}>
            <SelectTrigger aria-label="Role" className="w-44"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem value="any">Role: Any</SelectItem>
              <SelectItem value="owner">Owner</SelectItem>
              {(["admin", "billing_admin", "member"] as const).map((r) => <SelectItem key={r} value={r}>{organizationRoleLabels[r]}</SelectItem>)}
            </SelectContent>
          </Select>
          <Select value={filters.status ?? "any"} onValueChange={(v) => set({ status: v === "any" ? null : (v as PeopleFilters["status"]) })}>
            <SelectTrigger aria-label="Status" className="w-48"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem value="any">Status: Any</SelectItem>
              <SelectItem value="active">Active</SelectItem>
              <SelectItem value="disabled">Disabled</SelectItem>
              <SelectItem value="suspended">Account suspended</SelectItem>
            </SelectContent>
          </Select>
        </div>
        <div className="flex flex-wrap items-center gap-2" role="group" aria-label="Quick filters">
          <span className="text-xs text-muted-foreground">Quick filters</span>
          {QUICK_FILTERS.map((q) => (
            <Button key={q.id} size="sm" variant={filters.quick === q.id ? "default" : "outline"} aria-pressed={filters.quick === q.id}
              className="h-7 rounded-full px-3 text-xs" onClick={() => set({ quick: filters.quick === q.id ? null : q.id })}>
              {q.label}
            </Button>
          ))}
          {filters !== EMPTY_PEOPLE_FILTERS ? (
            <Button size="sm" variant="ghost" className="h-7 text-xs" onClick={() => setFilters(EMPTY_PEOPLE_FILTERS)}>Clear</Button>
          ) : null}
        </div>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <p role="status" className="text-sm text-muted-foreground">
            {roster.loading && !roster.data ? "Loading members…" : `${shown.length} of ${total} members match`}
            {selectedTeam && filters.includeSubTeams && subTeams.length ? ` · Team ${selectedTeam.name} includes ${subTeams.map((t) => t.name).join(", ")} (sub-team${subTeams.length > 1 ? "s" : ""})` : ""}
          </p>
          <Button asChild size="sm" variant="outline"><Link to="/people/invitations">Invite people</Link></Button>
        </div>
        <div className="overflow-x-auto rounded-md border">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Member</TableHead>
                <TableHead>Organization role</TableHead>
                <TableHead>Teams</TableHead>
                <TableHead>Status</TableHead>
                <TableHead>Last active</TableHead>
                <TableHead className="w-10"><span className="sr-only">Actions</span></TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {shown.length === 0 && roster.data ? (
                <TableRow><TableCell colSpan={6} className="py-8 text-center text-sm text-muted-foreground">No members match these filters.</TableCell></TableRow>
              ) : null}
              {shown.map((m) => (
                <PersonRow key={`${m.user_id}:${m.suspended ? "s" : ""}`} member={m} actor={actor} roles={roles} busy={busy === m.user_id}
                  onRole={(r) => changeRole(m, r)} onPending={(kind) => setPending({ kind, member: m })} />
              ))}
            </TableBody>
          </Table>
        </div>
        <p className="text-xs text-muted-foreground">
          Disabling keeps the person's role and team places; their access to this organization and their keys bound to it stop until re-enabled, and it is cleared as their active organization. They stay signed in to their account and keep working in their other organizations. Removing deletes the membership and every team place in it, and their keys bound to this organization stay off.
        </p>
      </div>
      {pending?.kind === "take-out" || pending?.kind === "remove" ? (
        <TakeOutDialog member={pending.member} orgName={orgName} busy={busy !== null} initialMode={pending.kind === "remove" ? "remove" : "disable"} onCancel={() => setPending(null)} onConfirm={(mode) => takeOut(pending.member, mode)} />
      ) : null}
      {pending?.kind === "enable" ? (
        <EnableDialog member={pending.member} orgName={orgName} busy={busy !== null} onCancel={() => setPending(null)} onConfirm={() => enable(pending.member)} />
      ) : null}
      {pending?.kind === "role" ? (
        <RoleDialog member={pending.member} roles={roles} busy={busy !== null} onCancel={() => setPending(null)} onConfirm={(r) => changeRole(pending.member, r)} />
      ) : null}
    </TooltipProvider>
  );
}

function PersonRow({ member: m, actor, roles, busy, onRole, onPending }: {
  member: OrganizationMember;
  actor: PeopleActor;
  roles: PeopleRole[];
  busy: boolean;
  onRole: (role: PeopleRole) => void;
  onPending: (kind: Pending["kind"]) => void;
}) {
  const lock = memberLock(actor, m);
  const name = memberName(m);
  const status = memberStatus(m);
  const reason = lock ? MEMBER_LOCK_REASON[lock] : "";
  const roleLabel = m.is_owner ? "Owner" : organizationRoleLabels[m.role] ?? m.role;
  return (
    <TableRow data-testid={`person-${m.user_id}`} aria-disabled={lock ? true : undefined} className={status !== "active" ? "text-muted-foreground" : undefined}>
      <TableCell>
        <div className="flex items-center gap-2">
          <span aria-hidden className="flex size-8 shrink-0 items-center justify-center rounded-full bg-muted text-xs font-medium">{initials(m)}</span>
          <div className="min-w-0">
            <div className="truncate text-sm font-medium">{name}</div>
            {m.email ? <div className="truncate text-xs text-muted-foreground">{m.email}</div> : null}
          </div>
        </div>
      </TableCell>
      <TableCell>
        {lock ? (
          <Tooltip>
            <TooltipTrigger asChild>
              <span className="inline-flex items-center gap-1 text-sm" aria-label={`${roleLabel} — ${reason}`} tabIndex={0}>
                {roleLabel}{lock === "owner_only" || lock === "suspended" ? <Lock className="size-3" aria-hidden /> : null}
              </span>
            </TooltipTrigger>
            <TooltipContent>{reason}</TooltipContent>
          </Tooltip>
        ) : (
          <Select value={m.role} onValueChange={(v) => onRole(v as PeopleRole)} disabled={busy}>
            <SelectTrigger aria-label={`Organization role for ${name}`} className="h-8 w-48 text-xs"><SelectValue /></SelectTrigger>
            <SelectContent>
              {(roles.includes(m.role) ? roles : [m.role, ...roles]).map((r) => (
                <SelectItem key={r} value={r} disabled={!roles.includes(r)}>{organizationRoleLabels[r]}</SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
      </TableCell>
      <TableCell>
        <div className="flex flex-wrap gap-1">
          {(m.teams ?? []).length === 0 ? <span className="text-xs text-muted-foreground">No team</span> : null}
          {(m.teams ?? []).map((t) => <Pill key={t.id} title={teamPathLabel(t.path)}>{teamPathLabel(t.path)}</Pill>)}
        </div>
      </TableCell>
      <TableCell>
        <div className="flex flex-wrap items-center gap-1">
          {status === "suspended" ? <Pill tone="destructive">Account suspended (platform)</Pill>
            : status === "disabled" ? <Pill tone="warning">Disabled{m.disabled_at ? ` · ${shortDate(m.disabled_at)}` : ""}</Pill>
              : <Pill tone="success">Active</Pill>}
          {m.sync_state === "pending" ? (
            <Pill tone="muted" title="Saved; the authorization service has not applied it yet. Keys and sessions follow when it does.">Pending</Pill>
          ) : m.sync_state === "rejected" ? (
            <Pill tone="destructive" title="The authorization service refused the last change to this member. Their access is unchanged; try again or undo it.">Not applied</Pill>
          ) : null}
        </div>
      </TableCell>
      <TableCell className="whitespace-nowrap text-sm">{relative(m.last_login_at)}</TableCell>
      <TableCell>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="ghost" size="icon" aria-label={`Actions for ${name}`} disabled={busy}><MoreVertical className="size-4" /></Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" collisionPadding={8}>
            <DropdownMenuItem asChild>
              <Link to="/people/members/$userId" params={{ userId: String(m.user_id) }}>Open member page</Link>
            </DropdownMenuItem>
            <DropdownMenuItem asChild>
              <Link to="/people/teams">Manage teams…</Link>
            </DropdownMenuItem>
            <DropdownMenuItem disabled={Boolean(lock)} onSelect={() => onPending("role")}>Change role…</DropdownMenuItem>
            <DropdownMenuSeparator />
            {m.disabled_at ? (
              <DropdownMenuItem disabled={Boolean(lock)} onSelect={() => onPending("enable")}>Re-enable…</DropdownMenuItem>
            ) : (
              <DropdownMenuItem disabled={Boolean(lock)} onSelect={() => onPending("take-out")}>Disable…</DropdownMenuItem>
            )}
            <DropdownMenuItem disabled={Boolean(lock)} className="text-destructive" onSelect={() => onPending("remove")}>Remove…</DropdownMenuItem>
            {lock ? <p className="max-w-56 px-2 py-1.5 text-xs text-muted-foreground">{reason}</p> : null}
          </DropdownMenuContent>
        </DropdownMenu>
      </TableCell>
    </TableRow>
  );
}
