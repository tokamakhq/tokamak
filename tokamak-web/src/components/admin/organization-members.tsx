import { useCallback, useEffect, useRef, useState } from "react";
import { Trash2 } from "lucide-react";
import { Button, PageHeader, toast } from "@tokamak/ui";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@tokamak/ui";

import { organizationActiveService, organizationTeamsService } from "@/services/admin-service";
import type { OrgInvite, OrgTeam } from "@/services/admin-service";
import { useOrganizationStore } from "@/stores/organization-store";
import { PlatformPermissions, useOrgPermission } from "@/stores/platform-rbac-store";
import { InvitationTeamPicker } from "./invitation-team-picker";
import { invitationDelivery, invitationStatus, organizationRoleHelp, organizationRoleLabels } from "./people-model";

// Closed by core's organization_members CHECK and auth's invite
// CHECK. manager was retired in both; offering it here would give
// an admin a picker entry whose only outcome is a constraint error.
// owner is absent because it moves through transfer, not assignment.
type OrgRole = "admin" | "billing_admin" | "member";
const ROLES: OrgRole[] = ["admin", "billing_admin", "member"];

// The API returns { message } on failure; surface that rather than a generic
// string so "already a member" and "already invited" reach the admin verbatim.
// The API returns a site-relative accept path; admins need something they can
// paste into a message, so render it against this deployment's origin.
function inviteLink(acceptURL: string): string {
  if (typeof window === "undefined") return acceptURL;
  return new URL(acceptURL, window.location.origin).toString();
}

function errorText(e: unknown): string {
  if (e && typeof e === "object" && "message" in e) {
    const m = (e as { message?: unknown }).message;
    if (typeof m === "string" && m.trim()) return m;
  }
  return e instanceof Error ? e.message : "Something went wrong";
}

// OrganizationMembers is where members of the caller's ACTIVE organization are
// INVITED (People › Invitations, via organizationActiveService). Changing a
// member's role, disabling and removing members live in Organization settings
// › People (organization-people-settings.tsx).
//
// Invitation is the organization's front door. Domain auto-enrollment only
// ever targets the single default organization, and the platform invite flow
// is an access request with no organization on it, so neither could grow any
// other org; adding someone by user id was the only way, and an org admin
// cannot reach the platform directory to discover one.
//
// Who may mutate is derived from the caller's role IN THIS ORG, not from
// platform-admin standing: since the Platform -> Organization wall, a platform
// grant does not satisfy org.admin, so showing the controls to a platform
// admin would offer buttons the backend refuses. A platform operator who needs
// them impersonates the org's owner and returns here as that owner.
export function OrganizationMembers() {
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const canManage = useOrgPermission(PlatformPermissions.OrgAdmin, activeOrganizationId);
  const mounted = useRef(true);
  useEffect(() => { mounted.current = true; return () => { mounted.current = false; }; }, []);

  const [invites, setInvites] = useState<OrgInvite[]>([]);
  const [inviteEmail, setInviteEmail] = useState("");
  const [inviteRole, setInviteRole] = useState<OrgRole>("member");
  const [inviteBusy, setInviteBusy] = useState(false);
  const [inviteError, setInviteError] = useState<string | null>(null);
  const [teams, setTeams] = useState<OrgTeam[]>([]);
  const [teamIds, setTeamIds] = useState<number[]>([]);
  const [teamError, setTeamError] = useState<string | null>(null);
  const [editingInvite, setEditingInvite] = useState<string | null>(null);
  const [editingTeams, setEditingTeams] = useState<number[]>([]);
  // Manual sharing fallback is displayed only after creation.
  const [freshInvite, setFreshInvite] = useState<OrgInvite | null>(null);

  const loadInvites = useCallback(async () => {
    if (!canManage) return;
    try {
      const resp = await organizationActiveService.listInvites();
      if (!mounted.current) return;
      setInvites(resp.data || []);
    } catch (e) {
      if (mounted.current) setInviteError(errorText(e));
    }
  }, [canManage]);

  useEffect(() => {
    if (!canManage) return;
    void organizationTeamsService.list().then((resp) => {
      if (mounted.current) setTeams((resp.data ?? []).filter((team) => !team.archived));
    }).catch((err: unknown) => { if (mounted.current) setTeamError(errorText(err)); });
    void organizationActiveService.listInvites().then((resp) => {
      if (mounted.current) setInvites(resp.data ?? []);
    }).catch((err: unknown) => {
      if (mounted.current) setInviteError(errorText(err));
    });
  }, [canManage]);

  const sendInvite = async () => {
    const email = inviteEmail.trim();
    if (!email) { setInviteError("Enter an email address."); return; }
    const input = document.getElementById("invite-email") as HTMLInputElement | null;
    if (input && !input.reportValidity()) return;
    setInviteBusy(true);
    setInviteError(null);
    setFreshInvite(null);
    try {
      const created = await organizationActiveService.createInvite(email, inviteRole, teamIds);
      if (!mounted.current) return;
      setFreshInvite(created);
      setInviteEmail("");
      setTeamIds([]);
      await loadInvites();
    } catch (e) {
      setInviteError(errorText(e));
    } finally {
      setInviteBusy(false);
    }
  };

  const updateInvitation = async (invite: OrgInvite, action: "teams" | "deliver") => {
    setInviteBusy(true); setInviteError(null);
    try {
      const updated = action === "teams"
        ? await organizationActiveService.updateInviteTeams(invite.id, editingTeams)
        : await organizationActiveService.deliverInvite(invite.id);
      if (!mounted.current) return;
      setInvites((previous) => previous.map((row) => row.id === updated.id ? updated : row));
      if (freshInvite?.id === updated.id) setFreshInvite((previous) => previous ? {...previous, ...updated} : previous);
      if (action === "teams") setEditingInvite(null);
    } catch (error) { if (mounted.current) setInviteError(errorText(error)); }
    finally { if (mounted.current) setInviteBusy(false); }
  };

  const revokeInvite = async (id: string) => {
    setInviteBusy(true);
    setInviteError(null);
    try {
      await organizationActiveService.revokeInvite(id);
      if (!mounted.current) return;
      if (freshInvite?.id === id) setFreshInvite(null);
      await loadInvites();
    } catch (e) {
      setInviteError(errorText(e));
    } finally {
      setInviteBusy(false);
    }
  };

  return (
    <div className="space-y-6">
      <PageHeader
        as="h2"
        title="Invitations"
        description="Invite a person into this organization with the access they need."
      />

      {!canManage && <p role="alert">An organization administrator can manage invitations.</p>}
      {canManage && (
        <div className="space-y-3 rounded-md border p-4">
          <div>
            <h2 className="font-medium">Invite someone</h2>
            <p className="text-sm text-muted-foreground">
              Only the invited email address can accept. Acceptance joins this organization with the selected role.
            </p>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <input
              type="email"
              required
              value={inviteEmail}
              placeholder="person@example.com"
              disabled={inviteBusy}
              onChange={(e) => setInviteEmail(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") void sendInvite();
              }}
              id="invite-email"
              autoFocus
              className="h-9 min-w-0 w-full flex-1 rounded-md border bg-background px-3 text-sm outline-none focus:border-foreground/30"
              aria-label="Email address to invite"
            />
            <Select
              value={inviteRole}
              onValueChange={(v) => setInviteRole(v as OrgRole)}
              disabled={inviteBusy}
            >
              <SelectTrigger aria-label="Invitation role" className="h-9 w-full sm:w-52">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {ROLES.map((r) => (
                  <SelectItem key={r} value={r}>
                    {organizationRoleLabels[r]}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Button
              disabled={inviteBusy || !inviteEmail.trim()}
              onClick={() => void sendInvite()}
            >
              {inviteBusy ? "Creating…" : "Create invitation"}
            </Button>
          </div>
          <p className="text-sm text-muted-foreground">{organizationRoleHelp[inviteRole]}</p>

          {teamError ? <p role="alert" className="text-sm text-destructive">Teams could not be loaded: {teamError}. Reload to select teams, or invite without teams.</p> : <InvitationTeamPicker teams={teams} selected={teamIds} onChange={setTeamIds} disabled={inviteBusy} />}
          {inviteError && (
            <div role="alert" className="rounded-md bg-destructive/10 p-3 text-sm text-destructive">
              {inviteError}
            </div>
          )}

          {freshInvite?.accept_url && (
            <div role="status" className="min-w-0 rounded-md border bg-muted/40 p-3 text-sm">
              <div className="mb-1 font-medium">
                Invitation created for {freshInvite.email}
              </div>
              <p className="mb-2 text-muted-foreground">
                {invitationDelivery(freshInvite)}. The manual sharing link is shown only now. Only this email address can accept it.
              </p>
              <div className="flex min-w-0 items-center gap-2">
                <code className="min-w-0 flex-1 truncate rounded bg-background px-2 py-1 font-mono text-xs">
                  {inviteLink(freshInvite.accept_url)}
                </code>
                <Button
                  variant="outline"
                  size="sm"
                  onClick={() => {
                    void navigator.clipboard
                      .writeText(inviteLink(freshInvite.accept_url!))
                      .then(() => toast.success("Invite link copied"))
                      .catch(() => toast.error("Could not copy the link"));
                  }}
                >
                  Copy
                </Button>
              </div>
            </div>
          )}

          {invites.length === 0 && !inviteError && <p className="py-3 text-sm text-muted-foreground">No invitations yet. Create one above to bring someone into this organization.</p>}
          {invites.length > 0 && (
            <div className="rounded-md border">
              <div className="border-b bg-muted/30 px-4 py-2 text-xs font-medium text-muted-foreground">
                Invitations
              </div>
              {invites.map((inv) => (
                <div
                  key={inv.id}
                  className="flex flex-wrap items-center gap-3 border-b px-4 py-2 text-sm last:border-b-0"
                >
                  <div className="min-w-0 flex-1 basis-48">
                    <p className="break-all font-medium">{inv.email}</p>
                    <p className="text-xs text-muted-foreground">{invitationDelivery(inv)}</p>
                    {inv.expires_at && <p className="text-xs text-muted-foreground">Expires {new Date(inv.expires_at).toLocaleString()}</p>}
                    <p className="text-xs text-muted-foreground">Teams: {(inv.team_ids ?? []).map((id) => teams.find((team) => team.internal_id === id)?.name ?? "Unavailable team").join(", ") || "None selected"}</p>
                  </div>
                  <span className="text-muted-foreground">{organizationRoleLabels[inv.role]}</span>
                  <span className="text-xs text-muted-foreground">
                    {invitationStatus(inv)}
                  </span>
                  {invitationStatus(inv) === "Awaiting acceptance" && <div className="flex flex-wrap gap-2">
                    <Button size="sm" variant="outline" disabled={inviteBusy || !!teamError} onClick={() => { setEditingInvite(inv.id); setEditingTeams((inv.team_ids ?? []).filter((id) => teams.some((team) => team.internal_id === id))); }} aria-label={`Edit teams for ${inv.email}`}>Edit teams</Button>
                    {inv.delivery_status !== "delivered" && <Button size="sm" variant="outline" disabled={inviteBusy} onClick={() => void updateInvitation(inv, "deliver")} aria-label={`Retry email for ${inv.email}`}>Retry email</Button>}
                  </div>}
                  {editingInvite === inv.id && <div className="w-full space-y-2">
                    <InvitationTeamPicker teams={teams} selected={editingTeams} onChange={setEditingTeams} disabled={inviteBusy} label={`Teams for ${inv.email}`} />
                    <div className="flex gap-2"><Button size="sm" disabled={inviteBusy} onClick={() => void updateInvitation(inv, "teams")}>Save teams</Button><Button variant="outline" size="sm" disabled={inviteBusy} onClick={() => setEditingInvite(null)}>Cancel</Button></div>
                  </div>}
                  {inv.used_at && inv.acceptance_completed_at ? (
                    <span className="w-8" />
                  ) : (
                    <Button
                      variant="ghost"
                      size="sm"
                      disabled={inviteBusy}
                      aria-label={`Revoke the invitation for ${inv.email}`}
                      onClick={() => void revokeInvite(inv.id)}
                    >
                      <Trash2 className="size-4" />
                    </Button>
                  )}
                </div>
              ))}
            </div>
          )}
        </div>
      )}

    </div>
  );
}
