declare const TOKAMAK_API_BASE_URL: string;

// apiOrigin resolves the API base to an absolute URL with a trailing slash.
//
// TOKAMAK_API_BASE_URL is a build-time define and is legitimately relative on
// some deployments ("/" where nginx proxies the API same-origin), so it is
// resolved against the page — and against a placeholder when there is no page,
// so pure presenters stay callable from node-environment tests.
//
// Anything shown to a user as "the API URL" must come from here rather than
// from a literal: the create-key dialog once printed the production origin on
// every deployment, so a key minted on dev came with an example command that
// sent it to production.
export function apiOrigin(): string {
  const page =
    typeof window !== "undefined" && window.location
      ? window.location.origin
      : "http://localhost";
  try {
    const url = new URL(TOKAMAK_API_BASE_URL, page).toString();
    return url.endsWith("/") ? url : `${url}/`;
  } catch {
    return page.endsWith("/") ? page : `${page}/`;
  }
}

// apiUrl joins a path onto apiOrigin() without doubling or dropping the slash,
// so callers can write apiUrl("v1/models") or apiUrl("/v1/models") alike.
export function apiUrl(path: string): string {
  return apiOrigin() + path.replace(/^\/+/, "");
}
