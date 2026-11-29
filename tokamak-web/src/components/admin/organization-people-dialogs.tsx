import { useState } from "react";
import {
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  RadioGroup,
  RadioGroupItem,
} from "@tokamak/ui";

import { organizationRoleHelp, organizationRoleLabels, teamPathLabel, type PeopleRole } from "./people-model";

// The confirm dialogs of Organization settings › People.

export type TakeOutMode = "disable" | "remove";

function memberName(m: OrganizationMember): string {
  return m.name || m.email || `Member ${m.user_id}`;
}

/**
 * One dialog for taking someone out of the organization: Disable (reversible,
 * the default) or Remove. Their personal organization and other memberships
 * are untouched either way.
 */
export function TakeOutDialog({ member, orgName, busy, initialMode = "disable", onCancel, onConfirm }: {
  member: OrganizationMember;
  orgName: string;
  busy: boolean;
  /** Disable is the default; the menu's Remove… (and a disabled member) opens on Remove. */
  initialMode?: TakeOutMode;
  onCancel: () => void;
  onConfirm: (mode: TakeOutMode) => void;
}) {
  const [mode, setMode] = useState<TakeOutMode>(member.disabled_at ? "remove" : initialMode);
  const name = memberName(member);
  const first = name.split(" ")[0] || name;
  const teams = (member.teams ?? []).map((t) => teamPathLabel(t.path)).join(", ");
  const places = member.teams?.length ?? 0;
  return (
    <Dialog open onOpenChange={(open) => { if (!open) onCancel(); }}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Take {name} out of {orgName}?</DialogTitle>
          <DialogDescription>
            {[member.email, organizationRoleLabels[member.role] ?? member.role, teams].filter(Boolean).join(" · ")}
          </DialogDescription>
        </DialogHeader>
        <RadioGroup value={mode} onValueChange={(v) => setMode(v as TakeOutMode)} aria-label="How to take them out" className="gap-3">
          <label className={`flex gap-3 rounded-md border p-3 has-[:checked]:border-primary ${member.disabled_at ? "opacity-50" : "cursor-pointer"}`}>
            <RadioGroupItem value="disable" id="take-out-disable" aria-label="Disable (reversible)" disabled={Boolean(member.disabled_at)} />
            <span className="text-sm">
              <span className="font-medium">Disable (reversible)</span>
              <span className="block text-muted-foreground">
                Their access to this organization and the API keys bound to it stop, and it is cleared as their active organization. They stay signed in to their account and keep working in their other organizations. Role, team places, keys and usage history are kept. Re-enable any time.
              </span>
            </span>
          </label>
          <label className="flex cursor-pointer gap-3 rounded-md border p-3 has-[:checked]:border-destructive">
            <RadioGroupItem value="remove" id="take-out-remove" aria-label="Remove" />
            <span className="text-sm">
              <span className="font-medium">Remove</span>
              <span className="block text-muted-foreground">
                Deletes the membership{places ? `, ${places === 1 ? "the team place" : `all ${places} team places`}` : ""} and their access grants in {orgName}; keys bound to it stop authorizing and stay off, even if they are invited back. Usage history stays in reports. To come back they need a new invitation.
              </span>
            </span>
          </label>
        </RadioGroup>
        <p className="text-xs text-muted-foreground">
          Their personal organization and any other organizations they belong to are not affected. Suspending the whole account is a platform operator action.
        </p>
        <DialogFooter>
          <Button variant="outline" onClick={onCancel} disabled={busy}>Cancel</Button>
          <Button variant={mode === "remove" ? "destructive" : "default"} onClick={() => onConfirm(mode)} disabled={busy}>
            {mode === "remove" ? `Remove ${first}` : `Disable ${first}`}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** Re-enable a disabled member: their role and team places come back. */
export function EnableDialog({ member, orgName, busy, onCancel, onConfirm }: {
  member: OrganizationMember;
  orgName: string;
  busy: boolean;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  const name = memberName(member);
  return (
    <Dialog open onOpenChange={(open) => { if (!open) onCancel(); }}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Re-enable {name} in {orgName}?</DialogTitle>
          <DialogDescription>
            Their role and team places are restored, and the API keys disabling turned off work again. A key they had switched off themselves stays off.
          </DialogDescription>
        </DialogHeader>
        <DialogFooter>
          <Button variant="outline" onClick={onCancel} disabled={busy}>Cancel</Button>
          <Button onClick={onConfirm} disabled={busy}>Re-enable</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** Change role from the row menu; the same choices as the inline select. */
export function RoleDialog({ member, roles, busy, onCancel, onConfirm }: {
  member: OrganizationMember;
  roles: PeopleRole[];
  busy: boolean;
  onCancel: () => void;
  onConfirm: (role: PeopleRole) => void;
}) {
  const [role, setRole] = useState<PeopleRole>(member.role);
  return (
    <Dialog open onOpenChange={(open) => { if (!open) onCancel(); }}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Change {memberName(member)}'s role</DialogTitle>
          <DialogDescription>Only the owner can make someone an admin.</DialogDescription>
        </DialogHeader>
        <RadioGroup value={role} onValueChange={(v) => setRole(v as PeopleRole)} aria-label="Organization role" className="gap-2">
          {roles.map((r) => (
            <label key={r} className="flex cursor-pointer gap-3 rounded-md border p-3 has-[:checked]:border-primary">
              <RadioGroupItem value={r} aria-label={organizationRoleLabels[r]} />
              <span className="text-sm">
                <span className="font-medium">{organizationRoleLabels[r]}</span>
                <span className="block text-muted-foreground">{organizationRoleHelp[r]}</span>
              </span>
            </label>
          ))}
        </RadioGroup>
        <DialogFooter>
          <Button variant="outline" onClick={onCancel} disabled={busy}>Cancel</Button>
          <Button onClick={() => onConfirm(role)} disabled={busy || role === member.role}>Save role</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
