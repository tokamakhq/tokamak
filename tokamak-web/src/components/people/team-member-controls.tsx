import { useState } from "react";
import { GripVertical, Loader2, Plus, Trash2 } from "lucide-react";
import {
  Button,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuTrigger,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@tokamak/ui";
import type { OrgTeam, OrgTeamMember } from "@/services/admin-service";
import { organizationRoleLabels } from "@/components/admin/people-model";
import { ASSIGNABLE_ROLES, type AssignableRole, type TeamMembership, addableMembers, isTeamOwner } from "./team-membership";

// The editing controls that sit inside the People > Teams roster.
//
// Drag-and-drop is an ENHANCEMENT, never the only way through: HTML5 drag
// events are invisible to the keyboard and to touch, so every drop this file
// makes possible also exists as a "Move to" menu item next to it. The drag
// handle is decorative for assistive technology (aria-hidden) and the menu is
// the labelled control, rather than the other way round.

/** The grip a pointer user drags. Hidden from assistive tech — the menu is the real control. */
export function DragHandle({ disabled, title }: { disabled: boolean; title: string }) {
  return (
    <span
      aria-hidden
      title={title}
      className={`inline-flex size-5 shrink-0 items-center justify-center rounded ${
        disabled ? "cursor-not-allowed text-muted-foreground/40" : "cursor-grab text-muted-foreground active:cursor-grabbing"
      }`}
    >
      <GripVertical className="size-4" />
    </span>
  );
}

export interface MemberActionsProps {
  team: OrgTeam;
  member: OrgTeamMember;
  teams: OrgTeam[];
  membership: TeamMembership;
}

/** Role select, "Move to" menu and Remove for one roster row. */
export function MemberActions({ team, member, teams, membership }: MemberActionsProps) {
  const owner = isTeamOwner(team, member.user_id);
  const busy = membership.isBusy(team.internal_id, member.user_id);
  const who = member.name || member.email || `User ${member.user_id}`;
  const elsewhere = teams.filter((t) => t.internal_id !== team.internal_id && !t.archived);

  // The owner's row is read-only here by design: the backend refuses a role
  // change or a removal through the member endpoint so core's teams.owner_id
  // and auth's owner grant cannot drift apart. Saying so beats a 400.
  if (owner) {
    return (
      <span className="text-xs text-muted-foreground" title="Ownership moves through Transfer ownership, not this table.">
        {organizationRoleLabels.owner} · fixed
      </span>
    );
  }

  return (
    <div className="flex flex-wrap items-center justify-end gap-1.5">
      {busy ? <Loader2 className="size-4 animate-spin text-muted-foreground" aria-hidden /> : null}
      <Select
        value={member.role}
        onValueChange={(v) => void membership.setRole(team, member, v as AssignableRole)}
        disabled={busy}
      >
        <SelectTrigger aria-label={`Team role for ${who} in ${team.name}`} className="h-8 w-40">
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {ASSIGNABLE_ROLES.map((r) => (
            <SelectItem key={r} value={r}>{organizationRoleLabels[r] ?? r}</SelectItem>
          ))}
        </SelectContent>
      </Select>

      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button variant="outline" size="sm" className="h-8" disabled={busy || elsewhere.length === 0}>
            Move to…
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="max-h-72 overflow-y-auto">
          <DropdownMenuLabel>Move {who} to</DropdownMenuLabel>
          {elsewhere.map((t) => (
            <DropdownMenuItem key={t.internal_id} onSelect={() => void membership.moveMember(team, t, member)}>
              {t.path_names && t.path_names.length > 1 ? t.path_names.join(" / ") : t.name}
            </DropdownMenuItem>
          ))}
        </DropdownMenuContent>
      </DropdownMenu>

      <Button
        variant="ghost"
        size="icon"
        className="size-8"
        aria-label={`Remove ${who} from ${team.name}`}
        disabled={busy}
        onClick={() => {
          if (window.confirm(`Remove ${who} from ${team.name}? They stay in the organization.`)) {
            void membership.removeMember(team, member);
          }
        }}
      >
        <Trash2 className="size-4 text-muted-foreground" />
      </Button>
    </div>
  );
}

export interface AddMemberProps {
  team: OrgTeam;
  roster: OrgTeamMember[] | null;
  membership: TeamMembership;
}

/** The "add someone from the organization" row under an open roster. */
export function AddMemberControl({ team, roster, membership }: AddMemberProps) {
  const [userId, setUserId] = useState("");
  const [role, setRole] = useState<AssignableRole>("member");
  const candidates = addableMembers(membership.orgMembers, roster);
  const busy = membership.isTeamBusy(team.internal_id);

  if (candidates.length === 0) {
    return (
      <p className="text-xs text-muted-foreground">
        Everyone in this organization is already on {team.name}.
      </p>
    );
  }

  return (
    <div className="flex flex-wrap items-center gap-2">
      <Select value={userId} onValueChange={setUserId} disabled={busy}>
        <SelectTrigger aria-label={`Add an organization member to ${team.name}`} className="h-8 min-w-56">
          <SelectValue placeholder="Add an organization member" />
        </SelectTrigger>
        <SelectContent className="max-h-72">
          {candidates.map((o) => (
            <SelectItem key={o.user_id} value={String(o.user_id)}>
              {o.name || o.email || `User ${o.user_id}`}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      <Select value={role} onValueChange={(v) => setRole(v as AssignableRole)} disabled={busy}>
        <SelectTrigger aria-label={`Role for the person added to ${team.name}`} className="h-8 w-40">
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {ASSIGNABLE_ROLES.map((r) => (
            <SelectItem key={r} value={r}>{organizationRoleLabels[r] ?? r}</SelectItem>
          ))}
        </SelectContent>
      </Select>
      <Button
        size="sm"
        className="h-8 gap-1.5"
        disabled={busy || !userId}
        onClick={() => {
          const id = Number(userId);
          setUserId("");
          void membership.addMember(team, id, role);
        }}
      >
        {busy ? <Loader2 className="size-4 animate-spin" aria-hidden /> : <Plus className="size-4" aria-hidden />}
        Add
      </Button>
    </div>
  );
}
