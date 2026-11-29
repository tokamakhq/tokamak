import { createFileRoute, useLocation } from "@tanstack/react-router";
import { useCallback, useEffect, useRef, useState } from "react";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";
import { PlatformPermissions, useOrgPermission, usePlatformRbacStore } from "@/stores/platform-rbac-store";
import { mcpService, parseMcpAuthorization, validMcpScopes, type McpAuthorization, type McpClientInfo, type McpConfiguration, type McpScope } from "@/services/mcp-service";
import { organizationService, type UserOrganization } from "@/services/organization-service";
import { defaultMcpOrganization, initialMcpConsent, mcpApproveBlocker, mcpDecisionError, mcpRedirectTarget, toggleMcpConsent } from "@/components/mcp/mcp-authorize-model";
import { McpAuthorizeView } from "@/components/mcp/mcp-authorize-view";

// /mcp/authorize — the consent page a standard MCP client (Claude Code,
// Claude Desktop, Cursor, the Tokamak CLI bridge) opens through auth's OAuth
// authorize redirect. Outside /admin with minimal chrome, like /cli/authorize.
// The root layout's guard treats /mcp as protected: a signed-out visitor goes
// to login and comes back here with the query intact.
export const Route = createFileRoute("/mcp/authorize")({
  component: McpAuthorizeRoute,
});

function McpAuthorizeRoute() {
  const isAuthenticated = useAuth((state) => state.isAuthenticated);
  const user = useAuth((state) => state.user);
  const search = useLocation({ select: (location) => location.searchStr });
  if (!isAuthenticated || !user) return <McpAuthorizeView state={{ kind: "signed-out" }} />;
  // A different account (or email) or a different authorization request is
  // a different consent: start over. The old flow's in-flight decision is
  // dropped when it unmounts. The router's search string only keys the
  // flow; the flow parses the browser's raw query, which the router's
  // re-serialized search could alter (a numeric-looking state).
  return <McpAuthorizeFlow key={`${user.id}:${user.email}:${search}`} userId={user.id} email={user.email} />;
}

type Parsed = { request: McpAuthorization } | { error: string };

function parseRequest(): Parsed {
  try {
    const request = parseMcpAuthorization(window.location.search);
    return request ? { request } : { error: "Open this page from your MCP client: it starts the connection and sends you here." };
  } catch (error) {
    return { error: error instanceof Error ? error.message : "Invalid authorization link. Restart the connection from your client." };
  }
}

function McpAuthorizeFlow({ userId, email }: { userId: string; email: string }) {
  const [parsed] = useState(parseRequest);
  const request = "request" in parsed ? parsed.request : null;
  const [organizations, setOrganizations] = useState<UserOrganization[] | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [client, setClient] = useState<McpClientInfo | null>(null);
  const [organizationId, setOrganizationId] = useState<number | null>(null);
  // The last configuration answer, keyed by the organization it is for: a
  // switch shows "checking" until that organization's own answer arrives.
  const [loaded, setLoaded] = useState<{ organizationId: number; attempt: number; configuration: McpConfiguration | null; error: string | null } | null>(null);
  const [configurationAttempt, setConfigurationAttempt] = useState(0);
  const [consent, setConsent] = useState<McpScope[]>(() => initialMcpConsent(request?.scope ?? ""));
  const [pending, setPending] = useState(false);
  const [enabling, setEnabling] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [done, setDone] = useState<{ approved: boolean } | null>(null);
  // Bumped on every organization change: a late configuration or decision
  // for an earlier choice is dropped, never shown under the new one.
  const generation = useRef(0);
  // False once this flow is replaced (another request or account): a
  // decision still in flight for it must not navigate.
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);
  const isAdministrator = useOrgPermission(PlatformPermissions.OrgAdmin, organizationId);
  // This page is entered cold from an MCP client, so it loads the permission
  // snapshot itself; until it has, whether the member may switch MCP on is
  // unknown (never "no"). A failed load fails closed: no inline switch.
  const permissionsChecked = usePlatformRbacStore((store) => store.lastCheckedAt !== null);
  const permissionsFailed = usePlatformRbacStore((store) => store.lastError !== null);
  const canAdminister = !permissionsChecked ? null : !permissionsFailed && isAdministrator;
  useEffect(() => { void usePlatformRbacStore.getState().loadPlatformAccess(); }, []);

  useEffect(() => {
    if (!request) return;
    let cancelled = false;
    Promise.all([organizationService.listMine(), mcpService.client(request.client_id).catch(() => null)])
      .then(([memberships, info]) => {
        if (cancelled) return;
        setOrganizations(memberships.data);
        setClient(info);
        setOrganizationId(defaultMcpOrganization(memberships.data, request.organization_id, useOrganizationStore.getState().activeOrganizationId));
      })
      .catch(() => { if (!cancelled) setLoadError("Your organizations could not be loaded. Reload the page to try again."); });
    return () => { cancelled = true; };
  }, [request]);

  useEffect(() => {
    const epoch = ++generation.current;
    if (!organizationId) return;
    mcpService.configuration(organizationId)
      .then((result) => { if (epoch === generation.current) setLoaded({ organizationId, attempt: configurationAttempt, configuration: result, error: null }); })
      .catch((failure: unknown) => { if (epoch === generation.current) setLoaded({ organizationId, attempt: configurationAttempt, configuration: null, error: failure instanceof Error ? failure.message : "unavailable" }); });
  }, [organizationId, configurationAttempt]);
  const current = loaded !== null && loaded.organizationId === organizationId && loaded.attempt === configurationAttempt ? loaded : null;
  const configuration = current?.configuration ?? null;
  const configurationError = current?.error ?? null;

  const decide = useCallback(async (approve: boolean) => {
    // Approval needs the organization the member chose; a denial never
    // does, so Deny works even for a pinned organization they cannot access.
    if (!request || (approve && !organizationId) || pending) return;
    const epoch = generation.current;
    setPending(true);
    setError(null);
    try {
      const redirect = await mcpService.decide(request, approve ? organizationId : null, approve, consent, configuration);
      // The account must not have changed while the request was in flight.
      const current = useAuth.getState().user;
      if (!mounted.current || epoch !== generation.current || current?.id !== userId || current.email !== email) return;
      setDone({ approved: approve });
      window.location.assign(redirect);
    } catch (failure) {
      if (epoch === generation.current) setError(mcpDecisionError(failure));
    } finally {
      if (epoch === generation.current) setPending(false);
    }
  }, [request, organizationId, pending, consent, configuration, userId, email]);

  const enable = useCallback(async () => {
    if (!organizationId || enabling) return;
    const epoch = generation.current;
    setEnabling(true);
    setError(null);
    try {
      await mcpService.setOrganizationSettings(organizationId, true);
      if (epoch === generation.current) setConfigurationAttempt((attempt) => attempt + 1);
    } catch (failure) {
      if (epoch === generation.current) setError(failure instanceof Error ? `MCP could not be turned on: ${failure.message}` : "MCP could not be turned on.");
    } finally {
      setEnabling(false);
    }
  }, [organizationId, enabling]);

  if (!request) return <McpAuthorizeView state={{ kind: "invalid", message: "error" in parsed ? parsed.error : "" }} />;
  if (done) return <McpAuthorizeView state={{ kind: "done", approved: done.approved, host: mcpRedirectTarget(request.redirect_uri).host }} />;
  // Approval needs the memberships; a denial does not, so it stays offered
  // while they cannot load.
  if (loadError) return <McpAuthorizeView state={{ kind: "invalid", message: loadError, deny: { pending, error } }} actions={{ onOrganization: () => {}, onConsent: () => {}, onEnable: () => {}, onApprove: () => {}, onDeny: () => void decide(false) }} />;
  if (!organizations) return <McpAuthorizeView state={{ kind: "loading" }} />;

  const organization = organizations.find((entry) => entry.id === organizationId) ?? null;
  const blocker = mcpApproveBlocker({
    organizationName: organization?.name ?? null,
    configuration,
    configurationLoading: Boolean(organizationId) && !configuration && !configurationError,
    configurationError,
    consentValid: validMcpScopes(consent),
    canAdminister,
  });
  return <McpAuthorizeView
    state={{ kind: "review", review: { request, client, email, organizations, organizationId, consent, blocker, pending, enabling, error } }}
    actions={{
      onOrganization: (id) => { setError(null); setOrganizationId(id); },
      onConsent: (scope, checked) => setConsent((previous) => toggleMcpConsent(previous, scope, checked)),
      onEnable: () => void enable(),
      onApprove: () => void decide(true),
      onDeny: () => void decide(false),
    }}
  />;
}
