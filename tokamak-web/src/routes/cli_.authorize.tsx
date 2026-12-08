import { createFileRoute } from "@tanstack/react-router";
import { useCallback, useEffect, useState } from "react";
import { Check, TerminalSquare, X } from "lucide-react";
import { useAuth } from "@/stores/auth-store";
import { ApiError } from "@/lib/api-client";
import { isAllowedExternalRedirect } from "@/lib/external-redirect";
import { cliCommandName } from "@/lib/cli-command";
import { approvalOrganization, installationKey } from "@/lib/cli-approval";
import {
  decideCliLoginSession,
  lookupCliLoginSession,
  type CliLoginSessionInfo,
} from "@/services/cli-auth-service";
import { organizationService, type UserOrganization } from "@/services/organization-service";
import { analyticsTeamsService, type MyTeam } from "@/services/analytics-service";
import { apiKeyService } from "@/services/admin-service";
import { decideTeam, teamDecisionBlocks } from "@/components/profile/team-attribution";
import { BrandLogo } from "@/components/brand-logo";

// The band binary this deployment's users run (`tokamak-stag` on staging, …).
const CLI = cliCommandName();

export const Route = createFileRoute("/cli_/authorize")({
  component: CliAuthorizePage,
});

type PageState =
  | { kind: "code-entry" }
  | { kind: "loading" }
  | { kind: "review"; session: CliLoginSessionInfo }
  | { kind: "deciding"; session: CliLoginSessionInfo }
  | { kind: "approved" }
  | { kind: "denied" }
  | { kind: "error"; message: string };

function normalizeCode(raw: string): string {
  return raw.toUpperCase().replace(/[\s-]/g, "");
}

function isValidCode(raw: string): boolean {
  return /^[0-9A-Z]{8}$/.test(normalizeCode(raw));
}

function CliAuthorizePage() {
  const isAuthenticated = useAuth((state) => state.isAuthenticated);

  const [params] = useState(() => new URLSearchParams(window.location.search));
  const [code, setCode] = useState<string | null>(() => {
    const fromUrl = params.get("code");
    return fromUrl && isValidCode(fromUrl) ? normalizeCode(fromUrl) : null;
  });
  const [codeDraft, setCodeDraft] = useState("");
  const [organizations, setOrganizations] = useState<UserOrganization[]>([]);
  const [organizationId, setOrganizationId] = useState<number | undefined>();
  const [keys, setKeys] = useState<ApiKey[]>([]);
  const [replaceConfirmed, setReplaceConfirmed] = useState(false);
  const [teams, setTeams] = useState<MyTeam[] | null>(null);
  const [teamsFailed, setTeamsFailed] = useState(false);
  const [teamAttempt, setTeamAttempt] = useState(0);
  // null until the approver answers; see TeamChoice in team-attribution.ts.
  const [teamChoice, setTeamChoice] = useState<number | null>(null);

  const [state, setState] = useState<PageState>(() =>
    code ? { kind: "loading" } : { kind: "code-entry" },
  );

  const existingKey = state.kind === "review" || state.kind === "deciding"
    ? installationKey(keys, state.session.installation_id, organizationId)
    : undefined;

  // The CLI's local wake listener, if one is running. Carries no secrets —
  // it only tells the CLI "stop waiting, poll now".
  const wakeUrl = (() => {
    const redirect = params.get("redirect");
    const wakeState = params.get("state");
    if (!redirect || !wakeState || !isAllowedExternalRedirect(redirect)) {
      return null;
    }
    const target = new URL(redirect);
    target.searchParams.set("state", wakeState);
    target.searchParams.set("result", "approved");
    return target.toString();
  })();

  // Not signed in: the root layout's auth guard owns the redirect — /cli*
  // paths are protected, so it sends the browser to /login?redirect=<this
  // page with its query string> and brings the user back after Keycloak
  // (or preview) login. We only render the waiting state here.

  // Signed in with a code: resolve what the user is approving.
  useEffect(() => {
    if (!isAuthenticated || !code) return;
    let cancelled = false;
    Promise.all([lookupCliLoginSession(code), organizationService.listMine(), apiKeyService.listApiKeys(false)])
      .then(([session, orgs, inventory]) => {
        if (cancelled) return;
        setOrganizations(orgs.data);
        setKeys(inventory.items ?? []);
        let selected: number | undefined;
        try {
          if (orgs.workspace_only && orgs.data.length === 0) {
            throw new Error("This account needs an active workspace membership before it can approve CLI access.");
          }
          selected = approvalOrganization(orgs.data, session.organization_id);
        } catch (error) {
          setState({ kind: "error", message: (error as Error).message });
          return;
        }
        setOrganizationId(selected);
        setTeamChoice(session.default_team_id ?? null);
        setReplaceConfirmed(false);
        setState({ kind: "review", session });
      })
      .catch(() => {
        if (!cancelled) {
          setState({
            kind: "error",
            message:
              `This login code was not found or has expired. Run \`${CLI} auth\` again for a fresh code.`,
          });
        }
      });
    return () => {
      cancelled = true;
    };
  }, [isAuthenticated, code]);

  // The key is minted after this page is gone and its team can never be
  // changed afterwards, so the choice has to be made here. Teams belong to the
  // organization paying for the key — the one chosen above, not the browser's
  // active organization — so the list reloads whenever that changes.
  //
  // A team the CLI pre-declared with `--team` arrives on the session and is
  // preselected and locked; the server refuses a disagreement rather than
  // letting this page silently override the command line.
  useEffect(() => {
    let cancelled = false;
    setTeams(null);
    setTeamsFailed(false);
    if (!organizationId) return;
    analyticsTeamsService
      .myTeams(organizationId)
      .then((result) => {
        if (cancelled) return;
        setTeams(result);
      })
      .catch(() => {
        // A key with no team attribution is still a working key, so a failed
        // team lookup must not block the login it was only decorating — but
        // the approver is told, and can retry, before minting unattributed.
        if (!cancelled) setTeamsFailed(true);
      });
    return () => {
      cancelled = true;
    };
  }, [organizationId, teamAttempt]);

  // One team is not a choice worth asking about; several is — and with several
  // the approver has to answer (a team, or explicitly none) before the key is
  // minted, because the answer can never be changed afterwards. A team the CLI
  // pre-declared is the answer. Teams are only loaded once a payer is chosen.
  const decision = decideTeam(organizationId ? teams : [], teamChoice, teamsFailed);
  // A team the CLI pre-declared with `--team` is an answer in itself: the
  // approver cannot change it here, so it must never hold Approve hostage, and
  // it is sent back verbatim — even when the roster would answer differently —
  // so the server sees agreement, or refuses the CLI's choice by name, rather
  // than a silent substitution made here.
  const predeclaredTeam =
    (state.kind === "review" || state.kind === "deciding") && state.session.default_team_id
      ? state.session.default_team_id
      : undefined;
  // Whether the approver is on the pre-declared team is only known once their
  // teams have loaded; until then (or after a failed lookup) the page must not
  // claim they are not a member.
  const predeclaredMembership: "member" | "not-member" | "unknown" =
    predeclaredTeam === undefined || teams === null || teamsFailed
      ? "unknown"
      : teams.some((team) => team.id === predeclaredTeam) ? "member" : "not-member";
  const teamId = predeclaredTeam ?? decision.teamId ?? 0;
  const teamUndecided = teamDecisionBlocks(decision) && predeclaredTeam === undefined;

  const decide = useCallback(
    async (approve: boolean) => {
      if (!code || state.kind !== "review" || (approve && ((organizations.length > 0 && !organizationId) || (existingKey && !replaceConfirmed) || teamUndecided))) return;
      setState({ kind: "deciding", session: state.session });
      try {
        await decideCliLoginSession(code, approve, organizationId, approve ? existingKey?.id : undefined, approve ? teamId || undefined : undefined);
        if (approve && wakeUrl) {
          // Best-effort ping so a CLI on this machine completes instantly
          // instead of on its next poll tick. Never navigate there: the
          // approval may happen on another device (a phone), where the
          // CLI's loopback address is dead — the poll covers those.
          fetch(wakeUrl, { mode: "no-cors" }).catch(() => {});
        }
        setState({ kind: approve ? "approved" : "denied" });
      } catch (failure) {
        // A team the approver does not belong to is refused with its own code.
        // Reporting that as "the request may have expired" sends the user to
        // re-run a command that will fail again in exactly the same way.
        const teamRefused =
          failure instanceof ApiError && failure.code === "default_team_unavailable";
        setState({
          kind: "error",
          message: teamRefused
            ? `That team is not one you belong to in this organization. Run \`${CLI} auth\` again without --team, or with one of your own teams.`
            : `Could not record your decision — the request may have expired. Run \`${CLI} auth\` again.`,
        });
      }
    },
    [code, state, wakeUrl, organizationId, organizations.length, existingKey, replaceConfirmed, teamId, teamUndecided],
  );

  if (!isAuthenticated) {
    return (
      <Shell>
        <Spinner label="Redirecting to sign in..." />
      </Shell>
    );
  }

  switch (state.kind) {
    case "code-entry":
      return (
        <Shell>
          <TerminalSquare className="mx-auto mb-4 size-8 text-[#030302]" aria-hidden />
          <h1 className="mb-3 text-[28px] font-medium text-[#030302] leading-tight">
            Enter your CLI login code
          </h1>
          <p className="mb-6 text-[rgba(0,0,0,0.6)] text-[16px]">
            The code is shown in your terminal by <code className="font-mono">{CLI} auth</code>.
          </p>
          <form
            onSubmit={(event) => {
              event.preventDefault();
              if (isValidCode(codeDraft)) {
                setState({ kind: "loading" });
                setCode(normalizeCode(codeDraft));
              }
            }}
          >
            <input
              autoFocus
              value={codeDraft}
              onChange={(event) => setCodeDraft(event.target.value)}
              placeholder="ABCD-2345"
              aria-label="CLI login code"
              className="mb-3 w-full rounded-[24px] border border-[rgba(0,0,0,0.08)] bg-[#f5f2ef] px-4 py-3.5 text-center font-mono text-[18px] tracking-[0.2em] text-[#030302] outline-none focus:border-[rgba(0,0,0,0.3)]"
            />
            <button
              type="submit"
              disabled={!isValidCode(codeDraft)}
              className="flex h-[56px] w-full items-center justify-center rounded-[24px] bg-[#030302] px-8 text-[18px] text-white transition-opacity hover:opacity-80 disabled:opacity-30"
            >
              Continue
            </button>
          </form>
        </Shell>
      );

    case "loading":
      return (
        <Shell>
          <Spinner label="Looking up your login request..." />
        </Shell>
      );

    case "review":
    case "deciding": {
      const busy = state.kind === "deciding";
      return (
        <Shell>
          <TerminalSquare className="mx-auto mb-4 size-8 text-[#030302]" aria-hidden />
          <h1 className="mb-2 text-[28px] font-medium text-[#030302] leading-tight">
            Authorize Tokamak CLI?
          </h1>
          <p className="mb-6 text-[rgba(0,0,0,0.6)] text-[16px]">
            {state.session.client_name
              ? `“${state.session.client_name}” is asking to use your account.`
              : `A terminal running \`${CLI} auth\` is asking to use your account.`}
          </p>
          <div className="mb-6 rounded-[24px] border border-[rgba(0,0,0,0.08)] bg-[#f5f2ef] px-4 py-3.5">
            <div className="font-mono text-[22px] tracking-[0.25em] text-[#030302]">
              {state.session.user_code}
            </div>
            <p className="mt-1 text-[13px] text-[rgba(0,0,0,0.4)]">
              Approve only if this code matches your terminal.
            </p>
          </div>
          <div className="mb-6 text-left">
            <label htmlFor="cli-organization" className="block text-sm font-medium">Organization paying for requests</label>
            {organizations.length > 0 ? <select id="cli-organization" className="mt-2 w-full rounded-lg border border-[rgba(0,0,0,0.15)] bg-white p-3 text-[#030302]" value={organizationId ?? ""} disabled={busy || !!state.session.organization_id} onChange={(event) => { setOrganizationId(Number(event.target.value) || undefined); setTeamChoice(state.session.default_team_id ?? null); setReplaceConfirmed(false); }}>
              <option value="" disabled>Select an organization</option>
              {organizations.map((org) => <option key={org.id} value={org.id}>{org.name} ({org.id})</option>)}
            </select> : <p className="mt-2 text-sm">Your personal organization will be provisioned before this key can send requests.</p>}
            <p className="mt-2 text-sm">All keys for this organization share its budget and traffic limits. This choice does not change your browser's active organization.</p>
            {(teams?.length || state.session.default_team_id) ? (
              <>
                <label htmlFor="cli-team" className="mt-4 block text-sm font-medium">{(teams?.length ?? 0) > 1 && !state.session.default_team_id ? "Attribute this key's usage to a team (choose one)" : "Attribute this key's usage to a team"}</label>
                <select id="cli-team" className="mt-2 w-full rounded-lg border border-[rgba(0,0,0,0.15)] bg-white p-3 text-[#030302]" value={predeclaredTeam ?? (decision.teamId === null ? "" : decision.teamId)} disabled={busy || !!state.session.default_team_id} onChange={(event) => setTeamChoice(Number(event.target.value) || 0)}>
                  {(teams?.length ?? 0) > 1 && !state.session.default_team_id ? <option value="" disabled>Choose a team…</option> : null}
                  <option value={0}>No team attribution</option>
                  {teams?.map((team) => <option key={team.id} value={team.id}>{team.name}</option>)}
                  {/* A pre-declared team the approver is NOT on has no entry of
                      its own, and a select with no matching option renders
                      blank. Naming it is the point: this is the case the
                      approval is about to fail on. */}
                  {state.session.default_team_id && predeclaredMembership !== "member"
                    ? <option value={state.session.default_team_id}>Team {state.session.default_team_id}{predeclaredMembership === "not-member" ? " (you are not a member)" : ""}</option>
                    : null}
                </select>
                <p className="mt-2 text-sm">{state.session.default_team_id
                  ? predeclaredMembership === "member"
                    ? "The team was chosen on the command line and cannot be changed here."
                    : predeclaredMembership === "unknown"
                      ? "The team was chosen on the command line and cannot be changed here. The server checks your membership when you approve."
                      : "The command line asked for a team you do not belong to in this organization. Approving will be refused — re-run the command without --team, or with one of your own teams."
                  : (teams?.length ?? 0) > 1
                    ? "Pick the team this key reports against, or choose no attribution. Fixed once the key is created. The team's shared budget applies on top of your own limits, and the key stops working while you are not a member."
                    : decision.kind === "declined"
                      ? "This key will have no team attribution. Fixed once the key is created; only your own limits apply."
                      : "Your only team in this organization is selected. Fixed once the key is created. The team's shared budget applies on top of your own limits, and the key stops working while you are not a member."}</p>
              </>
            ) : null}
            {organizationId && teams === null && !teamsFailed && !state.session.default_team_id ? (
              <p className="mt-4 text-sm">Loading your teams… Approve is available once they have loaded.</p>
            ) : null}
            {decision.kind === "unavailable" ? (
              <p className="mt-4 text-sm">
                Your teams could not be loaded.{" "}
                <button type="button" className="underline" disabled={busy} onClick={() => setTeamAttempt((n) => n + 1)}>Retry</button>
                {state.session.default_team_id
                  ? ", or approve anyway: the server still refuses the key if you are not on the team chosen on the command line."
                  : ", or approve without team attribution: this key's requests will not count toward any team, and that cannot be changed later."}
              </p>
            ) : null}
            {existingKey && <label className="mt-4 flex items-start gap-2 text-sm"><input type="checkbox" checked={replaceConfirmed} disabled={busy} onChange={(event) => setReplaceConfirmed(event.target.checked)} />Replace the existing key for this installation ({existingKey.client_name || existingKey.name}). Clients using that key will need to restart with the new credential.</label>}
          </div>
          <div className="flex gap-3">
            <button
              onClick={() => decide(false)}
              disabled={busy}
              className="flex h-[56px] flex-1 items-center justify-center gap-2 rounded-[24px] border border-[rgba(0,0,0,0.15)] px-6 text-[18px] text-[#030302] transition-opacity hover:opacity-70 disabled:opacity-30"
            >
              <X className="size-5 shrink-0" aria-hidden />
              Deny
            </button>
            <button
              onClick={() => decide(true)}
              disabled={busy || (organizations.length > 0 && !organizationId) || (!!existingKey && !replaceConfirmed) || teamUndecided}
              className="flex h-[56px] flex-1 items-center justify-center gap-2 rounded-[24px] bg-[#030302] px-6 text-[18px] text-white transition-opacity hover:opacity-80 disabled:opacity-30"
            >
              <Check className="size-5 shrink-0" aria-hidden />
              Approve
            </button>
          </div>
        </Shell>
      );
    }

    case "approved":
      return (
        <Shell>
          <div className="mb-4 text-3xl text-green-500">✓</div>
          <h1 className="mb-2 text-[28px] font-medium text-[#030302] leading-tight">
            CLI authorized
          </h1>
          <p className="text-[rgba(0,0,0,0.6)] text-[16px]">
            Return to your terminal — the login completes within a few seconds.
          </p>
          <p className="mt-5 text-[15px] text-[rgba(0,0,0,0.4)]">
            You can close this window.
          </p>
        </Shell>
      );

    case "denied":
      return (
        <Shell>
          <div className="mb-4 text-3xl text-[#030302]">—</div>
          <h1 className="mb-2 text-[28px] font-medium text-[#030302] leading-tight">
            Login request denied
          </h1>
          <p className="text-[rgba(0,0,0,0.6)] text-[16px]">
            The terminal was not given access. You can close this window.
          </p>
        </Shell>
      );

    case "error":
      return (
        <Shell>
          <div className="mb-4 text-4xl text-red-500">✕</div>
          <h1 className="mb-3 text-[28px] font-medium text-[#030302] leading-tight">
            CLI authorization failed
          </h1>
          <p className="text-[rgba(0,0,0,0.6)] text-[16px]">{state.message}</p>
        </Shell>
      );
  }
}

function Shell({ children }: { children: React.ReactNode }) {
  return (
    <div className="flex min-h-screen items-center justify-center bg-[#fcf9f7] px-4 py-8 font-arbiter text-[#030302] [color-scheme:light]">
      <div className="w-full max-w-md rounded-[28px] bg-gradient-to-b from-white/80 to-white p-8 text-center shadow-[0px_12px_24px_4px_rgba(0,0,0,0.08),0px_2px_4px_-1px_rgba(0,0,0,0.06)]">
        <BrandLogo className="mx-auto mb-8 h-[22px] text-[#030302]" />
        {children}
      </div>
    </div>
  );
}

function Spinner({ label }: { label: string }) {
  return (
    <div className="flex flex-col items-center gap-4">
      <div className="h-8 w-8 animate-spin rounded-full border-4 border-solid border-[#030302] border-r-transparent motion-reduce:animate-[spin_1.5s_linear_infinite]" />
      <p className="text-[rgba(0,0,0,0.6)] text-[16px]">{label}</p>
    </div>
  );
}
