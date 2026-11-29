import { URL_PARAM } from "@/constants";

/**
 * mcpConsentRedirect returns where an old MCP consent link
 * (/settings/integrations/mcp?client_id=… or /admin/organization/mcp?client_id=…)
 * now lands: the standalone consent page with the query string byte for byte.
 * The raw string is kept because the router's parsed search would turn a
 * numeric-looking OAuth state into a number. Null when the link carries no
 * authorization request.
 */
export function mcpConsentRedirect(searchStr: string | undefined): string | null {
  const search = searchStr ?? "";
  if (!new URLSearchParams(search).has("client_id")) return null;
  return `/mcp/authorize${search.startsWith("?") ? search : `?${search}`}`;
}

/**
 * legacyMcpConsentForward is the forward for a consent link on the old
 * /settings/integrations/mcp path. The /settings layout checks it before its
 * login gate: that gate sends a signed-out visitor to a bare /login, which
 * would drop the link, while /mcp/authorize sends them to sign in with the
 * whole link as the return target.
 */
export function legacyMcpConsentForward(pathname: string, searchStr: string | undefined): string | null {
  return pathname.replace(/\/+$/, "") === "/settings/integrations/mcp" ? mcpConsentRedirect(searchStr) : null;
}

/**
 * loginReturnTarget is where the login gate sends a signed-out visitor back
 * to. The MCP consent page always returns to its whole link: its query
 * belongs to the OAuth client, so a `redirect` key in it is the client's
 * parameter, never a return target. Elsewhere an internal `redirect` wins.
 */
export function loginReturnTarget(href: string): string {
  const url = new URL(href);
  if (url.pathname.replace(/\/+$/, "") === "/mcp/authorize") return url.pathname + url.search;
  const redirectParam = url.searchParams.get(URL_PARAM.REDIRECT);
  if (redirectParam && redirectParam.startsWith("/")) return redirectParam;
  return url.pathname + url.search;
}
