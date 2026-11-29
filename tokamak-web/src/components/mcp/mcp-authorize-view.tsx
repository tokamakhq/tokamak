import { AlertTriangle, Check, Plug, ShieldAlert, X } from "lucide-react";
import { BrandLogo } from "@/components/brand-logo";
import type { McpAuthorization, McpClientInfo, McpScope } from "@/services/mcp-service";
import { validMcpScopes } from "@/services/mcp-service";
import type { UserOrganization } from "@/services/organization-service";
import { MCP_SCOPE_LABELS, mcpRedirectTarget, type McpApproveBlocker } from "./mcp-authorize-model";

// The standalone MCP consent page (/mcp/authorize), the MCP counterpart of
// `tokamak login`'s /cli/authorize: minimal chrome, one decision. The route
// (routes/mcp.authorize.tsx) owns loading and effects; this view renders one
// state, so every state is testable as static markup.

export interface McpReview {
  request: McpAuthorization;
  /** null while loading or when the lookup failed (the client id is shown). */
  client: McpClientInfo | null;
  email: string;
  organizations: UserOrganization[];
  organizationId: number | null;
  consent: McpScope[];
  blocker: McpApproveBlocker | null;
  pending: boolean;
  enabling: boolean;
  error: string | null;
}

export type McpAuthorizeState =
  | { kind: "signed-out" }
  | { kind: "loading" }
  /** deny: the request itself is usable, so the member may still refuse it. */
  | { kind: "invalid"; message: string; deny?: { pending: boolean; error: string | null } }
  | { kind: "review"; review: McpReview }
  | { kind: "done"; approved: boolean; host: string };

export interface McpAuthorizeActions {
  onOrganization: (organizationId: number) => void;
  onConsent: (scope: McpScope, checked: boolean) => void;
  onEnable: () => void;
  onApprove: () => void;
  onDeny: () => void;
}

const noop: McpAuthorizeActions = { onOrganization: () => {}, onConsent: () => {}, onEnable: () => {}, onApprove: () => {}, onDeny: () => {} };

export function McpAuthorizeView({ state, actions = noop }: { state: McpAuthorizeState; actions?: McpAuthorizeActions }) {
  switch (state.kind) {
    case "signed-out":
      return <Shell><Spinner label="Redirecting to sign in…" /></Shell>;
    case "loading":
      return <Shell><Spinner label="Loading the connection request…" /></Shell>;
    case "invalid":
      return <Shell>
        <div className="mb-4 text-4xl text-destructive" aria-hidden>✕</div>
        <h1 className="mb-3 text-[28px] font-medium leading-tight">This connection request cannot be used</h1>
        <p className="text-[16px] text-[rgba(0,0,0,0.6)]">{state.message}</p>
        {state.deny && <>
          {state.deny.error && <p role="alert" className="mt-4 rounded-lg border border-destructive/30 bg-destructive/10 p-3 text-left text-sm text-destructive">{state.deny.error}</p>}
          <button type="button" onClick={actions.onDeny} disabled={state.deny.pending} className="mt-6 flex h-[52px] w-full items-center justify-center gap-2 rounded-[24px] border border-[rgba(0,0,0,0.15)] px-5 text-[17px] transition-opacity hover:opacity-70 disabled:opacity-30">
            <X className="size-5 shrink-0" aria-hidden />{state.deny.pending ? "Working…" : "Deny"}
          </button>
        </>}
      </Shell>;
    case "done":
      return <Shell>
        <div className={`mb-4 text-3xl ${state.approved ? "text-success" : "text-[#030302]"}`} aria-hidden>{state.approved ? "✓" : "—"}</div>
        <h1 className="mb-2 text-[28px] font-medium leading-tight">{state.approved ? "Connection approved" : "Connection denied"}</h1>
        <p className="text-[16px] text-[rgba(0,0,0,0.6)]">Returning to {state.host}{state.approved ? " to finish connecting" : ""}.</p>
        <p className="mt-5 text-[15px] text-[rgba(0,0,0,0.45)]">You can close this tab.</p>
      </Shell>;
    case "review":
      return <Review review={state.review} actions={actions} />;
  }
}

function Review({ review, actions }: { review: McpReview; actions: McpAuthorizeActions }) {
  const { request, client, blocker } = review;
  const name = client?.name || request.client_id;
  const verified = client?.verified === true;
  const target = mcpRedirectTarget(request.redirect_uri);
  const organization = review.organizations.find((entry) => entry.id === review.organizationId) ?? null;
  const busy = review.pending || review.enabling;
  const approveDisabled = busy || blocker !== null || !validMcpScopes(review.consent);
  const requested = request.scope.split(" ") as McpScope[];
  return <Shell>
    <Plug className="mx-auto mb-4 size-8" aria-hidden />
    <h1 className="mb-2 break-words text-[26px] font-medium leading-tight">Connect <span data-testid="mcp-client-name">{name}</span> to Tokamak?</h1>
    <div className="mb-5 flex flex-wrap items-center justify-center gap-2 text-sm">
      {verified
        ? <span className="inline-flex items-center gap-1 rounded-full border border-success/30 bg-success/10 px-2.5 py-0.5 text-success"><Check className="size-3.5" aria-hidden />Verified client</span>
        : <span className="inline-flex items-center gap-1 rounded-full border border-warning/30 bg-warning/10 px-2.5 py-0.5 text-warning"><ShieldAlert className="size-3.5" aria-hidden />Unverified client</span>}
      {client?.name && client.name !== request.client_id ? <span className="break-all text-[rgba(0,0,0,0.45)]">{request.client_id}</span> : null}
    </div>
    {!verified && <p className="mb-4 text-left text-sm text-[rgba(0,0,0,0.6)]">This app registered itself and chose its own name. Approve only if you just started this connection from it.</p>}

    <div className={`mb-5 rounded-[20px] border px-4 py-3 text-left ${target.loopback ? "border-[rgba(0,0,0,0.08)] bg-[#f5f2ef]" : "border-warning/30 bg-warning/10"}`}>
      <p className="text-xs uppercase tracking-wide text-[rgba(0,0,0,0.45)]">After you decide, you return to</p>
      <p className="break-all font-mono text-[17px]" data-testid="mcp-redirect-host">{target.host}</p>
      <p className="mt-1 text-[13px] text-[rgba(0,0,0,0.55)]">
        {target.loopback
          ? "An app on this computer."
          : <span className="inline-flex items-start gap-1"><AlertTriangle className="mt-0.5 size-3.5 shrink-0 text-warning" aria-hidden />A website, not an app on this computer. Approve only if you trust it.</span>}
      </p>
    </div>

    <dl className="mb-5 space-y-3 text-left text-sm">
      <div><dt className="text-[rgba(0,0,0,0.5)]">Signed in as</dt><dd className="break-all font-medium">{review.email}</dd></div>
      <div>
        <dt className="text-[rgba(0,0,0,0.5)]"><label htmlFor="mcp-organization">Organization the client may read</label></dt>
        <dd>
          {request.organization_id === null
            ? <select id="mcp-organization" className="mt-1 w-full rounded-lg border border-[rgba(0,0,0,0.15)] bg-transparent p-2.5" value={review.organizationId ?? ""} disabled={busy} onChange={(event) => actions.onOrganization(Number(event.target.value))}>
              <option value="" disabled>Select an organization</option>
              {review.organizations.map((entry) => <option key={entry.id} value={entry.id}>{entry.is_personal ? `${entry.name} (personal)` : entry.name}</option>)}
            </select>
            : <span className="font-medium">{organization ? organization.name : `Organization ${request.organization_id} (you are not a member)`}</span>}
          <span className="mt-1 block text-xs text-[rgba(0,0,0,0.5)]">The connection stays bound to this organization, even if you switch workspaces.</span>
        </dd>
      </div>
    </dl>

    <fieldset disabled={busy} className="mb-4 space-y-2.5 text-left">
      <legend className="mb-2 text-sm font-medium">Allow these read-only data categories</legend>
      {requested.map((scope) => <label key={scope} className="flex items-start gap-3 text-sm">
        <input type="checkbox" className="mt-1" checked={review.consent.includes(scope)}
          disabled={scope === "tokamak.insights.summaries.read" && !review.consent.includes("tokamak.insights.read")}
          onChange={(event) => actions.onConsent(scope, event.target.checked)} />
        {MCP_SCOPE_LABELS[scope]}
      </label>)}
      <p className="pt-1 text-xs text-[rgba(0,0,0,0.5)]">Your role decides whose data you can read. No prompt captures, credentials, provider keys or writes. Leave summaries unchecked unless you need them.</p>
    </fieldset>

    {review.error && <p role="alert" className="mb-4 rounded-lg border border-destructive/30 bg-destructive/10 p-3 text-left text-sm text-destructive">{review.error}</p>}
    {blocker && <div role="status" data-testid="mcp-approve-blocker" className="mb-4 rounded-lg bg-[#f5f2ef] p-3 text-left text-sm">
      <p>{blocker.message}</p>
      {blocker.kind === "disabled" && blocker.canEnable && organization
        ? <button type="button" disabled={busy} onClick={actions.onEnable} className="mt-3 rounded-full bg-[#030302] px-4 py-2 text-sm text-[#fcf9f7] disabled:opacity-40">{review.enabling ? "Turning on…" : `Enable MCP for ${organization.name}`}</button>
        : null}
    </div>}

    <div className="flex gap-3">
      <button type="button" onClick={actions.onDeny} disabled={busy} className="flex h-[52px] flex-1 items-center justify-center gap-2 rounded-[24px] border border-[rgba(0,0,0,0.15)] px-5 text-[17px] transition-opacity hover:opacity-70 disabled:opacity-30">
        <X className="size-5 shrink-0" aria-hidden />Deny
      </button>
      <button type="button" onClick={actions.onApprove} disabled={approveDisabled} className="flex h-[52px] flex-1 items-center justify-center gap-2 rounded-[24px] bg-[#030302] px-5 text-[17px] text-[#fcf9f7] transition-opacity hover:opacity-80 disabled:opacity-30">
        <Check className="size-5 shrink-0" aria-hidden />{review.pending ? "Working…" : "Approve"}
      </button>
    </div>
  </Shell>;
}

function Shell({ children }: { children: React.ReactNode }) {
  return <div className="flex min-h-screen items-center justify-center bg-[#fcf9f7] px-4 py-8 font-arbiter text-[#030302] [color-scheme:light]">
    <main className="w-full max-w-md rounded-[28px] bg-gradient-to-b from-white/80 to-white p-8 text-center shadow-[0px_12px_24px_4px_rgba(0,0,0,0.08),0px_2px_4px_-1px_rgba(0,0,0,0.06)]">
      <BrandLogo className="mx-auto mb-8 h-[22px] text-[#030302]" />
      {children}
    </main>
  </div>;
}

function Spinner({ label }: { label: string }) {
  return <div className="flex flex-col items-center gap-4">
    <div className="h-8 w-8 animate-spin rounded-full border-4 border-solid border-[#030302] border-r-transparent motion-reduce:animate-[spin_1.5s_linear_infinite]" />
    <p role="status" className="text-[16px] text-[rgba(0,0,0,0.6)]">{label}</p>
  </div>;
}
