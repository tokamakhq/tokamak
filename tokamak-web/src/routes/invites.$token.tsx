import { createFileRoute, Link } from "@tanstack/react-router";
import { useEffect, useRef, useState } from "react";
import { Button } from "@tokamak/ui";
import { useAuth } from "@/stores/auth-store";
import { inviteService, type InvitePreview, type InviteAcceptance } from "@/services/invite-service";
import { organizationService } from "@/services/organization-service";
import { organizationRoleHelp, organizationRoleLabels } from "@/components/admin/people-model";

export const Route = createFileRoute("/invites/$token")({ component: AcceptInvitePage });

function AcceptInvitePage() {
  const { token } = Route.useParams();
  const userId = useAuth((state) => state.user?.id);
  const authenticated = useAuth((state) => state.isAuthenticated);
  if (!authenticated) return <Shell><p role="status">Redirecting to sign in...</p></Shell>;
  return <Invitation key={`${userId}:${token}`} token={token} />;
}

function Invitation({ token }: { token: string }) {
  const [preview, setPreview] = useState<InvitePreview | null>(null);
  const [result, setResult] = useState<InviteAcceptance | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [attempt, setAttempt] = useState(0);
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => { alive.current = false; };
  }, []);
  useEffect(() => {
    let cancelled = false;
    void inviteService.preview(token).then((value) => {
      if (!cancelled) { setPreview(value); setError(null); }
    }).catch((error: unknown) => {
      if (!cancelled) setError(error instanceof Error ? error.message : "Could not load this invitation.");
    });
    return () => { cancelled = true; };
  }, [token, attempt]);

  async function accept() {
    setBusy(true); setError(null);
    try {
      const value = await inviteService.accept(token);
      if (alive.current) setResult(value);
    } catch (error) {
      if (alive.current) setError(error instanceof Error ? error.message : "Joining could not finish. Retry to resume safely.");
    } finally { if (alive.current) setBusy(false); }
  }
  async function openOrganization() {
    if (!preview) return;
    setBusy(true); setError(null);
    try {
      await organizationService.setActive(preview.organization_id);
      if (alive.current) window.location.assign("/");
    } catch (error) {
      if (alive.current) setError(`Could not switch organizations. New memberships may take a few seconds to become available. Retry Open organization. ${error instanceof Error ? error.message : ""}`);
    } finally { if (alive.current) setBusy(false); }
  }
  const completed = result?.completed || preview?.completed;
  const unavailable = result?.unavailable_team_ids ?? preview?.unavailable_team_ids ?? [];
  return <Shell>
    <h1 className="mb-3 text-2xl font-medium">{preview ? `${completed ? "Invitation accepted for" : "Join"} ${preview.organization_name}` : "Organization invitation"}</h1>
    {error && <p role="alert" className="mb-4 break-words text-sm text-destructive">{error}</p>}
    {!preview ? <>
      {!error && <p role="status">Looking up your invitation...</p>}
      {error && <Button onClick={() => setAttempt((value) => value + 1)}>Retry lookup</Button>}
    </> : <>
      <p className="mb-3 text-muted-foreground">{preview.email}</p>
      {!completed && <>
        <p className="mb-2">Organization role: <strong>{organizationRoleLabels[preview.role]}</strong></p>
        <p className="mb-4 text-sm text-muted-foreground">{organizationRoleHelp[preview.role]}</p>
        <div className="mb-4 rounded-md border p-3 text-left text-sm">
          <p className="font-medium">Teams included</p>
          {preview.teams?.length ? <ul className="mt-2 list-inside list-disc">{preview.teams.map((team) => <li key={team.id}>{team.name}</li>)}</ul> : <p>No teams selected.</p>}
          <p className="mt-2 text-muted-foreground">You join the organization first, then the selected teams as a member. Existing roles are preserved.</p>
        </div>
        {preview.expires_at && <p className="mb-4 text-xs text-muted-foreground">Accept before {new Date(preview.expires_at).toLocaleString()}.</p>}
      </>}
      {unavailable.length > 0 && <p role="status" className="mb-4 text-sm">{unavailable.length} selected {unavailable.length === 1 ? "team is" : "teams are"} no longer available. {completed ? "Those teams were not joined. An administrator can help with team access." : "Ask an administrator to update the pending invitation."}</p>}
      {completed ? <>
        <p className="mb-4 text-sm text-muted-foreground">Acceptance is complete. Open the organization to continue with your current access. Reusing this link does not restore access that was later removed.</p>
        <Button className="w-full" disabled={busy} onClick={() => void openOrganization()}>{busy ? "Opening..." : "Open organization"}</Button>
      </> : <Button className="w-full" disabled={busy} onClick={() => void accept()}>{busy ? "Joining..." : error ? "Retry acceptance" : "Accept invitation"}</Button>}
    </>}
    <Link to="/" className="mt-4 inline-block text-sm underline">Back to Home</Link>
  </Shell>;
}

function Shell({ children }: { children: React.ReactNode }) {
  return <div className="flex min-h-screen items-center justify-center px-4 py-8"><div className="w-full max-w-md break-words rounded-xl border bg-background p-5 text-center shadow-sm sm:p-8">{children}</div></div>;
}
